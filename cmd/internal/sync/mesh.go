package sync

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Direct peer-to-peer mesh (edge side)
// ---------------------------------------------------------------------------
//
// Every edge always has the hub as a WireGuard peer, normally with the whole
// mesh subnet as its AllowedIPs, so traffic to any other node can be relayed
// through the hub. The hub also pushes each edge the list of other edges with
// the public endpoint it observes for them (their NAT mapping towards the hub).
// MeshReconciler adds those as direct peers with a single-host AllowedIPs, which
// is more specific than the hub's route, so WireGuard sends traffic for that
// node straight to it. Both sides send handshakes to each other's observed
// endpoint at the same time, which opens the path through most NATs.
//
// When a direct peer never completes a handshake (for example behind a
// symmetric NAT), the reconciler removes it again, so traffic falls back to
// the hub route, and retries the direct path later.

// MeshWG is the WireGuard surface MeshReconciler needs.
type MeshWG interface {
	PeerHandshakeAge(ctx context.Context, ifaceName, publicKey string) (time.Duration, error)
	SetPeer(ctx context.Context, ifaceName string, peer PeerEntry, keepalive int) error
	RemovePeer(ctx context.Context, ifaceName, publicKey string) error
}

// MeshConfig controls MeshReconciler timing.
type MeshConfig struct {
	IfaceName string
	// Keepalive is the persistent-keepalive for direct peers. Default 25s.
	Keepalive int
	// ConnectTimeout is how long a new direct peer gets to complete its first
	// handshake before falling back to the hub. Default 90s.
	ConnectTimeout time.Duration
	// HandshakeMaxAge is how stale an established direct peer's handshake can
	// get before falling back to the hub. Default 3 minutes.
	HandshakeMaxAge time.Duration
	// RetryDirectAfter is how long a peer stays relayed before the direct path
	// is tried again. Default 10 minutes.
	RetryDirectAfter time.Duration
	// SelfKey returns this node's own public key so it is never added as a peer.
	SelfKey func() string
	Logger  *slog.Logger
	// Now is the clock; tests override it. Default time.Now.
	Now func() time.Time
}

func (c *MeshConfig) setDefaults() {
	if c.IfaceName == "" {
		c.IfaceName = "wg0"
	}
	if c.Keepalive == 0 {
		c.Keepalive = 25
	}
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = 90 * time.Second
	}
	if c.HandshakeMaxAge == 0 {
		c.HandshakeMaxAge = 3 * time.Minute
	}
	if c.RetryDirectAfter == 0 {
		c.RetryDirectAfter = 10 * time.Minute
	}
	if c.SelfKey == nil {
		c.SelfKey = func() string { return "" }
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Mesh path states reported by MeshReconciler.Status.
const (
	MeshPathConnecting = "connecting" // direct peer added, waiting for first handshake
	MeshPathDirect     = "direct"     // direct peer has a fresh handshake
	MeshPathRelayed    = "relayed"    // direct path failed; traffic goes through the hub
)

// MeshPeerStatus is the current path to one other edge.
type MeshPeerStatus struct {
	PublicKey  string    `json:"public_key"`
	Endpoint   string    `json:"endpoint"`
	AllowedIPs string    `json:"allowed_ips"`
	Path       string    `json:"path"`
	RetryAt    time.Time `json:"retry_at,omitempty"` // set while relayed
}

type meshActivePeer struct {
	entry     PeerEntry
	addedAt   time.Time
	connected bool
}

// MeshReconciler keeps this edge's direct WireGuard peers in line with the
// list pushed by the hub. It is safe for concurrent use.
type MeshReconciler struct {
	cfg MeshConfig
	wg  MeshWG

	mu           sync.Mutex
	desired      map[string]PeerEntry
	active       map[string]*meshActivePeer
	relayedUntil map[string]time.Time
}

// NewMeshReconciler creates a MeshReconciler.
func NewMeshReconciler(cfg MeshConfig, wg MeshWG) *MeshReconciler {
	cfg.setDefaults()
	return &MeshReconciler{
		cfg:          cfg,
		wg:           wg,
		desired:      make(map[string]PeerEntry),
		active:       make(map[string]*meshActivePeer),
		relayedUntil: make(map[string]time.Time),
	}
}

// Apply replaces the desired peer list with the one in p and reconciles.
// Use it as the EdgeApplier apply function.
func (m *MeshReconciler) Apply(ctx context.Context, p SyncPayload) error {
	self := m.cfg.SelfKey()
	desired := make(map[string]PeerEntry, len(p.Peers))
	for _, peer := range p.Peers {
		if peer.PublicKey == "" || peer.PublicKey == self || peer.Endpoint == "" || peer.AllowedIPs == "" {
			continue
		}
		desired[peer.PublicKey] = peer
	}
	m.mu.Lock()
	m.desired = desired
	m.mu.Unlock()
	return m.reconcile(ctx)
}

// Check falls back to the hub for direct peers that are not connecting, and
// retries the direct path for peers whose relay period is over.
func (m *MeshReconciler) Check(ctx context.Context) {
	now := m.cfg.Now()
	m.mu.Lock()
	active := make(map[string]meshActivePeer, len(m.active))
	for k, a := range m.active {
		active[k] = *a
	}
	m.mu.Unlock()

	for key, a := range active {
		age, err := m.wg.PeerHandshakeAge(ctx, m.cfg.IfaceName, key)
		fresh := err == nil && age <= m.cfg.HandshakeMaxAge
		if fresh {
			m.mu.Lock()
			if cur, ok := m.active[key]; ok {
				cur.connected = true
			}
			m.mu.Unlock()
			continue
		}
		if !a.connected && now.Sub(a.addedAt) < m.cfg.ConnectTimeout {
			continue // still giving the first handshake time
		}
		m.cfg.Logger.Info("direct mesh path unavailable, falling back to hub relay",
			"peer", safeTruncate(key, 8), "endpoint", a.entry.Endpoint,
			"retry_in", m.cfg.RetryDirectAfter)
		if err := m.wg.RemovePeer(ctx, m.cfg.IfaceName, key); err != nil {
			m.cfg.Logger.Warn("remove direct mesh peer failed", "peer", safeTruncate(key, 8), "err", err)
			continue
		}
		m.mu.Lock()
		delete(m.active, key)
		m.relayedUntil[key] = now.Add(m.cfg.RetryDirectAfter)
		m.mu.Unlock()
	}

	if err := m.reconcile(ctx); err != nil {
		m.cfg.Logger.Warn("mesh reconcile failed", "err", err)
	}
}

// Start runs Check every interval until ctx is cancelled.
func (m *MeshReconciler) Start(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.Check(ctx)
			}
		}
	}()
}

// Status reports the path to every peer the hub asked for.
func (m *MeshReconciler) Status() []MeshPeerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MeshPeerStatus, 0, len(m.desired))
	for key, entry := range m.desired {
		st := MeshPeerStatus{PublicKey: key, Endpoint: entry.Endpoint, AllowedIPs: entry.AllowedIPs}
		switch a, ok := m.active[key]; {
		case ok && a.connected:
			st.Path = MeshPathDirect
		case ok:
			st.Path = MeshPathConnecting
		default:
			st.Path = MeshPathRelayed
			st.RetryAt = m.relayedUntil[key]
		}
		out = append(out, st)
	}
	return out
}

// reconcile adds, updates and removes direct peers to match the desired list.
func (m *MeshReconciler) reconcile(ctx context.Context) error {
	now := m.cfg.Now()
	m.mu.Lock()
	var toSet []PeerEntry
	var toRemove []string
	for key, entry := range m.desired {
		if until, relayed := m.relayedUntil[key]; relayed {
			if now.Before(until) {
				continue
			}
			delete(m.relayedUntil, key)
		}
		a, ok := m.active[key]
		if ok && a.entry == entry {
			continue
		}
		toSet = append(toSet, entry)
	}
	for key := range m.active {
		if _, ok := m.desired[key]; !ok {
			toRemove = append(toRemove, key)
		}
	}
	for key := range m.relayedUntil {
		if _, ok := m.desired[key]; !ok {
			delete(m.relayedUntil, key)
		}
	}
	m.mu.Unlock()

	var firstErr error
	for _, key := range toRemove {
		if err := m.wg.RemovePeer(ctx, m.cfg.IfaceName, key); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("remove peer %s: %w", safeTruncate(key, 8), err)
			}
			continue
		}
		m.mu.Lock()
		delete(m.active, key)
		m.mu.Unlock()
	}
	for _, entry := range toSet {
		if err := m.wg.SetPeer(ctx, m.cfg.IfaceName, entry, m.cfg.Keepalive); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("set peer %s: %w", safeTruncate(entry.PublicKey, 8), err)
			}
			continue
		}
		m.mu.Lock()
		if a, ok := m.active[entry.PublicKey]; ok {
			// Endpoint or AllowedIPs changed; keep the connection state.
			a.entry = entry
		} else {
			m.active[entry.PublicKey] = &meshActivePeer{entry: entry, addedAt: now}
			m.cfg.Logger.Info("direct mesh peer added",
				"peer", safeTruncate(entry.PublicKey, 8), "endpoint", entry.Endpoint, "allowed_ips", entry.AllowedIPs)
		}
		m.mu.Unlock()
	}
	return firstErr
}

// SetPeer adds or updates a WireGuard peer.
func (c *DefaultWGChecker) SetPeer(ctx context.Context, ifaceName string, peer PeerEntry, keepalive int) error {
	_, err := c.Runner.Output(ctx, "wg", "set", ifaceName,
		"peer", peer.PublicKey,
		"endpoint", peer.Endpoint,
		"allowed-ips", peer.AllowedIPs,
		"persistent-keepalive", fmt.Sprint(keepalive),
	)
	return err
}

// RemovePeer removes a WireGuard peer.
func (c *DefaultWGChecker) RemovePeer(ctx context.Context, ifaceName, publicKey string) error {
	_, err := c.Runner.Output(ctx, "wg", "set", ifaceName, "peer", publicKey, "remove")
	return err
}

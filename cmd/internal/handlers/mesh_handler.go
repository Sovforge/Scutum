package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	gosync "sync"
	"time"

	"scutum/cmd/internal/roaming"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sync"
)

// ── Hub side: push the direct-peer list to every edge ───────────────────

const meshPeersPath = "/api/mesh/peers"

// meshRefreshInterval is how often an unchanged peer list is re-sent, so an
// edge that restarted (and lost its direct peers) gets them back.
const meshRefreshInterval = 2 * time.Minute

type meshStore interface {
	ListNodes(ctx context.Context) ([]store.NodeRecord, error)
	ListWGPeers(ctx context.Context) ([]store.WGPeerRecord, error)
	ListNetworkPolicies(ctx context.Context) ([]store.NetworkPolicy, error)
	GetNetworkDefaultDeny(ctx context.Context) (bool, error)
	ListFederationPeers(ctx context.Context) ([]store.FederationPeer, error)
}

// federatedRoutes returns the networks of every federated hub, which edges
// route through their hub so they can reach nodes behind it.
func federatedRoutes(ctx context.Context, st meshStore) ([]string, error) {
	peers, err := st.ListFederationPeers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list federation peers: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range peers {
		for _, c := range splitCIDRs(p.AllowedIPs) {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// MeshPeerList is the direct-peer list the hub hands to edges.
type MeshPeerList struct {
	// Peers is empty when Direct is false.
	Peers []sync.PeerEntry
	// Direct is false when network policies are in force. Policies are enforced
	// on the hub's forwarding path, so all edge-to-edge traffic must keep going
	// through the hub while any policy applies.
	Direct bool
}

// BuildMeshPeerList lists every approved edge that currently has a WireGuard
// session with the hub, with the public endpoint the hub observes for it and
// its single-host mesh IP. endpoints maps public key to live endpoint.
func BuildMeshPeerList(ctx context.Context, st meshStore, endpoints map[string]string) (MeshPeerList, error) {
	defaultDeny, err := st.GetNetworkDefaultDeny(ctx)
	if err != nil {
		return MeshPeerList{}, fmt.Errorf("get default-deny: %w", err)
	}
	policies, err := st.ListNetworkPolicies(ctx)
	if err != nil {
		return MeshPeerList{}, fmt.Errorf("list network policies: %w", err)
	}
	if defaultDeny {
		return MeshPeerList{}, nil
	}
	for _, p := range policies {
		if p.Enabled {
			return MeshPeerList{}, nil
		}
	}

	nodes, err := st.ListNodes(ctx)
	if err != nil {
		return MeshPeerList{}, fmt.Errorf("list nodes: %w", err)
	}
	wgPeers, err := st.ListWGPeers(ctx)
	if err != nil {
		return MeshPeerList{}, fmt.Errorf("list wireguard peers: %w", err)
	}
	allowedByNode := make(map[string]string, len(wgPeers))
	for _, p := range wgPeers {
		allowedByNode[p.NodeID] = p.AllowedIPs
	}

	list := MeshPeerList{Direct: true}
	for _, n := range nodes {
		if n.Type == "hub" || n.Status != "approved" || n.PublicKey == "" {
			continue
		}
		endpoint := endpoints[n.PublicKey]
		if endpoint == "" {
			continue // no session with the hub, so no NAT mapping to punch through
		}
		// Only ever hand out a single-host route. A wider AllowedIPs on one edge
		// would take traffic for other nodes away from the hub on every edge.
		ip := roaming.HubMeshIP(allowedByNode[n.ID])
		if ip == "" {
			continue
		}
		prefix := "/32"
		if strings.Contains(ip, ":") {
			prefix = "/128"
		}
		list.Peers = append(list.Peers, sync.PeerEntry{
			PublicKey:  n.PublicKey,
			Endpoint:   endpoint,
			AllowedIPs: ip + prefix,
		})
	}
	sort.Slice(list.Peers, func(i, j int) bool { return list.Peers[i].PublicKey < list.Peers[j].PublicKey })
	return list, nil
}

// MeshNodeStatus is the hub's view of the last push to one edge.
type MeshNodeStatus struct {
	NodeID   string    `json:"node_id"`
	NodeName string    `json:"node_name"`
	LastPush time.Time `json:"last_push,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// MeshPusher sends the direct-peer list to every edge whenever it changes, and
// again every meshRefreshInterval.
type MeshPusher struct {
	store     meshStore
	enabled   func(ctx context.Context) bool
	endpoints func() (map[string]string, error)
	post      func(ctx context.Context, node store.NodeRecord, body []byte) error

	trigger chan struct{}

	mu       gosync.Mutex
	direct   bool
	peers    int
	lastHash map[string]string
	status   map[string]MeshNodeStatus
}

// NewMeshPusher creates a MeshPusher. enabled reports whether this instance
// should push at all (it is the hub, and the leader in an HA setup).
// endpoints returns the hub's live WireGuard endpoints keyed by public key.
func NewMeshPusher(st meshStore, enabled func(ctx context.Context) bool, endpoints func() (map[string]string, error)) *MeshPusher {
	return &MeshPusher{
		store:     st,
		enabled:   enabled,
		endpoints: endpoints,
		post:      postToNode,
		trigger:   make(chan struct{}, 1),
		lastHash:  make(map[string]string),
		status:    make(map[string]MeshNodeStatus),
	}
}

// Trigger asks the push loop to run now instead of waiting for the next tick.
func (p *MeshPusher) Trigger() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// SetPoster replaces how payloads are delivered. For tests.
func (p *MeshPusher) SetPoster(post func(ctx context.Context, node store.NodeRecord, body []byte) error) {
	p.post = post
}

// RunOnce builds the current peer list and pushes it to every edge that has
// not received this exact list within meshRefreshInterval.
func (p *MeshPusher) RunOnce(ctx context.Context) error {
	if !p.enabled(ctx) {
		return nil
	}
	if len(proxyHMACKey) == 0 {
		return fmt.Errorf("no hub HMAC key")
	}
	endpoints, err := p.endpoints()
	if err != nil {
		return err
	}
	list, err := BuildMeshPeerList(ctx, p.store, endpoints)
	if err != nil {
		return err
	}
	nodes, err := p.store.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}

	routes, err := federatedRoutes(ctx, p.store)
	if err != nil {
		return err
	}

	peersJSON, _ := json.Marshal(list.Peers)
	routesJSON, _ := json.Marshal(routes)
	sum := sha256.Sum256(append(peersJSON, routesJSON...))
	hash := hex.EncodeToString(sum[:])

	payload := sync.SyncPayload{Version: sync.NewVersion(), Peers: list.Peers, Routes: routes, IssuedAt: time.Now().UTC()}
	if err := payload.Sign(proxyHMACKey); err != nil {
		return fmt.Errorf("sign mesh payload: %w", err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.direct = list.Direct
	p.peers = len(list.Peers)
	p.mu.Unlock()

	for _, n := range nodes {
		if n.Type == "hub" || n.Status != "approved" {
			continue
		}
		p.mu.Lock()
		prev := p.status[n.ID]
		unchanged := p.lastHash[n.ID] == hash && time.Since(prev.LastPush) < meshRefreshInterval && prev.Error == ""
		p.mu.Unlock()
		if unchanged {
			continue
		}

		err := p.post(ctx, n, body)
		p.mu.Lock()
		st := MeshNodeStatus{NodeID: n.ID, NodeName: n.Name, LastPush: prev.LastPush}
		if err != nil {
			st.Error = err.Error()
			delete(p.lastHash, n.ID)
		} else {
			st.LastPush = time.Now().UTC()
			p.lastHash[n.ID] = hash
		}
		p.status[n.ID] = st
		p.mu.Unlock()
		if err != nil && handlerLogger != nil {
			handlerLogger.Warn("mesh peer push failed", "node_id", n.ID, "node_name", n.Name, "error", err)
		}
	}
	return nil
}

// PushNow sends the current list to every edge, even if unchanged, and
// reports how many pushes succeeded and failed.
func (p *MeshPusher) PushNow(ctx context.Context) (success, failed int, err error) {
	if !p.enabled(ctx) {
		return 0, 0, fmt.Errorf("this instance is not the active hub")
	}
	p.mu.Lock()
	p.lastHash = make(map[string]string)
	p.mu.Unlock()
	if err := p.RunOnce(ctx); err != nil {
		return 0, 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, st := range p.status {
		if st.Error != "" {
			failed++
		} else {
			success++
		}
	}
	return success, failed, nil
}

// Start runs RunOnce every interval until ctx is cancelled.
func (p *MeshPusher) Start(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if err := p.RunOnce(ctx); err != nil && handlerLogger != nil {
				handlerLogger.Warn("mesh peer push skipped", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-p.trigger:
			}
		}
	}()
}

// HandleStatus reports whether direct peering is on and the last push per edge.
func (p *MeshPusher) HandleStatus(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	nodes := make([]MeshNodeStatus, 0, len(p.status))
	for _, st := range p.status {
		nodes = append(nodes, st)
	}
	resp := map[string]any{"role": "hub", "direct": p.direct, "peers": p.peers, "nodes": nodes}
	p.mu.Unlock()
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeName < nodes[j].NodeName })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func postToNode(ctx context.Context, node store.NodeRecord, body []byte) error {
	target := "https://" + normaliseAddress(node.Address) + meshPeersPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("X-Scutum-Hub-Ts", ts)
	req.Header.Set("X-Scutum-Hub-Sig", hubRequestSig(proxyHMACKey, ts, http.MethodPost, meshPeersPath, body))
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: proxyTLSConfig}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// ── Edge side: receive the list and keep direct peers in line ───────────

// MeshEdgeHandler receives the hub's direct-peer list on an edge.
type MeshEdgeHandler struct {
	hubKey     func(ctx context.Context) ([]byte, error)
	reconciler *sync.MeshReconciler
	// hubRoutes applies the payload's Routes (see SetHubRoutesApplier).
	hubRoutes func(ctx context.Context, routes []string) error

	mu      gosync.Mutex
	applier *sync.EdgeApplier
}

// NewMeshEdgeHandler creates a MeshEdgeHandler. hubKey returns the hub's HMAC
// key ("hub_hmac_key"), used to verify every pushed list. It is looked up on
// the first push because it only exists once setup has finished.
func NewMeshEdgeHandler(hubKey func(ctx context.Context) ([]byte, error), reconciler *sync.MeshReconciler) *MeshEdgeHandler {
	return &MeshEdgeHandler{hubKey: hubKey, reconciler: reconciler}
}

func (h *MeshEdgeHandler) getApplier(ctx context.Context) (*sync.EdgeApplier, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.applier != nil {
		return h.applier, nil
	}
	key, err := h.hubKey(ctx)
	if err != nil || len(key) == 0 {
		return nil, fmt.Errorf("hub key not configured")
	}
	h.applier = sync.NewEdgeApplier(key, func(ctx context.Context, p sync.SyncPayload) error {
		if err := h.reconciler.Apply(ctx, p); err != nil {
			return err
		}
		if h.hubRoutes != nil {
			return h.hubRoutes(ctx, p.Routes)
		}
		return nil
	})
	return h.applier, nil
}

// SetHubRoutesApplier sets what handles the networks a push says are
// reachable through the hub. Call before serving.
func (h *MeshEdgeHandler) SetHubRoutesApplier(fn func(ctx context.Context, routes []string) error) {
	h.hubRoutes = fn
}

// HandleApply is POST /mesh/peers.
func (h *MeshEdgeHandler) HandleApply(w http.ResponseWriter, r *http.Request) {
	var payload sync.SyncPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	applier, err := h.getApplier(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err := applier.Apply(r.Context(), payload); err != nil {
		if strings.HasPrefix(err.Error(), "payload rejected") {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleStatus is GET /mesh/status on an edge.
func (h *MeshEdgeHandler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"role": "edge", "peers": h.reconciler.Status()})
}

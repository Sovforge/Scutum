package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	gosync "sync"
	"testing"
	"time"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sync"
)

// ── MeshReconciler ───────────────────────────────────────────────────────

type fakeMeshWG struct {
	mu        gosync.Mutex
	peers     map[string]sync.PeerEntry
	handshake map[string]time.Duration // missing = never handshaked
	sets      int
}

func newFakeMeshWG() *fakeMeshWG {
	return &fakeMeshWG{peers: map[string]sync.PeerEntry{}, handshake: map[string]time.Duration{}}
}

func (f *fakeMeshWG) PeerHandshakeAge(_ context.Context, _, key string) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if age, ok := f.handshake[key]; ok {
		return age, nil
	}
	return 999 * time.Hour, nil
}

func (f *fakeMeshWG) SetPeer(_ context.Context, _ string, p sync.PeerEntry, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peers[p.PublicKey] = p
	f.sets++
	return nil
}

func (f *fakeMeshWG) RemovePeer(_ context.Context, _, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.peers, key)
	return nil
}

func (f *fakeMeshWG) has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.peers[key]
	return ok
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestReconciler(wg *fakeMeshWG, clock *fakeClock) *sync.MeshReconciler {
	return sync.NewMeshReconciler(sync.MeshConfig{
		SelfKey:          func() string { return "self=" },
		ConnectTimeout:   90 * time.Second,
		RetryDirectAfter: 10 * time.Minute,
		Now:              clock.now,
	}, wg)
}

func meshPayload(peers ...sync.PeerEntry) sync.SyncPayload {
	return sync.SyncPayload{Version: sync.NewVersion(), Peers: peers}
}

var (
	peerA = sync.PeerEntry{PublicKey: "a=", Endpoint: "198.51.100.1:40001", AllowedIPs: "10.0.0.2/32"}
	peerB = sync.PeerEntry{PublicKey: "b=", Endpoint: "198.51.100.2:40002", AllowedIPs: "10.0.0.3/32"}
	self  = sync.PeerEntry{PublicKey: "self=", Endpoint: "198.51.100.9:40009", AllowedIPs: "10.0.0.9/32"}
)

func TestMeshReconcilerAddsPeersButNotItself(t *testing.T) {
	wg := newFakeMeshWG()
	m := newTestReconciler(wg, &fakeClock{t: time.Now()})
	if err := m.Apply(context.Background(), meshPayload(peerA, peerB, self)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !wg.has("a=") || !wg.has("b=") {
		t.Fatal("expected both peers to be added")
	}
	if wg.has("self=") {
		t.Fatal("a node must never add itself as a peer")
	}
}

func TestMeshReconcilerRemovesDroppedPeers(t *testing.T) {
	wg := newFakeMeshWG()
	m := newTestReconciler(wg, &fakeClock{t: time.Now()})
	ctx := context.Background()
	m.Apply(ctx, meshPayload(peerA, peerB))
	m.Apply(ctx, meshPayload(peerA))
	if wg.has("b=") {
		t.Fatal("peer missing from the new list should be removed")
	}
	// An empty list (e.g. network policies turned on) removes every direct peer.
	m.Apply(ctx, meshPayload())
	if wg.has("a=") {
		t.Fatal("empty list should remove all direct peers")
	}
}

func TestMeshReconcilerDoesNotResetUnchangedPeers(t *testing.T) {
	wg := newFakeMeshWG()
	m := newTestReconciler(wg, &fakeClock{t: time.Now()})
	ctx := context.Background()
	m.Apply(ctx, meshPayload(peerA))
	m.Apply(ctx, meshPayload(peerA))
	if wg.sets != 1 {
		t.Fatalf("unchanged peer should only be set once, got %d sets", wg.sets)
	}
	moved := peerA
	moved.Endpoint = "203.0.113.5:40001"
	m.Apply(ctx, meshPayload(moved))
	if wg.sets != 2 || wg.peers["a="].Endpoint != moved.Endpoint {
		t.Fatal("a changed endpoint should update the peer")
	}
}

func TestMeshReconcilerFallsBackToRelayAndRetries(t *testing.T) {
	wg := newFakeMeshWG()
	clock := &fakeClock{t: time.Now()}
	m := newTestReconciler(wg, clock)
	ctx := context.Background()
	m.Apply(ctx, meshPayload(peerA, peerB))
	wg.handshake["a="] = 5 * time.Second // A connects, B never does

	clock.advance(30 * time.Second)
	m.Check(ctx)
	if !wg.has("b=") {
		t.Fatal("B should still get time to connect")
	}

	clock.advance(70 * time.Second) // past ConnectTimeout
	m.Check(ctx)
	if wg.has("b=") {
		t.Fatal("B never handshaked, so it should fall back to the hub relay")
	}
	if !wg.has("a=") {
		t.Fatal("A is connected and must stay direct")
	}

	paths := map[string]string{}
	for _, st := range m.Status() {
		paths[st.PublicKey] = st.Path
	}
	if paths["a="] != sync.MeshPathDirect || paths["b="] != sync.MeshPathRelayed {
		t.Fatalf("unexpected paths: %v", paths)
	}

	// A new push during the relay period must not re-add B.
	m.Apply(ctx, meshPayload(peerA, peerB))
	if wg.has("b=") {
		t.Fatal("B should stay relayed until the retry time")
	}

	clock.advance(10 * time.Minute)
	m.Check(ctx)
	if !wg.has("b=") {
		t.Fatal("B should be retried directly after RetryDirectAfter")
	}
}

func TestMeshReconcilerFallsBackWhenEstablishedPeerGoesStale(t *testing.T) {
	wg := newFakeMeshWG()
	clock := &fakeClock{t: time.Now()}
	m := newTestReconciler(wg, clock)
	ctx := context.Background()
	m.Apply(ctx, meshPayload(peerA))
	wg.handshake["a="] = time.Second
	m.Check(ctx)

	wg.handshake["a="] = 10 * time.Minute
	clock.advance(10 * time.Minute)
	m.Check(ctx)
	if wg.has("a=") {
		t.Fatal("a direct peer whose handshake went stale should fall back to the hub")
	}
}

// ── Hub: BuildMeshPeerList ───────────────────────────────────────────────

func seedMeshNodes(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := context.Background()
	nodes := []struct {
		rec     store.NodeRecord
		allowed string
	}{
		{store.NodeRecord{ID: "hub", Name: "hub", Type: "hub", Address: "10.0.0.1:8080", PublicKey: "hub=", Status: "approved"}, "10.0.0.1/32"},
		{store.NodeRecord{ID: "a", Name: "a", Type: "remote", Address: "10.0.0.2:8081", PublicKey: "a=", Status: "approved"}, "10.0.0.2/32"},
		{store.NodeRecord{ID: "b", Name: "b", Type: "remote", Address: "10.0.0.3:8081", PublicKey: "b=", Status: "approved"}, "10.0.0.3/32"},
		{store.NodeRecord{ID: "pending", Name: "p", Type: "remote", Address: "10.0.0.4:8081", PublicKey: "p=", Status: "pending"}, "10.0.0.4/32"},
		{store.NodeRecord{ID: "wide", Name: "w", Type: "remote", Address: "10.0.0.5:8081", PublicKey: "w=", Status: "approved"}, "10.0.0.0/24"},
		{store.NodeRecord{ID: "offline", Name: "o", Type: "remote", Address: "10.0.0.6:8081", PublicKey: "o=", Status: "approved"}, "10.0.0.6/32"},
	}
	for _, n := range nodes {
		if err := s.CreateNode(ctx, n.rec); err != nil {
			t.Fatalf("CreateNode %s: %v", n.rec.ID, err)
		}
		if err := s.UpsertWGPeer(ctx, store.WGPeerRecord{NodeID: n.rec.ID, Endpoint: "x:1", AllowedIPs: n.allowed}); err != nil {
			t.Fatalf("UpsertWGPeer %s: %v", n.rec.ID, err)
		}
	}
}

var liveEndpoints = map[string]string{
	"hub=": "192.0.2.1:51820",
	"a=":   "198.51.100.1:40001",
	"b=":   "198.51.100.2:40002",
	"p=":   "198.51.100.4:40004",
	"w=":   "198.51.100.5:40005",
	// "o=" has no session with the hub
}

func TestBuildMeshPeerList(t *testing.T) {
	s := newTestStore(t)
	seedMeshNodes(t, s)
	list, err := handlers.BuildMeshPeerList(context.Background(), s, liveEndpoints)
	if err != nil {
		t.Fatalf("BuildMeshPeerList: %v", err)
	}
	if !list.Direct {
		t.Fatal("direct peering should be on with no network policies")
	}
	if len(list.Peers) != 2 {
		t.Fatalf("expected only a and b (approved, connected, single-host), got %+v", list.Peers)
	}
	if list.Peers[0] != (sync.PeerEntry{PublicKey: "a=", Endpoint: "198.51.100.1:40001", AllowedIPs: "10.0.0.2/32"}) {
		t.Errorf("unexpected entry for a: %+v", list.Peers[0])
	}
}

func TestBuildMeshPeerListOffWhenPoliciesApply(t *testing.T) {
	ctx := context.Background()

	t.Run("enabled policy", func(t *testing.T) {
		s := newTestStore(t)
		seedMeshNodes(t, s)
		if _, err := s.CreateNetworkPolicy(ctx, store.NetworkPolicy{Name: "p", Enabled: true, Priority: 1, Action: "deny", Protocol: "any", SrcType: "any", DstType: "any"}); err != nil {
			t.Fatalf("CreateNetworkPolicy: %v", err)
		}
		list, err := handlers.BuildMeshPeerList(ctx, s, liveEndpoints)
		if err != nil {
			t.Fatal(err)
		}
		if list.Direct || len(list.Peers) != 0 {
			t.Fatalf("policies are enforced on the hub, so direct peering must be off: %+v", list)
		}
	})

	t.Run("default deny", func(t *testing.T) {
		s := newTestStore(t)
		seedMeshNodes(t, s)
		if err := s.SetNetworkDefaultDeny(ctx, true, "test"); err != nil {
			t.Fatalf("SetNetworkDefaultDeny: %v", err)
		}
		list, err := handlers.BuildMeshPeerList(ctx, s, liveEndpoints)
		if err != nil {
			t.Fatal(err)
		}
		if list.Direct || len(list.Peers) != 0 {
			t.Fatalf("default deny must turn direct peering off: %+v", list)
		}
	})
}

// ── Hub → edge round trip ────────────────────────────────────────────────

func TestMeshPushAppliesOnEdge(t *testing.T) {
	s := newTestStore(t)
	seedMeshNodes(t, s)
	key := []byte("0123456789abcdef0123456789abcdef")
	handlers.SetProxyHMACKey(key)
	t.Cleanup(func() { handlers.SetProxyHMACKey(nil) })

	wg := newFakeMeshWG()
	reconciler := sync.NewMeshReconciler(sync.MeshConfig{SelfKey: func() string { return "a=" }}, wg)
	edge := handlers.NewMeshEdgeHandler(func(context.Context) ([]byte, error) { return key, nil }, reconciler)

	pusher := handlers.NewMeshPusher(s,
		func(context.Context) bool { return true },
		func() (map[string]string, error) { return liveEndpoints, nil })
	var bodies [][]byte
	pusher.SetPoster(func(_ context.Context, n store.NodeRecord, body []byte) error {
		bodies = append(bodies, body)
		w := httptest.NewRecorder()
		edge.HandleApply(w, httptest.NewRequest(http.MethodPost, "/mesh/peers", bytes.NewReader(body)))
		if w.Code != http.StatusNoContent {
			t.Errorf("edge rejected push to %s: %d %s", n.ID, w.Code, w.Body.String())
		}
		return nil
	})
	if err := pusher.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !wg.has("b=") || wg.has("a=") {
		t.Fatalf("edge a should have b as a direct peer and not itself, got %v", wg.peers)
	}

	// An unchanged list is not re-sent before the refresh interval.
	n := len(bodies)
	pusher.RunOnce(context.Background())
	if len(bodies) != n {
		t.Errorf("unchanged list was pushed again")
	}

	// A tampered payload is rejected.
	var tampered sync.SyncPayload
	json.Unmarshal(bodies[0], &tampered)
	tampered.Version++
	tampered.Peers = append(tampered.Peers, sync.PeerEntry{PublicKey: "evil=", Endpoint: "203.0.113.66:1", AllowedIPs: "10.0.0.0/8"})
	body, _ := json.Marshal(tampered)
	w := httptest.NewRecorder()
	edge.HandleApply(w, httptest.NewRequest(http.MethodPost, "/mesh/peers", bytes.NewReader(body)))
	if w.Code != http.StatusForbidden || wg.has("evil=") {
		t.Fatalf("tampered payload must be rejected, got %d", w.Code)
	}
}

func TestEdgeApplierRejectsOldPayload(t *testing.T) {
	key := []byte("k")
	applier := sync.NewEdgeApplier(key, func(context.Context, sync.SyncPayload) error { return nil })
	p := sync.SyncPayload{Version: 1, IssuedAt: time.Now().Add(-time.Hour)}
	if err := p.Sign(key); err != nil {
		t.Fatal(err)
	}
	if err := applier.Apply(context.Background(), p); err == nil {
		t.Fatal("a payload issued an hour ago must be rejected")
	}
}

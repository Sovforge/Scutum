package tests

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	gosync "scutum/cmd/internal/sync"
)

func TestApplyHubRoutesOnEdge(t *testing.T) {
	ctx := context.Background()
	st, err := store.New(ctx, ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateNode(ctx, store.NodeRecord{ID: "hub", Name: "hub", Type: "hub", Address: "10.100.0.1:8443", PublicKey: fedKey}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWGPeer(ctx, store.WGPeerRecord{NodeID: "hub", Endpoint: "203.0.113.1:51820", AllowedIPs: "10.100.0.0/24"}); err != nil {
		t.Fatal(err)
	}

	r := &fedRunner{}
	// 10.100.0.0/16 overlaps the edge's own mesh and must be ignored.
	if err := handlers.ApplyHubRoutes(ctx, st, r, []string{"10.200.0.0/24", "10.100.0.0/16", "nonsense"}); err != nil {
		t.Fatal(err)
	}
	if !r.ran("wg set wg0 peer "+fedKey+" allowed-ips 10.100.0.0/24,10.200.0.0/24") || !r.ran("ip route replace 10.200.0.0/24 dev wg0") {
		t.Fatalf("routes not applied: %v", r.cmds)
	}
	if r.ran("ip route replace 10.100.0.0/16") {
		t.Fatal("an overlapping network was routed away from the local mesh")
	}

	// The federation goes away: the route is removed and the hub peer is
	// back to the mesh it was set up with.
	r = &fedRunner{}
	if err := handlers.ApplyHubRoutes(ctx, st, r, nil); err != nil {
		t.Fatal(err)
	}
	if !r.ran("wg set wg0 peer "+fedKey+" allowed-ips 10.100.0.0/24") || !r.ran("ip route del 10.200.0.0/24 dev wg0") {
		t.Fatalf("routes not removed: %v", r.cmds)
	}
}

func TestApplyHubRoutesNoOpOnHub(t *testing.T) {
	st, err := store.New(context.Background(), ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := &fedRunner{}
	if err := handlers.ApplyHubRoutes(context.Background(), st, r, []string{"10.200.0.0/24"}); err != nil || len(r.cmds) != 0 {
		t.Fatalf("hub ran %v (err %v)", r.cmds, err)
	}
}

// Without federation the payload must encode exactly as before the Routes
// field existed, so edges running an older version still verify it.
func TestSyncPayloadUnchangedWithoutRoutes(t *testing.T) {
	p := gosync.SyncPayload{Version: 7, Peers: []gosync.PeerEntry{{PublicKey: "k", Endpoint: "e:1", AllowedIPs: "10.0.0.2/32"}}, IssuedAt: time.Unix(0, 0).UTC()}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "routes") {
		t.Fatalf("empty routes are encoded: %s", b)
	}
	p.Routes = []string{"10.200.0.0/24"}
	if err := p.Sign([]byte("key")); err != nil {
		t.Fatal(err)
	}
	if err := p.Verify([]byte("key")); err != nil {
		t.Fatalf("payload with routes doesn't verify: %v", err)
	}
}

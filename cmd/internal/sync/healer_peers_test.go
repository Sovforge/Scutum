package sync

import "testing"

func TestHealerAddPeerReplacesSameKey(t *testing.T) {
	h := NewHealer(HealerConfig{}, nil)
	h.AddPeer(WGPeer{IfaceName: "wg0", PublicKey: "a", Endpoint: "1.1.1.1:1"})
	h.AddPeer(WGPeer{IfaceName: "wg0", PublicKey: "a", Endpoint: "2.2.2.2:2"})
	got := h.Peers()
	if len(got) != 1 || got[0].Endpoint != "2.2.2.2:2" {
		t.Fatalf("want one updated peer, got %+v", got)
	}
}

func TestHealerSetNodePeers(t *testing.T) {
	h := NewHealer(HealerConfig{}, nil)
	h.AddPeer(WGPeer{IfaceName: "wg0", PublicKey: "manual"})
	h.SetNodePeers([]WGPeer{{NodeID: "n1", IfaceName: "wg0", PublicKey: "k1"}})
	h.setPeerState(WGPeer{IfaceName: "wg0", PublicKey: "k1"}, true)

	// A node joins later: it is added, n1 keeps its known state.
	h.SetNodePeers([]WGPeer{
		{NodeID: "n1", IfaceName: "wg0", PublicKey: "k1"},
		{NodeID: "n2", IfaceName: "wg0", PublicKey: "k2"},
	})
	if n := len(h.Peers()); n != 3 {
		t.Fatalf("want 3 peers, got %d", n)
	}
	if !h.peerOnline["wg0:k1"] {
		t.Fatal("state of a peer that stayed was dropped")
	}

	// n1 is removed: its peer and state go, the manual peer stays.
	h.SetNodePeers([]WGPeer{{NodeID: "n2", IfaceName: "wg0", PublicKey: "k2"}})
	keys := map[string]bool{}
	for _, p := range h.Peers() {
		keys[p.PublicKey] = true
	}
	if len(keys) != 2 || !keys["manual"] || !keys["k2"] {
		t.Fatalf("unexpected peers %v", keys)
	}
	if _, ok := h.peerOnline["wg0:k1"]; ok {
		t.Fatal("state of a removed peer was kept")
	}
}

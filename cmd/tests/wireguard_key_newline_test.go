package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"scutum/cmd/internal/jointoken"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// keyRunner answers `wg show … public-key` like real wg (with a trailing
// newline) and records every command.
type keyRunner struct{ calls [][]string }

func (k *keyRunner) Run(name string, args ...string) error { return nil }
func (k *keyRunner) Output(name string, args ...string) ([]byte, error) {
	k.calls = append(k.calls, append([]string{name}, args...))
	if name == "wg" && len(args) == 3 && args[0] == "show" && args[2] == "public-key" {
		return []byte(testRemoteKey + "\n"), nil
	}
	return nil, nil
}
func (k *keyRunner) CombinedOutput(name string, args ...string) ([]byte, error) {
	return k.Output(name, args...)
}
func (k *keyRunner) StdinPipe(name string, args ...string) (utils.PipeWriter, error) {
	return &mockPipe{}, nil
}

func TestWireGuardKeysHaveNoTrailingNewline(t *testing.T) {
	orig := utils.DefaultCommandRunner
	t.Cleanup(func() { utils.SetCommandRunner(orig) })
	r := &keyRunner{}
	utils.SetCommandRunner(r)

	res, err := utils.SetupInterface(utils.InterfaceConfig{Name: "wg0", PrivateKey: "k", Address: "10.0.0.2/24"})
	if err != nil {
		t.Fatal(err)
	}
	if res.PublicKey != testRemoteKey {
		t.Errorf("SetupInterface public key = %q, want it without the newline", res.PublicKey)
	}

	r.calls = nil
	if err := utils.AddPeer("wg0", testRemoteKey+"\n", "", "10.0.0.1/32", 25); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.calls {
		for _, a := range c {
			if strings.ContainsAny(a, "\r\n") {
				t.Errorf("wg called with a newline in %q", c)
			}
		}
	}
}

func TestTrimNodePublicKeys(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	s.CreateNode(ctx, store.NodeRecord{ID: "hub", Name: "hub", Type: "hub", Address: "10.0.0.1:8080", PublicKey: "hubkey=\n", Status: "approved"})
	s.CreateNode(ctx, store.NodeRecord{ID: "r1", Name: "r1", Type: "remote", Address: "10.0.0.2:8080", PublicKey: "remotekey=", Status: "approved"})
	n, err := s.TrimNodePublicKeys(ctx)
	if err != nil || n != 1 {
		t.Fatalf("fixed %d, err %v; want 1", n, err)
	}
	if hub, _ := s.GetNode(ctx, "hub"); hub.PublicKey != "hubkey=" {
		t.Errorf("hub key = %q", hub.PublicKey)
	}
	if n, _ := s.TrimNodePublicKeys(ctx); n != 0 {
		t.Errorf("second run fixed %d keys", n)
	}
}

// A hub set up before the fix has its own key stored with a newline, and an
// old Remote sends its key with one; neither may reach the token or wg.
func TestJoinTrimsStoredAndSentKeys(t *testing.T) {
	h, s, added := newJoinTestHub(t)
	ctx := context.Background()
	hub, _ := s.GetNode(ctx, "hub")
	s.DeleteNode(ctx, "hub")
	hub.PublicKey = "hubkey=\n"
	s.CreateNode(ctx, hub)

	tok := createJoinToken(t, h)
	if tok.HubPublicKey != "hubkey=" {
		t.Errorf("token hub key = %q", tok.HubPublicKey)
	}

	w := joinWith(h, tok, testRemoteKey+"\n")
	if w.Code != http.StatusCreated {
		t.Fatalf("join: %d %s", w.Code, w.Body.String())
	}
	var res jointoken.JoinResponse
	json.NewDecoder(w.Body).Decode(&res)
	node, _ := s.GetNode(ctx, res.NodeID)
	if node.PublicKey != testRemoteKey {
		t.Errorf("stored remote key = %q", node.PublicKey)
	}
	if len(*added) != 1 || strings.Contains((*added)[0], "\n") {
		t.Errorf("peer added as %q", *added)
	}
}

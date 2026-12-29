package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/jointoken"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
	"scutum/cmd/internal/webhooks"
)

func TestDecodeHMACKeyAcceptsHexAndBase64(t *testing.T) {
	key := bytes.Repeat([]byte{0xab, 0x01}, 16)
	for name, encoded := range map[string]string{
		"hex (hub Nodes page)": hex.EncodeToString(key),
		"base64 (operator)":    base64.StdEncoding.EncodeToString(key),
		"hex with whitespace":  " " + hex.EncodeToString(key) + "\n",
	} {
		got, err := jointoken.DecodeHMACKey(encoded)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, key) {
			t.Errorf("%s: decoded to the wrong key", name)
		}
	}
}

// ── token format and address allocation ───────────────────────────────────

func TestJoinTokenRoundTrip(t *testing.T) {
	in := jointoken.Token{
		ID: "id", Secret: "s", Expires: 1, HubAPI: "https://hub:8080",
		HubEndpoint: "hub:51820", HubPublicKey: "pk", Address: "10.0.0.2/24",
	}
	enc, err := in.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, jointoken.Prefix) {
		t.Fatalf("token should start with %q", jointoken.Prefix)
	}
	out, err := jointoken.Decode("  " + enc + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("round trip changed the token: %+v", out)
	}
	if _, err := jointoken.Decode("scutum-join-v1.not-base64!"); err == nil {
		t.Error("damaged token should not decode")
	}
	if _, err := jointoken.Decode("hello"); err == nil {
		t.Error("random text should not decode")
	}
}

func TestNextFreeAddress(t *testing.T) {
	used := map[netip.Addr]bool{
		netip.MustParseAddr("10.100.5.1"): true,
		netip.MustParseAddr("10.100.5.2"): true,
	}
	got, err := jointoken.NextFreeAddress("10.100.5.1/24", used)
	if err != nil || got != "10.100.5.3/24" {
		t.Fatalf("expected 10.100.5.3/24, got %q (%v)", got, err)
	}
	// /30 has two hosts; both taken leaves nothing (network and broadcast are never used).
	full := map[netip.Addr]bool{netip.MustParseAddr("10.0.0.1"): true, netip.MustParseAddr("10.0.0.2"): true}
	if _, err := jointoken.NextFreeAddress("10.0.0.0/30", full); err == nil {
		t.Error("a full subnet should be an error")
	}
	if _, err := jointoken.NextFreeAddress("fd00::1/64", nil); err == nil {
		t.Error("IPv6 allocation is not supported and should say so")
	}
}

// ── redeeming against a hub with a pinned certificate ────────────────────

func TestRedeemPinsHubCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != jointoken.JoinPath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(jointoken.JoinResponse{NodeID: "n1", Status: "approved"})
	}))
	defer srv.Close()
	sum := sha256.Sum256(srv.Certificate().Raw)
	tok := jointoken.Token{ID: "id", Secret: "s", HubAPI: srv.URL, HubCertSHA256: hex.EncodeToString(sum[:])}

	res, err := jointoken.Redeem(context.Background(), tok, "edge", "pk", "8081")
	if err != nil {
		t.Fatalf("Redeem with the right pin: %v", err)
	}
	if res.NodeID != "n1" {
		t.Errorf("unexpected response %+v", res)
	}

	tok.HubCertSHA256 = strings.Repeat("0", 64)
	if _, err := jointoken.Redeem(context.Background(), tok, "edge", "pk", "8081"); err == nil {
		t.Fatal("Redeem must refuse a hub whose certificate doesn't match the pin")
	}
}

// ── hub: create a token, then redeem it ──────────────────────────────────

const testRemoteKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=" // 32 zero bytes

func newJoinTestHub(t *testing.T) (*handlers.JoinHandler, *store.Store, *[]string) {
	t.Helper()
	s := newTestStore(t)
	ctx := context.Background()
	cfg, _ := json.Marshal(utils.InterfaceConfig{Name: "wg0", Address: "10.100.5.1/24", Port: 51820})
	if err := s.SetSecret(ctx, "wg0_config", cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSecret(ctx, "sync_hmac_key", bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateNode(ctx, store.NodeRecord{ID: "hub", Name: "hub", Type: "hub", Address: "10.100.5.1:8080", PublicKey: "hubkey=", Status: "approved"}); err != nil {
		t.Fatal(err)
	}
	var added []string
	h := handlers.NewJoinHandler(s,
		func() string { return "abc123" },
		func(_ context.Context, pk, allowed string) error {
			added = append(added, pk+" "+allowed)
			return nil
		})
	return h, s, &added
}

func createJoinToken(t *testing.T, h *handlers.JoinHandler) jointoken.Token {
	t.Helper()
	w := httptest.NewRecorder()
	h.HandleCreateToken(w, httptest.NewRequest(http.MethodPost, "/nodes/join-tokens",
		strings.NewReader(`{"hub_url":"https://203.0.113.10:8080"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("create token: %d %s", w.Code, w.Body.String())
	}
	var resp struct{ Token string }
	json.NewDecoder(w.Body).Decode(&resp)
	tok, err := jointoken.Decode(resp.Token)
	if err != nil {
		t.Fatalf("decode created token: %v", err)
	}
	return tok
}

func joinWith(h *handlers.JoinHandler, tok jointoken.Token, publicKey string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(jointoken.JoinRequest{TokenID: tok.ID, Secret: tok.Secret, Name: "laptop", PublicKey: publicKey, APIPort: "8081"})
	w := httptest.NewRecorder()
	h.HandleJoin(w, httptest.NewRequest(http.MethodPost, "/nodes/join", bytes.NewReader(body)))
	return w
}

func TestJoinTokenContents(t *testing.T) {
	h, _, _ := newJoinTestHub(t)
	tok := createJoinToken(t, h)
	want := jointoken.Token{
		ID: tok.ID, Secret: tok.Secret, Expires: tok.Expires,
		HubAPI:        "https://203.0.113.10:8080",
		HubCertSHA256: "abc123",
		HubEndpoint:   "203.0.113.10:51820",
		HubPublicKey:  "hubkey=",
		HubAllowedIPs: "10.100.5.0/24",
		HubAPIAddress: "10.100.5.1:8080",
		HubHMACKey:    base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		Address:       "10.100.5.2/24",
	}
	if tok != want {
		t.Fatalf("token contents:\n got %+v\nwant %+v", tok, want)
	}
	// Outstanding tokens reserve their address.
	if next := createJoinToken(t, h); next.Address != "10.100.5.3/24" {
		t.Errorf("second token should get the next address, got %s", next.Address)
	}
}

// WireGuard exposed somewhere other than the API host (its own load
// balancer, a NodePort): WG_PUBLIC_ENDPOINT goes into the token instead.
func TestJoinTokenUsesWGPublicEndpoint(t *testing.T) {
	t.Setenv("WG_PUBLIC_ENDPOINT", "198.51.100.7:31820")
	h, _, _ := newJoinTestHub(t)
	if tok := createJoinToken(t, h); tok.HubEndpoint != "198.51.100.7:31820" {
		t.Fatalf("HubEndpoint = %q", tok.HubEndpoint)
	}
}

func TestJoinRedeemsOnce(t *testing.T) {
	h, s, added := newJoinTestHub(t)
	tok := createJoinToken(t, h)

	w := joinWith(h, tok, testRemoteKey)
	if w.Code != http.StatusCreated {
		t.Fatalf("join: %d %s", w.Code, w.Body.String())
	}
	var res jointoken.JoinResponse
	json.NewDecoder(w.Body).Decode(&res)
	if res.Status != "approved" {
		t.Errorf("approval is off by default, got %q", res.Status)
	}
	node, err := s.GetNode(context.Background(), res.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if node.Address != "10.100.5.2:8081" || node.Type != "remote" || node.PublicKey != testRemoteKey {
		t.Errorf("unexpected node %+v", node)
	}
	if len(*added) != 1 || (*added)[0] != testRemoteKey+" 10.100.5.2/32" {
		t.Errorf("expected the peer to be added to WireGuard, got %v", *added)
	}

	if w := joinWith(h, tok, testRemoteKey); w.Code != http.StatusForbidden {
		t.Errorf("a used token must be rejected, got %d", w.Code)
	}
	bad := createJoinToken(t, h)
	bad.Secret = "wrong"
	if w := joinWith(h, bad, testRemoteKey); w.Code != http.StatusForbidden {
		t.Errorf("a wrong secret must be rejected, got %d", w.Code)
	}
}

func TestJoinPendingGetsNoTunnel(t *testing.T) {
	h, s, added := newJoinTestHub(t)
	ctx := context.Background()
	settings, _ := s.GetSystemSettings(ctx)
	settings.NodeRequireApproval = true
	if err := s.UpdateSystemSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	tok := createJoinToken(t, h)
	w := joinWith(h, tok, testRemoteKey)
	if w.Code != http.StatusCreated {
		t.Fatalf("join: %d %s", w.Code, w.Body.String())
	}
	var res jointoken.JoinResponse
	json.NewDecoder(w.Body).Decode(&res)
	if res.Status != "pending" {
		t.Fatalf("expected pending, got %q", res.Status)
	}
	if len(*added) != 0 {
		t.Fatal("a pending node must not get a WireGuard peer before approval")
	}
	if peer, err := s.GetWGPeer(ctx, res.NodeID); err != nil || peer.AllowedIPs != "10.100.5.2/32" {
		t.Errorf("peer should be stored for approval time, got %+v (%v)", peer, err)
	}
}

func TestJoinTokenRefusesLocalhost(t *testing.T) {
	h, _, _ := newJoinTestHub(t)
	w := httptest.NewRecorder()
	h.HandleCreateToken(w, httptest.NewRequest(http.MethodPost, "/nodes/join-tokens",
		strings.NewReader(`{"hub_url":"https://localhost:8080"}`)))
	if w.Code != http.StatusBadRequest {
		t.Errorf("Remotes can't reach localhost; expected 400, got %d", w.Code)
	}
}

func TestJoinSendsNodeEnrolledOnlyWhenApproved(t *testing.T) {
	sender := &recordingSender{}
	handlers.SetWebhookSender(sender)
	t.Cleanup(func() { handlers.SetWebhookSender(nil) })

	h, s, _ := newJoinTestHub(t)
	if w := joinWith(h, createJoinToken(t, h), testRemoteKey); w.Code != http.StatusCreated {
		t.Fatalf("join: %d %s", w.Code, w.Body.String())
	}
	if types := sender.types(); len(types) != 1 || types[0] != webhooks.EventNodeEnrolled {
		t.Fatalf("approved join: expected one node.enrolled event, got %v", types)
	}

	ctx := context.Background()
	settings, _ := s.GetSystemSettings(ctx)
	settings.NodeRequireApproval = true
	if err := s.UpdateSystemSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if w := joinWith(h, createJoinToken(t, h), "cmVtb3RlMi1rZXktZm9yLXRlc3RzLTEyMzQ1Njc4OTA="); w.Code != http.StatusCreated {
		t.Fatalf("pending join: %d %s", w.Code, w.Body.String())
	}
	if n := len(sender.types()); n != 1 {
		t.Errorf("pending join must not send node.enrolled yet, got %d events", n)
	}
}

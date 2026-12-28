package tests

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sync"
)

// signRequest signs r like a hub (or a Remote calling its hub) would. r's
// path is as the API mux sees it, with /api already stripped.
func signRequest(r *http.Request, key []byte) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\n%s\n%s\n", ts, r.Method, "/api"+r.URL.RequestURI())
	r.Header.Set("X-Scutum-Hub-Ts", ts)
	r.Header.Set("X-Scutum-Hub-Sig", hex.EncodeToString(mac.Sum(nil)))
}

// A hub never sets its own proxy key as the trusted hub key, so a request
// signed with it (which any Remote can make) is not an admin session there.
func TestHubDoesNotTrustItsOwnProxyKey(t *testing.T) {
	proxyKey := bytes.Repeat([]byte{9}, 32)
	auth.SetHubHMACKey(nil) // a hub: no hub_hmac_key
	t.Cleanup(func() { auth.SetHubHMACKey(nil) })

	reached := false
	h := auth.Middleware(fakeAuthStore{}, []byte("jwt-secret"))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/users", nil)
	signRequest(req, proxyKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || reached {
		t.Fatalf("signed request on a hub: %d (handler reached: %v), want 401", rec.Code, reached)
	}

	// A Remote does trust its hub's key.
	auth.SetHubHMACKey(proxyKey)
	req = httptest.NewRequest(http.MethodGet, "/users", nil)
	signRequest(req, proxyKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !reached {
		t.Fatalf("signed request on a Remote was rejected: %d", rec.Code)
	}
}

func TestRegisterEndpointRequiresNodeSignature(t *testing.T) {
	key := bytes.Repeat([]byte{4}, 32)
	es := &mockEndpointStore{node: store.NodeRecord{ID: "edge-1", PublicKey: "edgekey="}}
	h := handlers.NewWireGuardHandler("wg0", &mockCapturingWG{}, sync.NewHealer(sync.HealerConfig{}, &sync.DefaultWGChecker{}), nil, nil)
	h.SetEndpointStore(es)
	h.SetNodeRequestVerifier(func(r *http.Request) bool { return auth.VerifyRequestSignature(r, key) })

	send := func(sign []byte) int {
		body, _ := json.Marshal(map[string]any{"public_key": "edgekey=", "listen_port": 51820})
		// The route is /network/register-endpoint behind the /api strip.
		req := httptest.NewRequest(http.MethodPost, "/network/register-endpoint", bytes.NewReader(body))
		req.RemoteAddr = "203.0.113.5:4000"
		if sign != nil {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			mac := hmac.New(sha256.New, sign)
			fmt.Fprintf(mac, "%s\n%s\n%s\n", ts, req.Method, "/api/network/register-endpoint")
			req.Header.Set("X-Scutum-Hub-Ts", ts)
			req.Header.Set("X-Scutum-Hub-Sig", hex.EncodeToString(mac.Sum(nil)))
		}
		rec := httptest.NewRecorder()
		h.HandleRegisterEndpoint(rec, req)
		return rec.Code
	}
	if code := send(nil); code != http.StatusUnauthorized {
		t.Errorf("unsigned: %d, want 401", code)
	}
	if code := send(bytes.Repeat([]byte{5}, 32)); code != http.StatusUnauthorized {
		t.Errorf("wrong key: %d, want 401", code)
	}
	if code := send(key); code != http.StatusOK {
		t.Errorf("signed: %d, want 200", code)
	}
	if es.capturedEndpoint != "203.0.113.5:51820" {
		t.Errorf("endpoint = %q", es.capturedEndpoint)
	}
}

// On a hub, a request targeting the hub's own node record is served locally
// instead of being proxied to itself.
func TestProxyToHubSelfIsServedLocally(t *testing.T) {
	handlers.SetIsHub(func(context.Context) bool { return true })
	t.Cleanup(func() { handlers.SetIsHub(nil) })

	s := newTestStore(t)
	ctx := context.Background()
	s.CreateNode(ctx, store.NodeRecord{ID: "hub", Name: "hub", Type: "hub", Address: "192.0.2.1:1", PublicKey: "h", Status: "approved"})
	h := handlers.NewSystemHandler(s, s)
	req := httptest.NewRequest(http.MethodGet, "/system/stats", nil)
	req.Header.Set("X-Target-Node", "hub")
	rec := httptest.NewRecorder()
	h.HandleSystemStats(rec, req)
	// Proxying to 192.0.2.1:1 would fail with 502; served locally it's 200
	// (or 500 where host stats can't be read), never a proxy error.
	if rec.Code == http.StatusBadGateway {
		t.Fatalf("request to the hub's own node was proxied: %d %s", rec.Code, rec.Body.String())
	}
}

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSetupFlow(t *testing.T) {
	var setupBody map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/setup/status":
			w.Write([]byte(`{"complete":false}`))
		case "/api/setup":
			json.NewDecoder(r.Body).Decode(&setupBody)
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"recovery_shares":["a","b","c"],"join":{"node_id":"n-1","status":"approved"}}`))
		case "/api/nodes/join-tokens":
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"token":"join-123"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(true)
	ctx := context.Background()

	if done, err := c.SetupComplete(ctx, srv.URL); err != nil || done {
		t.Fatalf("SetupComplete: %v %v", done, err)
	}
	shares, err := c.Setup(ctx, srv.URL, HubSetup{AdminUsername: "admin", AdminPassword: "pw", MeshAddress: "10.100.0.1/24", ListenPort: 51820})
	if err != nil || len(shares) != 3 {
		t.Fatalf("Setup: %v %v", shares, err)
	}
	if setupBody["install_type"] != "hub" || setupBody["wireguard"].(map[string]any)["address"] != "10.100.0.1/24" {
		t.Fatalf("setup body: %v", setupBody)
	}

	tok, err := c.CreateJoinToken(ctx, srv.URL, "tok", srv.URL)
	if err != nil || tok != "join-123" {
		t.Fatalf("CreateJoinToken: %q %v", tok, err)
	}
	if _, err := c.CreateJoinToken(ctx, srv.URL, "wrong", srv.URL); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("CreateJoinToken with a bad token: %v", err)
	}

	nodeID, shares, err := c.SetupRemote(ctx, srv.URL, "join-123", "admin", "pw", "code")
	if err != nil || nodeID != "n-1" || len(shares) != 3 {
		t.Fatalf("SetupRemote: %q %v %v", nodeID, shares, err)
	}
	if setupBody["install_type"] != "remote" || setupBody["join_token"] != "join-123" {
		t.Fatalf("remote setup body: %v", setupBody)
	}
}

func TestSetupErrorIncludesHubMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "password must be at least 12 characters", http.StatusBadRequest)
	}))
	defer srv.Close()
	_, err := New(true).Setup(context.Background(), srv.URL, HubSetup{})
	if err == nil || !strings.Contains(err.Error(), "at least 12 characters") {
		t.Fatalf("error should carry the hub's reason: %v", err)
	}
}

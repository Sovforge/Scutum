//go:build e2e

package e2e

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// First-run setup, authentication, permissions and login lockout.
func TestSetupAndAuth(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	hub := env.Start("hub", NodeOpts{})
	anon := hub.Anon()

	var status struct {
		Complete          bool `json:"complete"`
		SetupCodeRequired bool `json:"setup_code_required"`
	}
	anon.MustDo(t, "GET", "/setup/status", nil, &status, 200)
	if status.Complete || !status.SetupCodeRequired {
		t.Fatalf("fresh instance status = %+v", status)
	}

	// Setup needs the setup code.
	bad := map[string]any{
		"setup_code": "wrong-code", "install_type": "hub",
		"kms":       map[string]any{"provider": "local", "local": map[string]any{"key_file": "/secrets/kms.key"}},
		"wireguard": map[string]any{"listen_port": 51820, "address": "10.100.0.1/24"},
		"admin":     map[string]any{"username": adminUser, "password": adminPassword},
		"recovery":  map[string]any{"n_shares": 3, "threshold": 2},
	}
	anon.MustDo(t, "POST", "/setup", bad, nil, 401)

	hub.SetupHub()
	if codes, _ := hub.Setup["admin_recovery_codes"].([]any); len(codes) == 0 {
		t.Error("setup returned no admin recovery codes")
	}
	if shares, _ := hub.Setup["recovery_shares"].([]any); len(shares) != 3 {
		t.Errorf("setup returned %d recovery shares, want 3", len(shares))
	}
	if st, _, _ := anon.Do("POST", "/setup", bad, nil); st == 200 {
		t.Error("setup could be run a second time")
	}

	// Unauthenticated requests are refused; self-registration is gone.
	anon.MustDo(t, "GET", "/nodes", nil, nil, 401)
	if st, _, _ := anon.Do("POST", "/auth/register", map[string]string{"username": "x", "password": "Xx-Long-Pass-2026!"}, nil); st == 200 || st == 201 {
		t.Error("self-registration is open")
	}

	// A viewer can read but not administer.
	hub.Admin.MustDo(t, "POST", "/users", map[string]any{"username": "vera", "password": "Vera-Viewer-Pass-2026!", "roles": []string{"viewer"}}, nil, 200, 201)
	viewer := hub.Login("vera", "Vera-Viewer-Pass-2026!")
	viewer.MustDo(t, "GET", "/nodes", nil, nil, 200)
	viewer.MustDo(t, "POST", "/users", map[string]any{"username": "eve", "password": "Eve-Long-Pass-2026!", "roles": []string{"admin"}}, nil, 403)
	viewer.MustDo(t, "POST", "/nodes/join-tokens", map[string]any{"hub_url": "https://hub:8443"}, nil, 403)

	// Five wrong passwords put the account into a backoff, even for the
	// right password. (Spaced out to stay under the per-address rate limit.)
	for i := 0; i < 5; i++ {
		anon.MustDo(t, "POST", "/auth/login", map[string]string{"username": "vera", "password": "wrong"}, nil, 401)
		time.Sleep(600 * time.Millisecond)
	}
	time.Sleep(600 * time.Millisecond)
	_, body, _ := anon.Do("POST", "/auth/login", map[string]string{"username": "vera", "password": "Vera-Viewer-Pass-2026!"}, nil)
	if !strings.Contains(body, "too_many_attempts") {
		t.Errorf("login during backoff: %s", body)
	}

	// Metrics are served (public unless METRICS_TOKEN is set).
	anon.MustDo(t, "GET", "/metrics", nil, nil, 200)
}

// The audit log reaches a SIEM forwarder exactly once per entry.
func TestAuditForwarding(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	recv := newReceiver(t)
	hub := env.Start("hub", NodeOpts{})
	hub.SetupHub()

	hub.Admin.MustDo(t, "POST", "/audit/forwarders", map[string]string{"name": "siem", "url": recv.URL + "/siem", "format": "json"}, nil, 200, 201)
	createUsers := func(names ...string) {
		for _, u := range names {
			hub.Admin.MustDo(t, "POST", "/users", map[string]any{"username": u, "password": "Fwd-User-Pass-2026!", "roles": []string{"viewer"}}, nil, 200, 201)
		}
	}
	countCreated := func() int {
		n := 0
		for _, r := range recv.All("/siem") {
			n += strings.Count(string(r.Body), `"USER_CREATED"`)
		}
		return n
	}

	createUsers("fwd1", "fwd2", "fwd3")
	waitFor(t, 75*time.Second, "3 USER_CREATED entries forwarded", func() (bool, string) {
		n := countCreated()
		return n >= 3, "got " + strconv.Itoa(n)
	})
	// Another forwarding round (every 30s) must not resend them.
	time.Sleep(40 * time.Second)
	if n := countCreated(); n != 3 {
		t.Fatalf("USER_CREATED forwarded %d times, want 3 (duplicates)", n)
	}
	createUsers("fwd4")
	waitFor(t, 75*time.Second, "4th USER_CREATED forwarded", func() (bool, string) {
		n := countCreated()
		return n == 4, "got " + strconv.Itoa(n)
	})
}

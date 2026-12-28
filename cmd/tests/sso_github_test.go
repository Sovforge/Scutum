package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
)

type fakeGitHubUser struct {
	ID     int64
	Login  string
	Name   string
	Emails []map[string]any
}

// fakeGitHub serves the OAuth token endpoint and the two REST endpoints the
// SSO handler reads, the way GitHub Enterprise Server lays them out
// (/login/oauth/..., /api/v3/...). The access token is the user's login, so
// one server can stand in for several people.
func fakeGitHub(t *testing.T, users map[string]fakeGitHubUser) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/oauth/access_token":
			r.ParseForm()
			json.NewEncoder(w).Encode(map[string]string{"access_token": r.Form.Get("code"), "token_type": "bearer"})
		case "/api/v3/user", "/api/v3/user/emails":
			u, ok := users[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"message":"Bad credentials"}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/emails") {
				json.NewEncoder(w).Encode(u.Emails)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": u.ID, "login": u.Login, "name": u.Name})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newSSOTest(t *testing.T, users map[string]fakeGitHubUser) (*store.Store, http.Handler, []byte) {
	t.Helper()
	gh := fakeGitHub(t, users)
	t.Setenv("SSO_GITHUB_URL", gh.URL)
	t.Setenv("SSO_GITHUB_CLIENT_ID", "cid")
	t.Setenv("SSO_GITHUB_CLIENT_SECRET", "csecret")
	t.Setenv("SSO_REDIRECT_BASE_URL", "https://scutum.test")

	st, err := store.New(context.Background(), ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	secret := []byte("test-secret-test-secret-test-secret")
	h := handlers.NewSSOHandler(st, secret)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/auth/sso/providers", h.HandleProviders)
	mux.HandleFunc("GET /api/auth/sso/{provider}", h.HandleLogin)
	mux.HandleFunc("GET /api/auth/sso/{provider}/callback", h.HandleCallback)
	return st, mux, secret
}

// ssoLogin runs the browser's side of the flow: start the login, then come
// back to the callback with the given code. It returns the final redirect.
func ssoLogin(t *testing.T, mux http.Handler, code string, sendCookie bool) string {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/sso/github", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("login: status %d: %s", rec.Code, rec.Body)
	}
	authURL, _ := url.Parse(rec.Header().Get("Location"))
	if !strings.HasSuffix(authURL.Path, "/login/oauth/authorize") {
		t.Fatalf("login redirected to %s", authURL)
	}
	if got := authURL.Query().Get("redirect_uri"); got != "https://scutum.test/api/auth/sso/github/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
	state := authURL.Query().Get("state")

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/github/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil)
	if sendCookie {
		for _, c := range rec.Result().Cookies() {
			req.AddCookie(c)
		}
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("callback: status %d: %s", rec.Code, rec.Body)
	}
	return rec.Header().Get("Location")
}

func ssoClaims(t *testing.T, location string, secret []byte) auth.Claims {
	t.Helper()
	tok, ok := strings.CutPrefix(location, "/login#sso-token=")
	if !ok {
		t.Fatalf("expected a session token, got redirect %q", location)
	}
	c, err := auth.ValidateJWT(tok, secret)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func verified(email string) []map[string]any {
	return []map[string]any{{"email": email, "primary": true, "verified": true}}
}

func TestSSOGitHubCreatesAndReusesAccount(t *testing.T) {
	_, mux, secret := newSSOTest(t, map[string]fakeGitHubUser{
		"alice": {ID: 101, Login: "alice", Name: "Alice", Emails: verified("alice@example.com")},
	})

	first := ssoClaims(t, ssoLogin(t, mux, "alice", true), secret)
	if first.Username != "Alice" {
		t.Fatalf("username = %q, want Alice", first.Username)
	}
	second := ssoClaims(t, ssoLogin(t, mux, "alice", true), secret)
	if second.UserID != first.UserID {
		t.Fatalf("second login got a different account: %s vs %s", second.UserID, first.UserID)
	}
}

func TestSSOGitHubLinksOnlyVerifiedEmail(t *testing.T) {
	st, mux, secret := newSSOTest(t, map[string]fakeGitHubUser{
		// Claims the admin's address, but GitHub hasn't verified it.
		"mallory": {ID: 666, Login: "mallory", Emails: []map[string]any{
			{"email": "admin@example.com", "primary": true, "verified": false},
		}},
		"admin": {ID: 1, Login: "admin-gh", Emails: []map[string]any{
			{"email": "old@example.com", "primary": true, "verified": false},
			{"email": "admin@example.com", "primary": false, "verified": true},
		}},
	})
	ctx := context.Background()
	if err := st.CreateUserWithEmail(ctx, "admin-id", "admin", "admin@example.com"); err != nil {
		t.Fatal(err)
	}

	m := ssoClaims(t, ssoLogin(t, mux, "mallory", true), secret)
	if m.UserID == "admin-id" {
		t.Fatal("an unverified email was linked to the existing admin account")
	}

	a := ssoClaims(t, ssoLogin(t, mux, "admin", true), secret)
	if a.UserID != "admin-id" || a.Username != "admin" {
		t.Fatalf("verified email should link to the admin account, got %s/%s", a.UserID, a.Username)
	}
}

func TestSSOGitHubUsernameCollision(t *testing.T) {
	_, mux, secret := newSSOTest(t, map[string]fakeGitHubUser{
		"a1": {ID: 11, Login: "a1", Name: "Alex"},
		"a2": {ID: 12, Login: "a2", Name: "Alex"},
	})
	if u := ssoClaims(t, ssoLogin(t, mux, "a1", true), secret).Username; u != "Alex" {
		t.Fatalf("first = %q", u)
	}
	if u := ssoClaims(t, ssoLogin(t, mux, "a2", true), secret).Username; u != "Alex-2" {
		t.Fatalf("second = %q, want Alex-2", u)
	}
}

func TestSSOGitHubFailures(t *testing.T) {
	_, mux, _ := newSSOTest(t, map[string]fakeGitHubUser{
		"alice": {ID: 101, Login: "alice"},
	})

	// The state cookie is what ties the callback to the browser that started
	// the login; without it the callback is a possible login-CSRF.
	if loc := ssoLogin(t, mux, "alice", false); loc != "/login#sso-error=invalid_state" {
		t.Fatalf("no cookie: %q", loc)
	}
	// GitHub rejects the token: must not turn into a login as user id 0.
	if loc := ssoLogin(t, mux, "nobody", true); loc != "/login#sso-error=userinfo_failed" {
		t.Fatalf("bad token: %q", loc)
	}

	// The user cancels on GitHub's consent screen.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/sso/github", nil))
	authURL, _ := url.Parse(rec.Header().Get("Location"))
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/github/callback?error=access_denied&state="+authURL.Query().Get("state"), nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); loc != "/login#sso-error=access_denied" {
		t.Fatalf("denied: %q", loc)
	}

	// A provider that isn't configured isn't offered.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/sso/keycloak", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured provider: status %d", rec.Code)
	}
}

package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/handlers"
)

// SSO must follow the same MFA rules as password login: a user with TOTP
// enabled has to enter a code, and "Require MFA" limits a user without TOTP
// to setting it up.
func TestSSOAppliesMFARules(t *testing.T) {
	ctx := context.Background()
	st, ssoMux, secret := newSSOTest(t, map[string]fakeGitHubUser{
		"alice": {ID: 101, Login: "alice", Name: "Alice", Emails: verified("alice@example.com")},
	})

	ah := handlers.NewAuthHandler(st, secret)
	mw := auth.Middleware(st, secret)
	api := http.NewServeMux()
	api.Handle("GET /api/nodes", mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })))
	api.Handle("POST /api/auth/sso/totp", mw(http.HandlerFunc(ah.HandleSSOTOTP)))
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec
	}

	// No TOTP, no policy: a full session.
	first := ssoClaims(t, ssoLogin(t, ssoMux, "alice", true), secret)
	if first.Scope != "" {
		t.Fatalf("plain SSO login got scope %q", first.Scope)
	}
	fullTok, _ := auth.IssueJWT(first.UserID, first.Username, secret, time.Hour)

	// TOTP enabled: SSO only hands out a pending session.
	totpSecret, _ := auth.GenerateTOTPSecret()
	st.SetUserTOTPSecret(ctx, first.UserID, totpSecret)
	st.SetUserTOTPEnabled(ctx, first.UserID, true)
	loc := ssoLogin(t, ssoMux, "alice", true)
	pending, ok := strings.CutPrefix(loc, "/login#sso-totp=")
	if !ok {
		t.Fatalf("user with TOTP got %q, want a TOTP prompt", loc)
	}
	if r := call("GET", "/api/nodes", pending, ""); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "totp_required") {
		t.Fatalf("pending SSO session used the API: %d %s", r.Code, r.Body)
	}
	if r := call("POST", "/api/auth/sso/totp", fullTok, `{"code":"`+totpNow(t, totpSecret)+`"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("a normal session was accepted for the TOTP step: %d", r.Code)
	}
	if r := call("POST", "/api/auth/sso/totp", pending, `{"code":"000000"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("wrong code: %d %s", r.Code, r.Body)
	}
	if ls, _ := st.GetLoginState(ctx, first.UserID); ls.Failed != 1 {
		t.Fatalf("wrong SSO TOTP code not counted: %+v", ls)
	}
	r := call("POST", "/api/auth/sso/totp", pending, `{"code":"`+totpNow(t, totpSecret)+`"}`)
	var out struct {
		Token string `json:"token"`
	}
	json.Unmarshal(r.Body.Bytes(), &out)
	if r.Code != http.StatusOK || out.Token == "" {
		t.Fatalf("TOTP step: %d %s", r.Code, r.Body)
	}
	if r := call("GET", "/api/nodes", out.Token, ""); r.Code != http.StatusOK {
		t.Fatalf("session after TOTP: %d %s", r.Code, r.Body)
	}

	// Require MFA, no TOTP: an MFA-setup-only session.
	st.SetUserTOTPEnabled(ctx, first.UserID, false)
	settings, _ := st.GetSystemSettings(ctx)
	settings.AuthRequireMFA = true
	st.UpdateSystemSettings(ctx, settings)
	loc = ssoLogin(t, ssoMux, "alice", true)
	tok, ok := strings.CutSuffix(strings.TrimPrefix(loc, "/login#sso-token="), "&mfa-setup=1")
	if !ok {
		t.Fatalf("Require MFA: redirect %q has no mfa-setup flag", loc)
	}
	if c, err := auth.ValidateJWT(tok, secret); err != nil || c.Scope != auth.ScopeMFASetup {
		t.Fatalf("Require MFA: scope %q, err %v", c.Scope, err)
	}
}

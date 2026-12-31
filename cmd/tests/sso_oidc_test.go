package tests

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
)

// fakeOIDC is a minimal OpenID provider: discovery, JWKS and a token
// endpoint whose ID token carries the claims registered for the code.
func fakeOIDC(t *testing.T, claimsByCode map[string]map[string]any) *httptest.Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                srv.URL,
				"authorization_endpoint":                srv.URL + "/authorize",
				"token_endpoint":                        srv.URL + "/token",
				"jwks_uri":                              srv.URL + "/jwks",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/jwks":
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
				"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
				"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/token":
			r.ParseForm()
			claims := map[string]any{
				"iss": srv.URL, "aud": "cid",
				"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
			}
			for k, v := range claimsByCode[r.Form.Get("code")] {
				claims[k] = v
			}
			hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
			body, _ := json.Marshal(claims)
			signing := b64(hdr) + "." + b64(body)
			sum := sha256.Sum256([]byte(signing))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "at", "token_type": "bearer", "id_token": signing + "." + b64(sig),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSSOOIDCLinksOnlyVerifiedEmail(t *testing.T) {
	idp := fakeOIDC(t, map[string]map[string]any{
		"unverified": {"sub": "u-1", "email": "admin@example.com", "email_verified": false, "name": "Mallory"},
		"verified":   {"sub": "u-2", "email": "admin@example.com", "email_verified": true, "name": "Admin"},
	})
	t.Setenv("SSO_OIDC_CLIENT_ID", "cid")
	t.Setenv("SSO_OIDC_CLIENT_SECRET", "csecret")
	t.Setenv("SSO_OIDC_ISSUER_URL", idp.URL)
	t.Setenv("SSO_REDIRECT_BASE_URL", "https://scutum.test")

	st, err := store.New(context.Background(), ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateUserWithEmail(context.Background(), "admin-id", "admin", "admin@example.com"); err != nil {
		t.Fatal(err)
	}

	secret := []byte("test-secret-test-secret-test-secret")
	h := handlers.NewSSOHandler(st, secret)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/auth/sso/{provider}", h.HandleLogin)
	mux.HandleFunc("GET /api/auth/sso/{provider}/callback", h.HandleCallback)

	login := func(code string) string {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/sso/oidc", nil))
		authURL, _ := url.Parse(rec.Header().Get("Location"))
		if !strings.HasPrefix(authURL.String(), idp.URL+"/authorize") {
			t.Fatalf("login redirected to %s (body %s)", authURL, rec.Body)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/oidc/callback?code="+code+"&state="+url.QueryEscape(authURL.Query().Get("state")), nil)
		for _, c := range rec.Result().Cookies() {
			req.AddCookie(c)
		}
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Header().Get("Location")
	}

	if c := ssoClaims(t, login("unverified"), secret); c.UserID == "admin-id" {
		t.Fatal("email_verified=false was linked to the existing admin account")
	}
	if c := ssoClaims(t, login("verified"), secret); c.UserID != "admin-id" {
		t.Fatalf("email_verified=true should link to admin, got %s/%s", c.UserID, c.Username)
	}

	// A user disabled through SCIM must not get a session via SSO.
	if err := st.SCIMUpdateUser(context.Background(), "admin-id", "admin", "admin@example.com", false); err != nil {
		t.Fatal(err)
	}
	if loc := login("verified"); !strings.Contains(loc, "sso-error=account_disabled") {
		t.Fatalf("disabled user signed in via SSO: redirected to %s", loc)
	}
}

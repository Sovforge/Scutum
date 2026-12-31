package tests

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
)

func totpNow(t *testing.T, secret string) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(strings.ToUpper(secret), "="))
	if err != nil {
		t.Fatal(err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(time.Now().Unix()/30))
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	h := m.Sum(nil)
	o := h[len(h)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[o:o+4])&0x7fffffff)%1000000)
}

// With "Require MFA" on, a user without MFA gets a session that can only set
// up MFA; the rest of the API refuses it until MFA is enabled.
func TestRequireMFAIsEnforcedByTheAPI(t *testing.T) {
	ctx := context.Background()
	st, err := store.New(ctx, ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings, _ := st.GetSystemSettings(ctx)
	settings.AuthRequireMFA = true
	if err := st.UpdateSystemSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("Dave-Pass-2026-xyz!")
	if err := st.CreateUser(ctx, "u1", "dave", hash); err != nil {
		t.Fatal(err)
	}

	secret := []byte("test-secret-test-secret-test-secret")
	ah := handlers.NewAuthHandler(st, secret)
	mux := http.NewServeMux()
	mw := auth.Middleware(st, secret)
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.Handle("GET /api/auth/me", mw(http.HandlerFunc(ok)))
	mux.Handle("GET /api/nodes", mw(http.HandlerFunc(ok)))
	mux.Handle("POST /api/auth/mfa/setup", mw(http.HandlerFunc(ah.HandleMFASetup)))
	mux.Handle("POST /api/auth/mfa/enable", mw(http.HandlerFunc(ah.HandleMFAEnable)))
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	rec := httptest.NewRecorder()
	ah.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"dave","password":"Dave-Pass-2026-xyz!"}`)))
	var login struct {
		Token            string `json:"token"`
		MFASetupRequired bool   `json:"mfa_setup_required"`
	}
	json.Unmarshal(rec.Body.Bytes(), &login)
	if rec.Code != http.StatusOK || !login.MFASetupRequired {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}

	if r := call("GET", "/api/nodes", login.Token, ""); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "mfa_setup_required") {
		t.Fatalf("setup-only session used the API: %d %s", r.Code, r.Body)
	}
	if r := call("GET", "/api/auth/me", login.Token, ""); r.Code != http.StatusOK {
		t.Fatalf("/auth/me: %d", r.Code)
	}

	r := call("POST", "/api/auth/mfa/setup", login.Token, "")
	var setup struct {
		Secret string `json:"secret"`
	}
	json.Unmarshal(r.Body.Bytes(), &setup)
	r = call("POST", "/api/auth/mfa/enable", login.Token, `{"code":"`+totpNow(t, setup.Secret)+`"}`)
	var enabled struct {
		Enabled bool   `json:"enabled"`
		Token   string `json:"token"`
	}
	json.Unmarshal(r.Body.Bytes(), &enabled)
	if r.Code != http.StatusOK || !enabled.Enabled || enabled.Token == "" {
		t.Fatalf("enable: %d %s", r.Code, r.Body)
	}
	if r := call("GET", "/api/nodes", enabled.Token, ""); r.Code != http.StatusOK {
		t.Fatalf("full session after enabling MFA: %d %s", r.Code, r.Body)
	}
	// The old setup-only token stays limited.
	if r := call("GET", "/api/nodes", login.Token, ""); r.Code != http.StatusForbidden {
		t.Fatalf("setup-only token became full: %d", r.Code)
	}
}

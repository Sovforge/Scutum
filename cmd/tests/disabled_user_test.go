package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
)

// A user deactivated through SCIM ("active": false) or deleted must lose
// access at once: sessions, API keys and password login.
func TestDisabledUserLosesAccess(t *testing.T) {
	ctx := context.Background()
	st, err := store.New(ctx, ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const password = "Disabled-User-Pass-2026!"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SCIMCreateUser(ctx, "u1", "carol", "carol@example.com", hash); err != nil {
		t.Fatal(err)
	}
	secret := []byte("test-secret-test-secret-test-secret")
	jwt, err := auth.IssueJWT("u1", "carol", secret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	const apiKey = "scutum_test_key_0123456789abcdef"
	if err := st.CreateAPIKey(ctx, "k1", "u1", "ci", auth.HashAPIKey(apiKey), nil); err != nil {
		t.Fatal(err)
	}

	protected := auth.Middleware(st, secret)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	call := func(header, value string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		req.Header.Set(header, value)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		return rec.Code
	}
	login := func() int {
		h := handlers.NewAuthHandler(st, secret)
		rec := httptest.NewRecorder()
		h.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
			strings.NewReader(`{"username":"carol","password":"`+password+`"}`)))
		return rec.Code
	}

	if c := call("Authorization", "Bearer "+jwt); c != http.StatusOK {
		t.Fatalf("active user, JWT: %d", c)
	}
	if c := call("X-API-Key", apiKey); c != http.StatusOK {
		t.Fatalf("active user, API key: %d", c)
	}
	if c := login(); c != http.StatusOK {
		t.Fatalf("active user, login: %d", c)
	}

	if err := st.SCIMUpdateUser(ctx, "u1", "carol", "carol@example.com", false); err != nil {
		t.Fatal(err)
	}
	if c := call("Authorization", "Bearer "+jwt); c != http.StatusUnauthorized {
		t.Fatalf("disabled user, JWT: %d, want 401", c)
	}
	if c := call("X-API-Key", apiKey); c != http.StatusUnauthorized {
		t.Fatalf("disabled user, API key: %d, want 401", c)
	}
	if c := login(); c != http.StatusUnauthorized {
		t.Fatalf("disabled user, login: %d, want 401", c)
	}

	// Reactivated: access comes back.
	if err := st.SCIMUpdateUser(ctx, "u1", "carol", "carol@example.com", true); err != nil {
		t.Fatal(err)
	}
	if c := call("Authorization", "Bearer "+jwt); c != http.StatusOK {
		t.Fatalf("reactivated user, JWT: %d", c)
	}

	// Deleted: the still-valid JWT stops working.
	if err := st.DeleteUser(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if c := call("Authorization", "Bearer "+jwt); c != http.StatusUnauthorized {
		t.Fatalf("deleted user, JWT: %d, want 401", c)
	}
}

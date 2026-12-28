package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"

	scutumacme "scutum/cmd/internal/acme"
)

func TestACMEChallengeHandler(t *testing.T) {
	m, err := scutumacme.New(scutumacme.Config{
		Domain: "hub.example.com", Email: "ops@example.com", CacheDir: t.TempDir(),
		DirectoryURL: "https://acme.invalid/dir",
	})
	if err != nil {
		t.Fatal(err)
	}
	h := m.ChallengeHandler("hub.example.com", ":8443")

	// Some CAs send the port in Host. Must reach the token lookup (404 for
	// an unknown token), not be refused by the host whitelist (403).
	req := httptest.NewRequest(http.MethodGet, "http://hub.example.com/.well-known/acme-challenge/unknown", nil)
	req.Host = "hub.example.com:80"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("challenge with Host port: %d %s", rec.Code, rec.Body)
	}

	// Plain HTTP redirects to HTTPS on the port the API listens on.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://hub.example.com/api/health", nil))
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusMovedPermanently || loc != "https://hub.example.com:8443/api/health" {
		t.Fatalf("redirect: %d %q", rec.Code, loc)
	}
	rec = httptest.NewRecorder()
	scutumHandler443 := m.ChallengeHandler("hub.example.com", ":443")
	scutumHandler443.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://hub.example.com/x", nil))
	if loc := rec.Header().Get("Location"); loc != "https://hub.example.com/x" {
		t.Fatalf("redirect on 443: %q", loc)
	}

	if _, err := scutumacme.New(scutumacme.Config{Domain: "d", Email: "e", CacheDir: t.TempDir(), CAFile: "/nonexistent.pem"}); err == nil {
		t.Fatal("a missing ACME_CA_FILE was accepted")
	}
}

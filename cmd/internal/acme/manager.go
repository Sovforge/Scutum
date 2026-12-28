package acme

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	goacme "golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// Config holds ACME configuration read from environment variables.
// ACME is only active when Domain and Email are both non-empty.
type Config struct {
	Domain   string // ACME_DOMAIN
	Email    string // ACME_EMAIL
	Staging  bool   // ACME_STAGING
	CacheDir string // ACME_CACHE_DIR (default: <secretsDir>/acme)
	// DirectoryURL points at another ACME CA (ZeroSSL, step-ca, an internal
	// CA, ...) instead of Let's Encrypt. Takes precedence over Staging.
	DirectoryURL string // ACME_DIRECTORY_URL
	// CAFile is a PEM bundle to trust for the ACME server's own HTTPS
	// certificate, for CAs with a private root.
	CAFile string // ACME_CA_FILE
}

// FromEnv builds a Config from environment variables.
func FromEnv(secretsDir string) Config {
	cacheDir := os.Getenv("ACME_CACHE_DIR")
	if cacheDir == "" {
		cacheDir = filepath.Join(secretsDir, "acme")
	}
	return Config{
		Domain:   os.Getenv("ACME_DOMAIN"),
		Email:    os.Getenv("ACME_EMAIL"),
		Staging:  os.Getenv("ACME_STAGING") == "true",
		CacheDir: cacheDir,

		DirectoryURL: os.Getenv("ACME_DIRECTORY_URL"),
		CAFile:       os.Getenv("ACME_CA_FILE"),
	}
}

// Enabled returns true when both Domain and Email are set.
func (c Config) Enabled() bool {
	return c.Domain != "" && c.Email != ""
}

// Manager wraps autocert.Manager for automatic certificate provisioning.
type Manager struct {
	m *autocert.Manager
}

// New creates a Manager. Call only when cfg.Enabled() is true.
func New(cfg Config) (*Manager, error) {
	m := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(cfg.Domain),
		Cache:      autocert.DirCache(cfg.CacheDir),
		Email:      cfg.Email,
	}
	dir := ""
	switch {
	case cfg.DirectoryURL != "":
		dir = cfg.DirectoryURL
	case cfg.Staging:
		dir = "https://acme-staging-v02.api.letsencrypt.org/directory"
	}
	if dir != "" || cfg.CAFile != "" {
		client := &goacme.Client{DirectoryURL: dir}
		if cfg.CAFile != "" {
			pem, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return nil, fmt.Errorf("read ACME_CA_FILE: %w", err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("ACME_CA_FILE %s has no PEM certificates", cfg.CAFile)
			}
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			client.HTTPClient = &http.Client{Transport: tr}
		}
		m.Client = client
	}
	return &Manager{m: m}, nil
}

// TLSConfig returns a *tls.Config that serves ACME-provisioned certificates.
func (m *Manager) TLSConfig() *tls.Config {
	return m.m.TLSConfig()
}

// ChallengeHandler wraps next with the ACME HTTP-01 challenge responder.
// Mount this on port 80; all non-challenge requests are redirected to HTTPS.
//
// httpsAddr is the API's listen address (":8443"); the redirect keeps its
// port unless it is 443.
func (m *Manager) ChallengeHandler(domain, httpsAddr string) http.Handler {
	authority := domain
	if _, port, err := net.SplitHostPort(httpsAddr); err == nil && port != "" && port != "443" {
		authority = net.JoinHostPort(domain, port)
	}
	h := m.m.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := "https://" + authority + r.URL.RequestURI()
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Some CAs (Pebble, and RFC 8555 allows it) send "Host: name:80".
		// autocert's host whitelist compares the whole value and answers 403,
		// failing every HTTP-01 challenge, so drop the port first.
		if host, _, err := net.SplitHostPort(r.Host); err == nil {
			r = r.Clone(r.Context())
			r.Host = host
		}
		h.ServeHTTP(w, r)
	})
}

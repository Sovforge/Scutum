package tests

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/utils"
)

func remoteSetupBody(hubEndpoint string) []byte {
	body, _ := json.Marshal(map[string]any{
		"install_type": "remote",
		"kms":          map[string]any{"provider": "local"},
		"admin":        map[string]string{"username": "admin", "password": "ValidPassword123"},
		"wireguard": map[string]any{
			"address":         "10.100.5.2/24",
			"hub_endpoint":    hubEndpoint,
			"hub_public_key":  testRemoteKey,
			"hub_allowed_ips": "10.100.5.0/24",
		},
	})
	return body
}

// An unresolvable hub name fails setup quickly with a clear reason, before
// any state (KMS config, WireGuard) is written, and the failure is logged.
func TestSetupRejectsUnresolvableHubBeforeChangingAnything(t *testing.T) {
	orig := handlers.GetLogger()
	handlers.SetLogger(utils.InitLogger(slog.LevelInfo, false))
	t.Cleanup(func() { handlers.SetLogger(orig) })

	for _, c := range []struct{ host, wantHint string }{
		{"scutum-test-hub.local", "mDNS"},
		{"scutum-test-hub.invalid", "IP address"},
	} {
		t.Run(c.host, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "kms.toml")
			h := handlers.NewSetupHandler(&mockSetupStore{}, cfgPath, func(kms.Provider) {})
			rec := httptest.NewRecorder()
			h.HandleSetup(rec, httptest.NewRequest(http.MethodPost, "/setup", bytes.NewReader(remoteSetupBody(c.host+":51820"))))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			msg := rec.Body.String()
			if !strings.Contains(msg, c.host) || !strings.Contains(msg, c.wantHint) {
				t.Errorf("message %q should name %s and mention %q", msg, c.host, c.wantHint)
			}
			if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
				t.Error("KMS config was written although setup was rejected")
			}

			logged := false
			for _, e := range utils.GetLogEntries() {
				if e.Message == "setup failed" {
					logged = true
				}
			}
			if !logged {
				t.Error("setup failure was not logged")
			}
		})
	}
}

func TestJoinTokenWarnsAboutHardToResolveHubAddresses(t *testing.T) {
	h, _, _ := newJoinTestHub(t)
	for _, c := range []struct {
		url  string
		warn bool
	}{
		{"https://zimaos.local:8086", true},
		{"https://zimaos:8086", true},
		{"https://192.168.50.72:8086", false},
		{"https://hub.example.com:8086", false},
	} {
		rec := httptest.NewRecorder()
		h.HandleCreateToken(rec, httptest.NewRequest(http.MethodPost, "/nodes/join-tokens",
			strings.NewReader(`{"hub_url":"`+c.url+`"}`)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: create token: %d %s", c.url, rec.Code, rec.Body.String())
		}
		var resp struct{ Warning string }
		json.NewDecoder(rec.Body).Decode(&resp)
		if (resp.Warning != "") != c.warn {
			t.Errorf("%s: warning = %q, want warning=%v", c.url, resp.Warning, c.warn)
		}
	}
}

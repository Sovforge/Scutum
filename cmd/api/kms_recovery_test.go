package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// A lost local KMS key is restored by several key holders, one share each.
func TestKMSRecoveryNeedsDifferentKeyHolders(t *testing.T) {
	logger = utils.InitLogger(slog.LevelError, false)
	restarted := make(chan struct{}, 1)
	restartProcess = func() { restarted <- struct{}{} }

	ctx := context.Background()
	dataDir, secretsDir := t.TempDir(), t.TempDir()
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv("SECRETS_DIR", secretsDir)
	t.Setenv("DATABASE_URL", "")
	keyPath := filepath.Join(secretsDir, "kms.key")

	// An installation: key, data sealed with it, users, recovery shares.
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(200 - i)
	}
	provider, _ := kms.NewLocalKeyProviderFromKey(key, keyPath)
	st, err := store.New(ctx, filepath.Join(dataDir, "scutum.db"), provider)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	st.SetSecret(ctx, "jwt_secret", []byte("s"))
	for _, u := range []struct{ id, name, role string }{
		{"u-admin", "admin", "role_admin"}, {"u-h2", "holder2", "role_key_holder"}, {"u-v", "viewer", "role_viewer"},
	} {
		hash, _ := auth.HashPassword(u.name + "-Pass-2026!")
		if err := st.CreateUser(ctx, u.id, u.name, hash); err != nil {
			t.Fatal(err)
		}
		if err := st.SetUserRoles(ctx, u.id, []string{u.role}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	shares, _ := kms.EmergencySetup(key, 3, 2)
	os.WriteFile(filepath.Join(secretsDir, "kms.toml"), []byte("provider = \"local\"\n\n[local]\nkey_file = \""+keyPath+"\"\n"), 0600)
	kms.WriteRecoveryInfo(secretsDir, 3, 2)
	// The key file is lost.

	rec := newKMSRecovery(ctx, secretsDir)
	if rec.authStore == nil {
		t.Fatal("users should be readable without the key")
	}
	defer rec.authStore.Close()
	submit := func(user, share string) (int, string) {
		body, _ := json.Marshal(keyShareRequest{Username: user, Password: user + "-Pass-2026!", Share: share})
		w := httptest.NewRecorder()
		rec.handleSubmit(w, httptest.NewRequest(http.MethodPost, "/api/recovery/key-share", strings.NewReader(string(body))))
		return w.Code, w.Body.String()
	}

	if code, body := submit("viewer", shares[0].String()); code != http.StatusForbidden {
		t.Fatalf("viewer: %d %s", code, body)
	}
	if code, body := submit("admin", shares[0].String()); code != http.StatusAccepted {
		t.Fatalf("admin share: %d %s", code, body)
	}
	if code, _ := submit("admin", shares[1].String()); code != http.StatusConflict {
		t.Fatalf("one holder submitted two shares: %d", code)
	}
	if _, err := os.Stat(keyPath); err == nil {
		t.Fatal("key written before the threshold was met")
	}
	if code, body := submit("holder2", shares[1].String()); code != http.StatusOK || !strings.Contains(body, `"restored":true`) {
		t.Fatalf("second holder: %d %s", code, body)
	}
	<-restarted

	restored, err := kms.LoadLocalKeyProvider(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := store.New(ctx, filepath.Join(dataDir, "scutum.db"), restored)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if v, err := st2.GetSecret(ctx, "jwt_secret"); err != nil || string(v) != "s" {
		t.Fatalf("data after restore: %q %v", v, err)
	}
}

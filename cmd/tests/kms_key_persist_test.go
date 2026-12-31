package tests

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/store"
)

func TestLoadLocalKeyProviderNeverGenerates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kms.key")
	if _, err := kms.LoadLocalKeyProvider(path); !errors.Is(err, kms.ErrLocalKeyMissing) {
		t.Fatalf("missing key: %v", err)
	}
}

// Emergency recovery re-encrypts every DEK under a new key. The new key must
// reach the key file, or the next start loads the old one and nothing
// decrypts.
func TestEmergencyRecoverSavesNewKey(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "kms.key")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	provider, err := kms.NewLocalKeyProviderFromKey(key, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.SaveMasterKey(); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(ctx, filepath.Join(dir, "db.sqlite"), provider)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSecret(ctx, "jwt_secret", []byte("value")); err != nil {
		t.Fatal(err)
	}
	shares, err := kms.EmergencySetup(key, 3, 2)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := kms.EmergencyRecover(ctx, st, provider, shares[:2], 3, 2); err != nil {
		t.Fatal(err)
	}

	// "Restart": load the key file and read the secret with it.
	reloaded, err := kms.LoadLocalKeyProvider(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := store.New(ctx, filepath.Join(dir, "db.sqlite"), reloaded)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if v, err := st2.GetSecret(ctx, "jwt_secret"); err != nil || string(v) != "value" {
		t.Fatalf("secret after recovery + restart: %q %v", v, err)
	}
	if info, ok := kms.ReadRecoveryInfo(dir); ok && info.Threshold != 2 {
		t.Fatalf("recovery info: %+v", info)
	}
}

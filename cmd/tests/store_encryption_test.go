package tests

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/store"
)

func newKMS(t *testing.T, dir, name string) kms.Provider {
	t.Helper()
	p, err := kms.NewLocalKeyProvider(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("NewLocalKeyProvider: %v", err)
	}
	return p
}

func TestDBKeyCreateLoadReseal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	oldP := newKMS(t, dir, "old.key")
	newP := newKMS(t, dir, "new.key")
	keyPath := filepath.Join(dir, store.DBKeyFile)

	key, created, err := store.LoadOrCreateDBKey(ctx, oldP, keyPath)
	if err != nil || !created || len(key) != 32 {
		t.Fatalf("create: key=%d created=%v err=%v", len(key), created, err)
	}
	raw, _ := os.ReadFile(keyPath)
	if bytes.Contains(raw, key) {
		t.Fatal("key file contains the raw key")
	}
	if fi, _ := os.Stat(keyPath); fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v, want 0600", fi.Mode().Perm())
	}

	again, created, err := store.LoadOrCreateDBKey(ctx, oldP, keyPath)
	if err != nil || created || !bytes.Equal(again, key) {
		t.Fatalf("load: created=%v err=%v same=%v", created, err, bytes.Equal(again, key))
	}

	if err := store.ResealDBKey(ctx, oldP, newP, keyPath); err != nil {
		t.Fatalf("reseal: %v", err)
	}
	if _, _, err := store.LoadOrCreateDBKey(ctx, oldP, keyPath); err == nil {
		t.Error("old KMS still opens the resealed key")
	}
	resealed, _, err := store.LoadOrCreateDBKey(ctx, newP, keyPath)
	if err != nil || !bytes.Equal(resealed, key) {
		t.Fatalf("load after reseal: err=%v same=%v", err, bytes.Equal(resealed, key))
	}

	// No key file: nothing to reseal.
	if err := store.ResealDBKey(ctx, oldP, newP, filepath.Join(dir, "missing.key")); err != nil {
		t.Errorf("reseal without key file: %v", err)
	}
}

func TestEncryptedStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := newKMS(t, dir, "master.key")
	dbPath := filepath.Join(dir, "scutum.db")
	keyPath := filepath.Join(dir, store.DBKeyFile)

	setup, err := store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, true)
	if err != nil || setup.Key == nil || !setup.KeyCreated || setup.Converted {
		t.Fatalf("prepare: %+v err=%v", setup, err)
	}
	cfg := store.Config{Driver: store.DriverSQLite, DSN: dbPath, EncryptionKey: setup.Key}
	s, err := store.New(ctx, cfg, p)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.CreateUser(ctx, "u1", "alice-marker", "hash"); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	if err := s.CreateAPIKey(ctx, "k1", "u1", "ci", "keyhash", &exp); err != nil {
		t.Fatal(err)
	}
	s.Close()

	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(raw, []byte("SQLite format 3")) || bytes.Contains(raw, []byte("alice-marker")) {
		t.Fatal("database file is readable without the key")
	}
	if exists, enc, _ := store.SQLiteFileState(dbPath); !exists || !enc {
		t.Fatalf("SQLiteFileState = %v,%v, want encrypted", exists, enc)
	}

	// Encryption stays on without enable once the key file exists.
	setup, err = store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, false)
	if err != nil || setup.Key == nil || setup.KeyCreated {
		t.Fatalf("reopen prepare: %+v err=%v", setup, err)
	}
	s, err = store.New(ctx, store.Config{Driver: store.DriverSQLite, DSN: dbPath, EncryptionKey: setup.Key}, p)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	u, err := s.GetUser(ctx, "u1")
	if err != nil || u.Username != "alice-marker" || u.CreatedAt.IsZero() {
		t.Fatalf("GetUser = %+v, %v", u, err)
	}
	keys, err := s.ListAPIKeys(ctx, "u1")
	if err != nil || len(keys) != 1 || keys[0].ExpiresAt == nil || !keys[0].ExpiresAt.Equal(exp) {
		t.Fatalf("ListAPIKeys = %+v, %v (want expiry %v)", keys, err, exp)
	}

	// Wrong key: refuses to open.
	bad := bytes.Repeat([]byte{7}, 32)
	if s2, err := store.New(ctx, store.Config{Driver: store.DriverSQLite, DSN: dbPath, EncryptionKey: bad}, p); err == nil {
		s2.Close()
		t.Error("opened the encrypted database with the wrong key")
	}
}

func TestEncryptExistingPlainDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := newKMS(t, dir, "master.key")
	dbPath := filepath.Join(dir, "scutum.db")
	keyPath := filepath.Join(dir, store.DBKeyFile)

	// A database created by the plain driver, holding Go-formatted timestamps.
	plain, err := store.New(ctx, dbPath, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.CreateUser(ctx, "u1", "bob", "hash"); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(48 * time.Hour).Truncate(time.Millisecond)
	if err := plain.CreateAPIKey(ctx, "k1", "u1", "ci", "keyhash", &exp); err != nil {
		t.Fatal(err)
	}
	if err := plain.SetSecret(ctx, "probe", []byte("secret-value")); err != nil {
		t.Fatal(err)
	}
	plain.Close()

	// Without enable and without a key file, nothing changes.
	setup, err := store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, false)
	if err != nil || setup.Key != nil {
		t.Fatalf("prepare (off): %+v err=%v", setup, err)
	}

	setup, err = store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, true)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !setup.Converted || len(setup.RemovedPlaintext) == 0 {
		t.Fatalf("expected a conversion that removed the plaintext: %+v", setup)
	}
	// No unencrypted copy of the data may be left behind.
	if leftovers, _ := filepath.Glob(dbPath + ".*"); len(leftovers) > 0 {
		t.Fatalf("plaintext left behind: %v", leftovers)
	}
	if _, enc, _ := store.SQLiteFileState(dbPath); !enc {
		t.Fatal("database was not encrypted")
	}

	s, err := store.New(ctx, store.Config{Driver: store.DriverSQLite, DSN: dbPath, EncryptionKey: setup.Key}, p)
	if err != nil {
		t.Fatalf("open encrypted: %v", err)
	}
	defer s.Close()
	if u, err := s.GetUser(ctx, "u1"); err != nil || u.Username != "bob" || u.CreatedAt.IsZero() {
		t.Fatalf("GetUser = %+v, %v", u, err)
	}
	keys, err := s.ListAPIKeys(ctx, "u1")
	if err != nil || len(keys) != 1 || keys[0].ExpiresAt == nil || !keys[0].ExpiresAt.Equal(exp) {
		t.Fatalf("ListAPIKeys = %+v, %v (want expiry %v)", keys, err, exp)
	}
	if v, err := s.GetSecret(ctx, "probe"); err != nil || string(v) != "secret-value" {
		t.Fatalf("GetSecret = %q, %v", v, err)
	}
}

// Older versions kept the unencrypted original as "<db>.pre-encryption".
// Once the encrypted database checks out, the next start deletes it.
func TestLeftoverPlaintextCopyIsRemoved(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := newKMS(t, dir, "master.key")
	dbPath := filepath.Join(dir, "scutum.db")
	keyPath := filepath.Join(dir, store.DBKeyFile)

	setup, err := store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(ctx, store.Config{Driver: store.DriverSQLite, DSN: dbPath, EncryptionKey: setup.Key}, p)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	leftover := dbPath + ".pre-encryption"
	plain, err := store.New(ctx, leftover, p)
	if err != nil {
		t.Fatal(err)
	}
	plain.Close()

	setup, err = store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, true)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("leftover plaintext still there (removed %v)", setup.RemovedPlaintext)
	}
	if _, enc, _ := store.SQLiteFileState(dbPath); !enc {
		t.Fatal("encrypted database was touched")
	}
}

func TestEncryptedDatabaseWithoutKeyFileFails(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := newKMS(t, dir, "master.key")
	dbPath := filepath.Join(dir, "scutum.db")
	keyPath := filepath.Join(dir, store.DBKeyFile)

	setup, err := store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(ctx, store.Config{Driver: store.DriverSQLite, DSN: dbPath, EncryptionKey: setup.Key}, p)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	os.Remove(keyPath)

	if _, err := store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, false); err == nil {
		t.Fatal("expected an error for an encrypted database without its key file")
	}
	if _, err := store.PrepareSQLiteEncryption(ctx, p, dbPath, keyPath, true); err == nil {
		t.Fatal("expected an error instead of generating a new key for an existing encrypted database")
	}
}

func TestEncryptionKeyRejectedForNonSQLite(t *testing.T) {
	dir := t.TempDir()
	p := newKMS(t, dir, "master.key")
	cfg := store.Config{Driver: store.DriverPostgres, DSN: "postgres://x", EncryptionKey: bytes.Repeat([]byte{1}, 32)}
	if _, err := store.New(context.Background(), cfg, p); err == nil {
		t.Fatal("expected an error for encryption with postgres")
	}
}

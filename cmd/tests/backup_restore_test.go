package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
)

// openStore opens the SQLite database at path the way main does: a staged
// restore is applied before the database is opened.
func openStore(t *testing.T, path string, cfg func(string) any) *store.Store {
	t.Helper()
	if _, err := store.ApplyPendingSQLiteRestore(path); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(context.Background(), cfg(path), &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func backupRestoreRoundTrip(t *testing.T, cfg func(string) any) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "scutum.db")

	st := openStore(t, dbPath, cfg)
	h := handlers.NewBackupHandler(st, dir, "sqlite", "", dbPath)
	call := func(method, path string, fn http.HandlerFunc, id string) map[string]any {
		req := httptest.NewRequest(method, path, nil)
		if id != "" {
			req.SetPathValue("id", id)
		}
		rec := httptest.NewRecorder()
		fn(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	if err := st.CreateUser(ctx, "u1", "before-backup", "x"); err != nil {
		t.Fatal(err)
	}
	backup := call(http.MethodPost, "/admin/backups", h.HandleCreate, "")
	if err := st.CreateUser(ctx, "u2", "after-backup", "x"); err != nil {
		t.Fatal(err)
	}

	res := call(http.MethodPost, "/admin/backups/x/restore", h.HandleRestore, backup["id"].(string))
	if res["requires_restart"] != true {
		t.Fatalf("restore response: %v", res)
	}
	// Until the restart, the running store is untouched.
	if _, _, err := st.UserByUsername(ctx, "after-backup"); err != nil {
		t.Fatalf("live database changed before restart: %v", err)
	}
	// Writes after the restore must not leak into the restored database
	// through the old WAL.
	if err := st.CreateUser(ctx, "u3", "after-restore", "x"); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st = openStore(t, dbPath, cfg)
	defer st.Close()
	if _, _, err := st.UserByUsername(ctx, "before-backup"); err != nil {
		t.Fatalf("before-backup missing after restore: %v", err)
	}
	for _, name := range []string{"after-backup", "after-restore"} {
		if _, _, err := st.UserByUsername(ctx, name); err == nil {
			t.Fatalf("%s survived the restore", name)
		}
	}
	if _, err := os.Stat(dbPath + ".before-restore"); err != nil {
		t.Fatalf("the replaced database wasn't kept: %v", err)
	}
	if _, err := os.Stat(dbPath + store.PendingRestoreSuffix); !os.IsNotExist(err) {
		t.Fatalf("staged file left behind: %v", err)
	}
}

func TestBackupRestoreSQLite(t *testing.T) {
	backupRestoreRoundTrip(t, func(p string) any { return p })
}

func TestBackupRestoreEncryptedSQLite(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	backupRestoreRoundTrip(t, func(p string) any {
		return store.Config{Driver: store.DriverSQLite, DSN: p, EncryptionKey: key}
	})
}

func TestBackupRestoreRejectsCorruptBackup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "scutum.db")
	st := openStore(t, dbPath, func(p string) any { return p })
	defer st.Close()
	h := handlers.NewBackupHandler(st, dir, "sqlite", "", dbPath)

	os.MkdirAll(filepath.Join(dir, "backups"), 0o750)
	// A gzip header with nothing valid after it: a truncated download.
	os.WriteFile(filepath.Join(dir, "backups", "scutum-20260101_000000.db.gz"), []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 255, 1, 2, 3}, 0o640)

	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.SetPathValue("id", "scutum-20260101_000000.db.gz")
	rec := httptest.NewRecorder()
	h.HandleRestore(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("a corrupt backup was accepted")
	}
	if _, err := os.Stat(dbPath + store.PendingRestoreSuffix); !os.IsNotExist(err) {
		t.Fatal("a corrupt backup was staged")
	}
}

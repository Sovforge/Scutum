package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"scutum/cmd/internal/store"
)

// BackupStore is the subset of the store needed by BackupHandler.
type BackupStore interface {
	// SQLiteSnapshot runs fn while the SQLite file is complete and
	// unchanging on disk.
	SQLiteSnapshot(ctx context.Context, fn func() error) error
}

// BackupHandler manages on-demand database backups.
// Backups are written to <dataDir>/backups/ as gzipped files.
type BackupHandler struct {
	store      BackupStore
	dataDir    string
	driver     string // "sqlite" | "postgres" | "mysql"
	dbURL      string // postgres/mysql DSN; empty for sqlite
	sqlitePath string // full path to the sqlite file
}

func NewBackupHandler(store BackupStore, dataDir, driver, dbURL, sqlitePath string) *BackupHandler {
	return &BackupHandler{
		store:      store,
		dataDir:    dataDir,
		driver:     driver,
		dbURL:      dbURL,
		sqlitePath: sqlitePath,
	}
}

// BackupRecord describes a single backup file.
type BackupRecord struct {
	ID        string `json:"id"` // filename (url-safe)
	Filename  string `json:"filename"`
	Driver    string `json:"driver"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt string `json:"created_at"`
}

func (h *BackupHandler) backupDir() string {
	return filepath.Join(h.dataDir, "backups")
}

// HandleList returns all backup files sorted newest-first.
func (h *BackupHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	dir := h.backupDir()
	if err := os.MkdirAll(dir, 0750); err != nil {
		http.Error(w, `{"error":"cannot access backup directory"}`, http.StatusInternalServerError)
		return
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		http.Error(w, `{"error":"cannot read backup directory"}`, http.StatusInternalServerError)
		return
	}

	var records []BackupRecord
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "scutum-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		records = append(records, BackupRecord{
			ID:        e.Name(),
			Filename:  e.Name(),
			Driver:    driverFromFilename(e.Name()),
			SizeBytes: info.Size(),
			CreatedAt: info.ModTime().UTC().Format(time.RFC3339),
		})
	}

	// newest first
	sort.Slice(records, func(i, j int) bool {
		return records[i].CreatedAt > records[j].CreatedAt
	})
	if records == nil {
		records = []BackupRecord{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(records)
}

// HandleCreate triggers an on-demand backup and returns the new BackupRecord.
func (h *BackupHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	dir := h.backupDir()
	if err := os.MkdirAll(dir, 0750); err != nil {
		http.Error(w, `{"error":"cannot create backup directory"}`, http.StatusInternalServerError)
		return
	}

	ts := time.Now().UTC().Format("20060102_150405")
	var filename string
	var runErr error

	switch h.driver {
	case "postgres":
		filename = fmt.Sprintf("scutum-%s.pgdump.gz", ts)
		runErr = h.backupPostgres(filepath.Join(dir, filename))
	case "mysql":
		filename = fmt.Sprintf("scutum-%s.sql.gz", ts)
		runErr = h.backupMySQL(filepath.Join(dir, filename))
	default:
		filename = fmt.Sprintf("scutum-%s.db.gz", ts)
		runErr = h.backupSQLite(r.Context(), filepath.Join(dir, filename))
	}

	if runErr != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, runErr.Error()), http.StatusInternalServerError)
		return
	}

	info, _ := os.Stat(filepath.Join(dir, filename))
	record := BackupRecord{
		ID:        filename,
		Filename:  filename,
		Driver:    h.driver,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if info != nil {
		record.SizeBytes = info.Size()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(record)
}

// HandleDownload streams the gzipped backup file to the client.
func (h *BackupHandler) HandleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	if !isValidBackupName(name) {
		http.Error(w, `{"error":"invalid backup id"}`, http.StatusBadRequest)
		return
	}
	path := filepath.Join(h.backupDir(), name)
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, `{"error":"backup not found"}`, http.StatusNotFound)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Type", "application/gzip")
	io.Copy(w, f) //nolint:errcheck
}

// HandleDelete removes a backup file.
func (h *BackupHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	if !isValidBackupName(name) {
		http.Error(w, `{"error":"invalid backup id"}`, http.StatusBadRequest)
		return
	}
	path := filepath.Join(h.backupDir(), name)
	if err := os.Remove(path); err != nil {
		http.Error(w, `{"error":"backup not found or already deleted"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "deleted"})
}

// HandleRestore restores a backup in-place.
// For SQLite this replaces the live database file — a restart is required.
// For PostgreSQL/MySQL external tooling (psql/mysql) must be available.
func (h *BackupHandler) HandleRestore(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	if !isValidBackupName(name) {
		http.Error(w, `{"error":"invalid backup id"}`, http.StatusBadRequest)
		return
	}
	path := filepath.Join(h.backupDir(), name)
	if _, err := os.Stat(path); err != nil {
		http.Error(w, `{"error":"backup not found"}`, http.StatusNotFound)
		return
	}

	var restoreErr error
	switch h.driver {
	case "postgres":
		restoreErr = h.restorePostgres(path)
	case "mysql":
		restoreErr = h.restoreMySQL(path)
	default:
		restoreErr = h.restoreSQLite(path)
	}

	if restoreErr != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, restoreErr.Error()), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":           "restored",
		"requires_restart": h.driver == "sqlite",
		"message":          restoreMessage(h.driver),
	})
}

// ── Backup implementations ────────────────────────────────────────────────────

func (h *BackupHandler) backupSQLite(ctx context.Context, dest string) error {
	if h.sqlitePath == "" {
		return fmt.Errorf("backups need the SQLite database to be a plain file path (DATA_DIR or a DATABASE_URL path)")
	}
	copyDB := func() error { return gzipFile(h.sqlitePath, dest) }
	if h.store == nil {
		return copyDB()
	}
	// Copied while the store holds the file still: a plain copy of a live
	// WAL database can catch a half-finished checkpoint.
	return h.store.SQLiteSnapshot(ctx, copyDB)
}

// gzipFile writes a gzip of src to dest, removing dest if anything fails so
// a broken backup is never listed.
func gzipFile(src, dest string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer in.Close()

	out, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create backup file: %w", err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("write backup file: %w", cerr)
		}
		if err != nil {
			os.Remove(dest)
		}
	}()

	gz := gzip.NewWriter(out)
	if _, err = io.Copy(gz, in); err != nil {
		return fmt.Errorf("compress: %w", err)
	}
	// Close writes the gzip trailer; without it the backup is truncated.
	if err = gz.Close(); err != nil {
		return fmt.Errorf("compress: %w", err)
	}
	return nil
}

// ── Restore implementations ───────────────────────────────────────────────────

// restoreSQLite stages the backup next to the database. It can't replace
// the file in place: the running process keeps using the old one, and the
// old WAL would be replayed onto the restored file. The staged file is
// swapped in on the next start, before the database is opened (see
// store.ApplyPendingSQLiteRestore).
func (h *BackupHandler) restoreSQLite(src string) error {
	if h.sqlitePath == "" {
		return fmt.Errorf("restores need the SQLite database to be a plain file path (DATA_DIR or a DATABASE_URL path)")
	}
	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open backup: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("decompress: %w", err)
	}
	defer gz.Close()

	staged := h.sqlitePath + store.PendingRestoreSuffix
	tmp := staged + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create staging file: %w", err)
	}
	// io.Copy reads to the end, so a truncated or corrupt backup fails here
	// (gzip checks its trailer) instead of being staged.
	_, err = io.Copy(out, gz)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("decompress backup: %w", err)
	}
	return os.Rename(tmp, staged)
}

func isValidBackupName(name string) bool {
	return strings.HasPrefix(name, "scutum-") &&
		!strings.Contains(name, "/") &&
		!strings.Contains(name, "..") &&
		(strings.HasSuffix(name, ".gz"))
}

func driverFromFilename(name string) string {
	switch {
	case strings.Contains(name, ".pgdump"):
		return "postgres"
	case strings.Contains(name, ".sql"):
		return "mysql"
	default:
		return "sqlite"
	}
}

func restoreMessage(driver string) string {
	if driver == "sqlite" {
		return "Backup staged. Restart Scutum to complete the restore; changes made until then are discarded."
	}
	return "Database restored successfully."
}

// parseMySQLURL extracts user/pass/host/dbname from mysql://user:pass@host/db

// ── PostgreSQL / MySQL ────────────────────────────────────────────────────────
//
// These shell out to the official clients, which the image ships:
// pg_dump/pg_restore and mariadb-dump/mariadb.

// PostgreSQL backups use pg_dump's custom format so pg_restore can drop and
// recreate every object (--clean --if-exists) in one transaction. A plain
// SQL dump fed to psql would hit "already exists" on every table, and psql
// carries on and exits 0, so nothing would be restored.
func (h *BackupHandler) backupPostgres(dest string) error {
	return dumpTo(dest, exec.Command("pg_dump", "--format=custom", "--no-owner", "--no-acl", "--dbname="+h.dbURL))
}

func (h *BackupHandler) restorePostgres(src string) error {
	return restoreFrom(src, exec.Command("pg_restore", "--clean", "--if-exists", "--no-owner", "--no-acl",
		"--single-transaction", "--exit-on-error", "--dbname="+h.dbURL))
}

func (h *BackupHandler) backupMySQL(dest string) error {
	cmd, err := mysqlCommand("mariadb-dump", h.dbURL, "--single-transaction", "--routines", "--triggers", "--no-tablespaces")
	if err != nil {
		return err
	}
	return dumpTo(dest, cmd)
}

func (h *BackupHandler) restoreMySQL(src string) error {
	cmd, err := mysqlCommand("mariadb", h.dbURL)
	if err != nil {
		return err
	}
	return restoreFrom(src, cmd)
}

// mysqlCommand builds a mariadb client command from DATABASE_URL, which is
// "mysql://" plus a Go MySQL driver DSN (user:pass@tcp(host:3306)/db?tls=…).
// The password goes in MYSQL_PWD rather than on the command line, where
// any process could read it.
func mysqlCommand(name, dbURL string, extra ...string) (*exec.Cmd, error) {
	cfg, err := mysql.ParseDSN(strings.TrimPrefix(dbURL, "mysql://"))
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	args := []string{"--user=" + cfg.User}
	switch cfg.Net {
	case "unix":
		args = append(args, "--socket="+cfg.Addr)
	default:
		host, port, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			host, port = cfg.Addr, "3306"
		}
		args = append(args, "--host="+host, "--port="+port, "--protocol=TCP")
	}
	// Mirror the driver's tls= setting; the MariaDB client otherwise
	// insists on TLS with a verified certificate.
	switch cfg.TLSConfig {
	case "", "false":
		args = append(args, "--skip-ssl")
	case "skip-verify", "preferred":
		args = append(args, "--ssl", "--disable-ssl-verify-server-cert")
	default:
		args = append(args, "--ssl", "--ssl-verify-server-cert")
	}
	args = append(args, extra...)
	args = append(args, cfg.DBName)
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+cfg.Passwd)
	return cmd, nil
}

// dumpTo runs cmd and writes its gzipped stdout to dest. On failure dest is
// removed and the error includes what the tool printed.
func dumpTo(dest string, cmd *exec.Cmd) (err error) {
	out, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create backup file: %w", err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("write backup file: %w", cerr)
		}
		if err != nil {
			os.Remove(dest)
		}
	}()
	gz := gzip.NewWriter(out)
	cmd.Stdout = gz
	if err = runTool(cmd); err != nil {
		return err
	}
	return gz.Close()
}

// restoreFrom decompresses the whole backup to a temporary file first, so a
// truncated or corrupt backup is rejected before anything touches the
// database, then feeds it to cmd.
func restoreFrom(src string, cmd *exec.Cmd) error {
	tmp, err := os.CreateTemp(filepath.Dir(src), ".restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open backup: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("decompress backup: %w", err)
	}
	if _, err := io.Copy(tmp, gz); err != nil {
		return fmt.Errorf("decompress backup: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	cmd.Stdin = tmp
	return runTool(cmd)
}

// runTool runs an external database tool, turning a missing binary or a
// failure into an error that says why.
func runTool(cmd *exec.Cmd) error {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("%s is not installed", filepath.Base(cmd.Path))
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 2000 {
			msg = msg[:2000] + "…"
		}
		if msg == "" {
			return fmt.Errorf("%s: %w", filepath.Base(cmd.Path), err)
		}
		return fmt.Errorf("%s: %w: %s", filepath.Base(cmd.Path), err, msg)
	}
	return nil
}

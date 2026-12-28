package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"scutum/cmd/internal/kms"

	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/vfs/adiantum"
)

// Encrypted SQLite
//
// With an EncryptionKey, SQLite databases are opened through the CGO-free
// ncruces/go-sqlite3 driver and its "adiantum" VFS, which encrypts every page
// of the database file (and its journal) at rest. The 256-bit database key is
// random and stored only sealed by the KMS, in DBKeyFile under SECRETS_DIR.

// DBKeyFile is the file name of the sealed database key.
const DBKeyFile = "db.key"

// encryptedTimeFormat is how the encrypted driver stores time.Time values: a
// format SQLite's date functions understand, in UTC, with milliseconds. It
// sorts and compares like CURRENT_TIMESTAMP values.
const encryptedTimeFormat = "2006-01-02 15:04:05.000"

// goTimeStringLayout is how the plain SQLite driver (modernc) stores time.Time
// values: time.Time.String(). Rewritten when a database is encrypted.
const goTimeStringLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

var sqliteHeader = []byte("SQLite format 3\x00")

type sealedDBKey struct {
	Provider     string `json:"provider"`
	EncryptedKey []byte `json:"encrypted_key"`
	Ciphertext   []byte `json:"ciphertext"`
}

// EncryptionSetup is the outcome of PrepareSQLiteEncryption.
type EncryptionSetup struct {
	// Key is the database key, or nil when the database stays unencrypted.
	Key []byte
	// KeyCreated is true when a new key was generated this run.
	KeyCreated bool
	// BackupPath is set when an existing plain database was encrypted; the
	// original is kept there.
	BackupPath string
}

// PrepareSQLiteEncryption decides whether the SQLite database at dbPath is
// opened encrypted, and gets it ready:
//
//   - Encryption is on when enable is set or a key file already exists (so
//     unsetting DB_ENCRYPTION never makes an encrypted database unreadable).
//   - An encrypted database without its key file is an error.
//   - A plain database is encrypted in place, keeping the original as backup.
func PrepareSQLiteEncryption(ctx context.Context, provider kms.Provider, dbPath, keyPath string, enable bool) (EncryptionSetup, error) {
	_, statErr := os.Stat(keyPath)
	keyExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return EncryptionSetup{}, fmt.Errorf("check database key: %w", statErr)
	}
	exists, encrypted, err := SQLiteFileState(dbPath)
	if err != nil {
		return EncryptionSetup{}, fmt.Errorf("inspect database file: %w", err)
	}
	if encrypted && !keyExists {
		return EncryptionSetup{}, fmt.Errorf("%s is not a plain SQLite database and the key file %s is missing; restore the key file (and the KMS it was sealed with)", dbPath, keyPath)
	}
	if !enable && !keyExists {
		return EncryptionSetup{}, nil
	}

	key, created, err := LoadOrCreateDBKey(ctx, provider, keyPath)
	if err != nil {
		return EncryptionSetup{}, err
	}
	setup := EncryptionSetup{Key: key, KeyCreated: created}
	if exists && !encrypted {
		backup, err := EncryptSQLiteFile(ctx, dbPath, key)
		if err != nil {
			return EncryptionSetup{}, fmt.Errorf("encrypt existing database: %w", err)
		}
		setup.BackupPath = backup
	}
	return setup, nil
}

// LoadOrCreateDBKey unseals the database key at path, creating and sealing a
// new random key if the file doesn't exist.
func LoadOrCreateDBKey(ctx context.Context, provider kms.Provider, path string) (key []byte, created bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			return nil, false, fmt.Errorf("generate database key: %w", err)
		}
		if err := writeDBKey(ctx, provider, path, key); err != nil {
			return nil, false, err
		}
		return key, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read database key: %w", err)
	}
	key, err = openDBKey(ctx, provider, raw)
	return key, false, err
}

// ResealDBKey re-wraps the database key at path from oldProvider to
// newProvider. It does nothing when there is no key file.
func ResealDBKey(ctx context.Context, oldProvider, newProvider kms.Provider, path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read database key: %w", err)
	}
	key, err := openDBKey(ctx, oldProvider, raw)
	if err != nil {
		return err
	}
	return writeDBKey(ctx, newProvider, path, key)
}

func openDBKey(ctx context.Context, provider kms.Provider, raw []byte) ([]byte, error) {
	var s sealedDBKey
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("database key file is damaged: %w", err)
	}
	key, err := kms.Open(ctx, provider, kms.DEK{EncryptedKey: s.EncryptedKey, Ciphertext: s.Ciphertext})
	if err != nil {
		return nil, fmt.Errorf("unseal database key (sealed with %q, current KMS is %q): %w", s.Provider, provider.Name(), err)
	}
	if len(key) != 32 {
		return nil, errors.New("database key has the wrong length")
	}
	return key, nil
}

func writeDBKey(ctx context.Context, provider kms.Provider, path string, key []byte) error {
	d, err := kms.Seal(ctx, provider, key)
	if err != nil {
		return fmt.Errorf("seal database key: %w", err)
	}
	raw, err := json.Marshal(sealedDBKey{Provider: provider.Name(), EncryptedKey: d.EncryptedKey, Ciphertext: d.Ciphertext})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write database key: %w", err)
	}
	return os.Rename(tmp, path)
}

// SQLiteFileState reports whether a SQLite database file exists and, if so,
// whether it is encrypted (has no plain SQLite header).
func SQLiteFileState(path string) (exists, encrypted bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	defer f.Close()
	header := make([]byte, len(sqliteHeader))
	n, err := io.ReadFull(f, header)
	if n == 0 && (err == io.EOF || err == io.ErrUnexpectedEOF) {
		return false, false, nil // empty file: SQLite treats it as a new database
	}
	if err != nil && err != io.ErrUnexpectedEOF {
		return false, false, err
	}
	return true, !bytes.Equal(header[:n], sqliteHeader), nil
}

// EncryptSQLiteFile converts the plain database at path into an encrypted one
// in place. The original is kept as backupPath for the operator to delete once
// they've confirmed the encrypted database works.
func EncryptSQLiteFile(ctx context.Context, path string, key []byte) (backupPath string, err error) {
	tmp := path + ".encrypting"
	for _, f := range []string{tmp, tmp + "-journal", tmp + "-wal", tmp + "-shm"} {
		_ = os.Remove(f)
	}

	src, err := sql.Open("sqlite3", sqliteURI(path, nil))
	if err != nil {
		return "", err
	}
	_, err = src.ExecContext(ctx, `VACUUM INTO ?`, sqliteURI(tmp, key))
	src.Close()
	if err != nil {
		return "", fmt.Errorf("copy into encrypted database: %w", err)
	}

	dst, err := (&SQLiteDriver{Key: key}).Open(tmp)
	if err != nil {
		return "", err
	}
	err = normalizeGoTimestamps(ctx, dst)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("convert timestamps: %w", err)
	}

	backupPath = path + ".pre-encryption"
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if _, statErr := os.Stat(path + suffix); statErr == nil {
			if err := os.Rename(path+suffix, backupPath+suffix); err != nil {
				return "", fmt.Errorf("keep plain database as backup: %w", err)
			}
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("move encrypted database into place: %w", err)
	}
	return backupPath, nil
}

// normalizeGoTimestamps rewrites values the plain driver stored in
// time.Time.String() form into encryptedTimeFormat, which the encrypted
// driver can read back as time.Time and which compares correctly with
// values it writes.
func normalizeGoTimestamps(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, t)
	}
	rows.Close()

	for _, table := range tables {
		cols, err := tableColumns(ctx, db, table)
		if err != nil {
			return err
		}
		for _, col := range cols {
			if err := normalizeColumn(ctx, db, table, col); err != nil {
				return fmt.Errorf("%s.%s: %w", table, col, err)
			}
		}
	}
	return nil
}

func tableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

func normalizeColumn(ctx context.Context, db *sql.DB, table, col string) error {
	t, c := quoteIdent(table), quoteIdent(col)
	// Cheap pre-filter: "YYYY-MM-DD HH:MM:SS... +ZZZZ ...".
	q := fmt.Sprintf(`SELECT rowid, %s FROM %s WHERE typeof(%s) = 'text'
		AND %s GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]* [+-][0-9][0-9][0-9][0-9] *'`, c, t, c, c)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		if strings.Contains(err.Error(), "no such column: rowid") {
			return nil // WITHOUT ROWID table; Scutum has none
		}
		return err
	}
	type update struct {
		rowid int64
		value string
	}
	var updates []update
	for rows.Next() {
		var id int64
		var v string
		if err := rows.Scan(&id, &v); err != nil {
			rows.Close()
			return err
		}
		// time.Now().String() may carry a monotonic clock suffix.
		if i := strings.Index(v, " m="); i != -1 {
			v = v[:i]
		}
		parsed, err := time.Parse(goTimeStringLayout, v)
		if err != nil {
			continue
		}
		updates = append(updates, update{id, parsed.UTC().Format(encryptedTimeFormat)})
	}
	rows.Close()
	for _, u := range updates {
		if _, err := db.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET %s = ? WHERE rowid = ?`, t, c), u.value, u.rowid); err != nil {
			return err
		}
	}
	return nil
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// sqliteURI builds a "file:" URI for the ncruces driver. With a key, the file
// is opened through the encrypting VFS.
func sqliteURI(path string, key []byte) string {
	u := url.URL{Scheme: "file", OmitHost: true, Path: path}
	params := url.Values{}
	params.Set("_timefmt", encryptedTimeFormat)
	if key != nil {
		params.Set("vfs", "adiantum")
		params.Set("hexkey", hex.EncodeToString(key))
	}
	u.RawQuery = params.Encode()
	return u.String()
}

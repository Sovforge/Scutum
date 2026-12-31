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
	// Converted is true when an existing plain database was encrypted this
	// run (and its plaintext removed).
	Converted bool
	// RemovedPlaintext lists unencrypted copies that were deleted: the
	// original of a conversion, or a leftover "<db>.pre-encryption" from
	// an older version.
	RemovedPlaintext []string
}

// PrepareSQLiteEncryption decides whether the SQLite database at dbPath is
// opened encrypted, and gets it ready:
//
//   - Encryption is on when enable is set or a key file already exists (so
//     unsetting DB_ENCRYPTION never makes an encrypted database unreadable).
//   - An encrypted database without its key file is an error.
//   - A plain database is encrypted in place. The plaintext is deleted once
//     the encrypted copy is verified to hold every row of it.
//   - A leftover plaintext copy next to an encrypted database (kept by older
//     versions as "<db>.pre-encryption") is deleted once the encrypted
//     database passes an integrity check.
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
		removed, err := EncryptSQLiteFile(ctx, dbPath, key)
		if err != nil {
			return EncryptionSetup{}, fmt.Errorf("encrypt existing database: %w", err)
		}
		setup.Converted = true
		setup.RemovedPlaintext = removed
	}
	if exists {
		removed, err := removeLeftoverPlaintext(ctx, dbPath, key)
		if err != nil {
			return EncryptionSetup{}, err
		}
		setup.RemovedPlaintext = append(setup.RemovedPlaintext, removed...)
	}
	return setup, nil
}

// sqliteSidecars are the suffixes of a SQLite database's companion files.
var sqliteSidecars = []string{"", "-wal", "-shm", "-journal"}

// removeLeftoverPlaintext deletes "<dbPath>.pre-encryption" (and its
// companion files), the unencrypted original older versions kept after a
// conversion, once the encrypted database at dbPath passes an integrity
// check with key.
func removeLeftoverPlaintext(ctx context.Context, dbPath string, key []byte) ([]string, error) {
	leftover := dbPath + ".pre-encryption"
	if _, err := os.Stat(leftover); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := (&SQLiteDriver{Key: key}).Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open encrypted database: %w", err)
	}
	err = checkIntegrity(ctx, db)
	db.Close()
	if err != nil {
		return nil, fmt.Errorf("encrypted database failed its integrity check, keeping %s: %w", leftover, err)
	}
	return removeSQLiteFiles(leftover)
}

// removeSQLiteFiles deletes a database file and its companion files and
// returns the ones that existed.
func removeSQLiteFiles(path string) ([]string, error) {
	var removed []string
	for _, suffix := range sqliteSidecars {
		f := path + suffix
		if err := os.Remove(f); err == nil {
			removed = append(removed, f)
		} else if !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove plaintext %s: %w", f, err)
		}
	}
	return removed, nil
}

// checkIntegrity runs SQLite's full integrity check.
func checkIntegrity(ctx context.Context, db *sql.DB) error {
	var res string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return err
	}
	if res != "ok" {
		return fmt.Errorf("integrity check: %s", res)
	}
	return nil
}

// tableRowCounts returns the number of rows in every user table.
func tableRowCounts(ctx context.Context, db *sql.DB) (map[string]int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, t)
	}
	rows.Close()
	counts := make(map[string]int64, len(tables))
	for _, t := range tables {
		var n int64
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM `+quoteIdent(t)).Scan(&n); err != nil {
			return nil, fmt.Errorf("count %s: %w", t, err)
		}
		counts[t] = n
	}
	return counts, nil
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
// in place. The encrypted copy must pass an integrity check and hold exactly
// as many rows in every table as the original before anything is replaced;
// then the plaintext original is deleted. It returns the deleted files.
func EncryptSQLiteFile(ctx context.Context, path string, key []byte) (removed []string, err error) {
	tmp := path + ".encrypting"
	for _, suffix := range sqliteSidecars {
		_ = os.Remove(tmp + suffix)
	}
	defer func() {
		if err != nil {
			for _, suffix := range sqliteSidecars {
				_ = os.Remove(tmp + suffix)
			}
		}
	}()

	src, err := sql.Open("sqlite3", sqliteURI(path, nil))
	if err != nil {
		return nil, err
	}
	want, err := tableRowCounts(ctx, src)
	if err == nil {
		_, err = src.ExecContext(ctx, `VACUUM INTO ?`, sqliteURI(tmp, key))
	}
	src.Close()
	if err != nil {
		return nil, fmt.Errorf("copy into encrypted database: %w", err)
	}

	dst, err := (&SQLiteDriver{Key: key}).Open(tmp)
	if err != nil {
		return nil, err
	}
	err = normalizeGoTimestamps(ctx, dst)
	if err == nil {
		err = verifyCopy(ctx, dst, want)
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("encrypted copy not usable, plain database left as it was: %w", err)
	}

	// Swap: the plain files move aside, the encrypted copy takes their place,
	// then the plaintext is deleted. A crash in between leaves at most a
	// "<db>.pre-encryption" copy, which the next start removes once the
	// encrypted database checks out (see removeLeftoverPlaintext).
	aside := path + ".pre-encryption"
	for _, suffix := range sqliteSidecars {
		if _, statErr := os.Stat(path + suffix); statErr == nil {
			if err := os.Rename(path+suffix, aside+suffix); err != nil {
				return nil, fmt.Errorf("move plain database aside: %w", err)
			}
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, fmt.Errorf("move encrypted database into place: %w", err)
	}
	return removeSQLiteFiles(aside)
}

// verifyCopy checks that db passes an integrity check and has the same row
// count as want in every table.
func verifyCopy(ctx context.Context, db *sql.DB, want map[string]int64) error {
	if err := checkIntegrity(ctx, db); err != nil {
		return err
	}
	got, err := tableRowCounts(ctx, db)
	if err != nil {
		return err
	}
	for t, n := range want {
		if got[t] != n {
			return fmt.Errorf("table %s has %d rows, the original %d", t, got[t], n)
		}
	}
	return nil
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

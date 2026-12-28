package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"strings"
	"time"

	"github.com/google/uuid"

	"scutum/cmd/internal/kms"
)

// DriverType identifies the database backend to use.
type DriverType string

const (
	DriverSQLite   DriverType = "sqlite"
	DriverPostgres DriverType = "postgres"
	DriverMySQL    DriverType = "mysql"
)

// Config holds all information needed to open and configure the database.
// No environment variables are read; the caller populates this struct directly.
type Config struct {
	// Driver selects the database backend.
	Driver DriverType

	// DSN is the data source name / connection string for the chosen driver.
	//   SQLite:   "/var/lib/scutum/data.db"  or  "file::memory:?cache=shared"
	//   Postgres: "host=localhost port=5432 user=orc password=secret dbname=orc sslmode=disable"
	//   MySQL:    "orc:secret@tcp(localhost:3306)/orc?parseTime=true"
	DSN string

	// EncryptionKey, SQLite only, opens the database file encrypted at rest.
	// DSN must then be a plain file path. See LoadOrCreateDBKey.
	EncryptionKey []byte
}

// newDriver returns the Driver implementation for the given DriverType.
func newDriver(dt DriverType) (Driver, error) {
	switch dt {
	case DriverSQLite:
		return &SQLiteDriver{}, nil
	case DriverPostgres:
		return &PostgresDriver{}, nil
	case DriverMySQL:
		return &MySQLDriver{}, nil
	default:
		return nil, fmt.Errorf("unknown driver %q: choose sqlite, postgres, or mysql", dt)
	}
}

// Store is the single access point for all persistent data.
// It is safe for concurrent use.
type Store struct {
	db     *sql.DB
	kms    kms.Provider
	driver Driver
	mu     sync.RWMutex
}

// New opens the database described by cfg, runs migrations, and returns a
// ready-to-use Store. kmsProvider may be nil if secrets are not needed.
// The dsnOrConfig parameter can be either a string (interpreted as SQLite DSN)
// or a Config struct for full control.
func New(ctx context.Context, dsnOrConfig interface{}, kmsProvider kms.Provider) (*Store, error) {
	var cfg Config
	switch v := dsnOrConfig.(type) {
	case string:
		cfg = Config{Driver: DriverSQLite, DSN: v}
	case Config:
		cfg = v
	default:
		return nil, fmt.Errorf("invalid store config type: %T", dsnOrConfig)
	}
	drv, err := newDriver(cfg.Driver)
	if err != nil {
		return nil, err
	}
	if len(cfg.EncryptionKey) > 0 {
		sd, ok := drv.(*SQLiteDriver)
		if !ok {
			return nil, fmt.Errorf("database encryption is only supported for SQLite")
		}
		sd.Key = cfg.EncryptionKey
	}

	db, err := drv.Open(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	s := &Store{db: db, kms: kmsProvider, driver: drv}

	if err := drv.Migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return s, nil
}

// NewWithDB creates a Store with an existing database connection.
// This is useful for testing with mock databases (e.g., sqlmock).
func NewWithDB(ctx context.Context, db *sql.DB, kmsProvider kms.Provider, driver Driver) (*Store, error) {
	s := &Store{db: db, kms: kmsProvider, driver: driver}
	if err := driver.Migrate(ctx, db); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close releases the underlying database connection pool.
func (s *Store) Close() error { return s.db.Close() }

// SwapKMS atomically replaces the KMS provider (e.g. after a key rotation).
func (s *Store) SwapKMS(provider kms.Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kms = provider
}

// CurrentKMS returns the active KMS provider.
func (s *Store) CurrentKMS() kms.Provider {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.kms
}

// ph is a convenience shorthand for s.driver.Placeholder(n).
func (s *Store) ph(n int) string { return s.driver.Placeholder(n) }

// rebind rewrites a query written with ? placeholders for the store's
// driver: $1, $2, … on PostgreSQL. The query must not contain a literal ?.
func (s *Store) rebind(q string) string {
	if _, ok := s.driver.(*PostgresDriver); !ok {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// dbTime prepares an RFC 3339 timestamp string for a TIMESTAMP column.
// SQLite keeps the string as is (the stored format and the API output stay
// unchanged); MySQL and PostgreSQL get a time.Time, because MySQL rejects
// "2006-01-02T15:04:05Z" strings. Empty means NULL.
func (s *Store) dbTime(v string) any {
	if v == "" {
		return nil
	}
	if _, ok := s.driver.(*SQLiteDriver); ok {
		return v
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.UTC()
	}
	return v
}

// insertIgnore turns "INSERT INTO t (...) VALUES (...)" into an insert that
// silently skips rows that would violate a unique key, on every driver.
func (s *Store) insertIgnore(q string) string {
	switch s.driver.(type) {
	case *MySQLDriver:
		return strings.Replace(q, "INSERT INTO", "INSERT IGNORE INTO", 1)
	case *PostgresDriver:
		return s.rebind(q) + " ON CONFLICT DO NOTHING"
	default:
		return strings.Replace(q, "INSERT INTO", "INSERT OR IGNORE INTO", 1)
	}
}

// ident quotes a column name that is a reserved word in MySQL ("key",
// "condition"): backticks there, standard double quotes elsewhere.
func (s *Store) ident(name string) string {
	if _, ok := s.driver.(*MySQLDriver); ok {
		return "`" + name + "`"
	}
	return `"` + name + `"`
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

func (s *Store) CreateUser(ctx context.Context, id, username, passwordHash string) error {
	q := fmt.Sprintf(
		`INSERT INTO users (id, username, password_hash) VALUES (%s, %s, %s)`,
		s.ph(1), s.ph(2), s.ph(3),
	)
	_, err := s.db.ExecContext(ctx, q, id, username, passwordHash)
	return err
}

func (s *Store) UserByUsername(ctx context.Context, username string) (id, passwordHash string, err error) {
	q := fmt.Sprintf(`SELECT id, password_hash FROM users WHERE username = %s`, s.ph(1))
	err = s.db.QueryRowContext(ctx, q, username).Scan(&id, &passwordHash)
	return
}

func (s *Store) UserByAPIKey(keyHash string) (userID, username string, err error) {
	q := fmt.Sprintf(`
		SELECT u.id, u.username FROM api_keys k
		JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = %s
		AND (k.expires_at IS NULL OR k.expires_at > CURRENT_TIMESTAMP)
	`, s.ph(1))
	err = s.db.QueryRowContext(context.Background(), q, keyHash).Scan(&userID, &username)
	return
}

func (s *Store) UserHasPermission(userID, resource, action string) (bool, error) {
	q := fmt.Sprintf(`
		SELECT COUNT(*) FROM user_roles ur
		JOIN role_permissions rp ON rp.role_id = ur.role_id
		JOIN permissions p ON p.id = rp.permission_id
		WHERE ur.user_id = %s
		AND p.resource = %s
		AND p.action = %s
	`, s.ph(1), s.ph(2), s.ph(3))
	var count int
	err := s.db.QueryRowContext(context.Background(), q, userID, resource, action).Scan(&count)
	return count > 0, err
}

// ---------------------------------------------------------------------------
// API keys
// ---------------------------------------------------------------------------

func (s *Store) CreateAPIKey(ctx context.Context, id, userID, name, keyHash string, expiresAt *time.Time) error {
	q := fmt.Sprintf(
		`INSERT INTO api_keys (id, user_id, name, key_hash, expires_at) VALUES (%s, %s, %s, %s, %s)`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5),
	)
	_, err := s.db.ExecContext(ctx, q, id, userID, name, keyHash, expiresAt)
	return err
}

// ---------------------------------------------------------------------------
// Roles
// ---------------------------------------------------------------------------

func (s *Store) AssignRole(ctx context.Context, userID, roleID string) error {
	// ON CONFLICT / INSERT IGNORE syntax differs by backend.
	var q string
	switch s.driver.(type) {
	case *MySQLDriver:
		q = fmt.Sprintf(
			`INSERT IGNORE INTO user_roles (user_id, role_id) VALUES (%s, %s)`,
			s.ph(1), s.ph(2),
		)
	default: // SQLite and PostgreSQL both support ON CONFLICT DO NOTHING
		q = fmt.Sprintf(
			`INSERT INTO user_roles (user_id, role_id) VALUES (%s, %s) ON CONFLICT DO NOTHING`,
			s.ph(1), s.ph(2),
		)
	}
	_, err := s.db.ExecContext(ctx, q, userID, roleID)
	return err
}

// ---------------------------------------------------------------------------
// Plugins
// ---------------------------------------------------------------------------

// PluginRecord is a minimal view of the plugins table.
type PluginRecord struct {
	Name string
	Path string
}

// SavePlugin records a loaded plugin so it is loaded again on startup,
// replacing any earlier record with the same name.
func (s *Store) SavePlugin(ctx context.Context, name, path string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM plugins WHERE name = %s`, s.ph(1)), name); err != nil {
		return err
	}
	q := fmt.Sprintf(`INSERT INTO plugins (id, name, path, enabled, loaded_at) VALUES (%s, %s, %s, 1, CURRENT_TIMESTAMP)`,
		s.ph(1), s.ph(2), s.ph(3))
	if _, err := tx.ExecContext(ctx, q, uuid.New().String(), name, path); err != nil {
		return err
	}
	return tx.Commit()
}

// DeletePlugin removes a plugin's record so it isn't loaded on startup.
func (s *Store) DeletePlugin(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM plugins WHERE name = %s`, s.ph(1)), name)
	return err
}

func (s *Store) ListEnabledPlugins(ctx context.Context) ([]PluginRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, path FROM plugins WHERE enabled = 1 ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var plugins []PluginRecord
	for rows.Next() {
		var p PluginRecord
		if err := rows.Scan(&p.Name, &p.Path); err != nil {
			return nil, err
		}
		plugins = append(plugins, p)
	}
	return plugins, rows.Err()
}

// ---------------------------------------------------------------------------
// S3 config
// ---------------------------------------------------------------------------

// S3Config holds S3-compatible storage credentials.
// AccessKey and SecretKey are stored in the KMS-backed secrets table,
// not in plaintext in s3_config.
type S3Config struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

func (s *Store) SetS3Config(ctx context.Context, cfg S3Config) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("s3 config tx: %w", err)
	}
	defer tx.Rollback()

	var q string
	switch s.driver.(type) {
	case *MySQLDriver:
		q = fmt.Sprintf(`
			INSERT INTO s3_config (id, endpoint, bucket, region)
			VALUES (1, %s, %s, %s)
			ON DUPLICATE KEY UPDATE
				endpoint = VALUES(endpoint),
				bucket   = VALUES(bucket),
				region   = VALUES(region)
		`, s.ph(1), s.ph(2), s.ph(3))
	default: // SQLite and PostgreSQL
		q = fmt.Sprintf(`
			INSERT INTO s3_config (id, endpoint, bucket, region)
			VALUES (1, %s, %s, %s)
			ON CONFLICT(id) DO UPDATE SET
				endpoint = excluded.endpoint,
				bucket   = excluded.bucket,
				region   = excluded.region
		`, s.ph(1), s.ph(2), s.ph(3))
	}

	if _, err = tx.ExecContext(ctx, q, cfg.Endpoint, cfg.Bucket, cfg.Region); err != nil {
		return fmt.Errorf("upsert s3_config: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	if err := s.SetSecret(ctx, "s3_access_key", []byte(cfg.AccessKey)); err != nil {
		return fmt.Errorf("store s3 access key: %w", err)
	}
	return s.SetSecret(ctx, "s3_secret_key", []byte(cfg.SecretKey))
}

func (s *Store) GetS3Config(ctx context.Context) (S3Config, error) {
	var cfg S3Config
	err := s.db.QueryRowContext(ctx,
		`SELECT endpoint, bucket, region FROM s3_config WHERE id = 1`,
	).Scan(&cfg.Endpoint, &cfg.Bucket, &cfg.Region)
	if err == sql.ErrNoRows {
		return S3Config{}, fmt.Errorf("s3 config not set")
	}
	if err != nil {
		return S3Config{}, fmt.Errorf("query s3_config: %w", err)
	}

	accessKey, err := s.GetSecret(ctx, "s3_access_key")
	if err != nil {
		return S3Config{}, fmt.Errorf("get s3 access key: %w", err)
	}
	secretKey, err := s.GetSecret(ctx, "s3_secret_key")
	if err != nil {
		return S3Config{}, fmt.Errorf("get s3 secret key: %w", err)
	}

	cfg.AccessKey = string(accessKey)
	cfg.SecretKey = string(secretKey)
	return cfg, nil
}

// ---------------------------------------------------------------------------
// System settings (Settings → General/Mesh/Nodes/Auth) — a single row,
// same pattern as S3Config/git_config. Booleans are stored as 0/1 for
// portability across SQLite/MySQL/PostgreSQL.
// ---------------------------------------------------------------------------

type SystemSettings struct {
	ClusterName           string
	Region                string
	LogLevel              string
	MeshMTU               int
	MeshKeepaliveSeconds  int
	NodeDefaultRole       string
	NodeRequireApproval   bool
	AuthRequireMFA        bool
	AuthSessionTimeoutMin int
}

// defaultSystemSettings mirrors the column defaults, returned when no row
// has been written yet (fresh installs before the first Settings save).
func defaultSystemSettings() SystemSettings {
	return SystemSettings{
		LogLevel:              "info",
		MeshMTU:               1420,
		MeshKeepaliveSeconds:  25,
		NodeDefaultRole:       "remote",
		AuthSessionTimeoutMin: 1440,
	}
}

func (s *Store) GetSystemSettings(ctx context.Context) (SystemSettings, error) {
	var cfg SystemSettings
	var requireApproval, requireMFA int
	err := s.db.QueryRowContext(ctx, `
		SELECT cluster_name, region, log_level, mesh_mtu, mesh_keepalive_s,
		       node_default_role, node_require_approval, auth_require_mfa, auth_session_timeout_min
		FROM system_settings WHERE id = 1
	`).Scan(
		&cfg.ClusterName, &cfg.Region, &cfg.LogLevel, &cfg.MeshMTU, &cfg.MeshKeepaliveSeconds,
		&cfg.NodeDefaultRole, &requireApproval, &requireMFA, &cfg.AuthSessionTimeoutMin,
	)
	if err == sql.ErrNoRows {
		return defaultSystemSettings(), nil
	}
	if err != nil {
		return SystemSettings{}, fmt.Errorf("query system_settings: %w", err)
	}
	cfg.NodeRequireApproval = requireApproval != 0
	cfg.AuthRequireMFA = requireMFA != 0
	return cfg, nil
}

func (s *Store) UpdateSystemSettings(ctx context.Context, cfg SystemSettings) error {
	boolInt := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	args := []interface{}{
		cfg.ClusterName, cfg.Region, cfg.LogLevel, cfg.MeshMTU, cfg.MeshKeepaliveSeconds,
		cfg.NodeDefaultRole, boolInt(cfg.NodeRequireApproval), boolInt(cfg.AuthRequireMFA), cfg.AuthSessionTimeoutMin,
	}

	var q string
	switch s.driver.(type) {
	case *MySQLDriver:
		q = fmt.Sprintf(`
			INSERT INTO system_settings (
				id, cluster_name, region, log_level, mesh_mtu, mesh_keepalive_s,
				node_default_role, node_require_approval, auth_require_mfa, auth_session_timeout_min
			) VALUES (1, %s, %s, %s, %s, %s, %s, %s, %s, %s)
			ON DUPLICATE KEY UPDATE
				cluster_name = VALUES(cluster_name), region = VALUES(region), log_level = VALUES(log_level),
				mesh_mtu = VALUES(mesh_mtu), mesh_keepalive_s = VALUES(mesh_keepalive_s),
				node_default_role = VALUES(node_default_role), node_require_approval = VALUES(node_require_approval),
				auth_require_mfa = VALUES(auth_require_mfa), auth_session_timeout_min = VALUES(auth_session_timeout_min)
		`, s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9))
	default: // SQLite and PostgreSQL
		q = fmt.Sprintf(`
			INSERT INTO system_settings (
				id, cluster_name, region, log_level, mesh_mtu, mesh_keepalive_s,
				node_default_role, node_require_approval, auth_require_mfa, auth_session_timeout_min
			) VALUES (1, %s, %s, %s, %s, %s, %s, %s, %s, %s)
			ON CONFLICT(id) DO UPDATE SET
				cluster_name = excluded.cluster_name, region = excluded.region, log_level = excluded.log_level,
				mesh_mtu = excluded.mesh_mtu, mesh_keepalive_s = excluded.mesh_keepalive_s,
				node_default_role = excluded.node_default_role, node_require_approval = excluded.node_require_approval,
				auth_require_mfa = excluded.auth_require_mfa, auth_session_timeout_min = excluded.auth_session_timeout_min
		`, s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9))
	}

	_, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("upsert system_settings: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// WireGuard keys (stored via KMS secrets)
// ---------------------------------------------------------------------------

func (s *Store) SetWireGuardPrivateKey(ctx context.Context, ifaceName string, privateKey []byte) error {
	return s.SetSecret(ctx, "wg_private_key_"+ifaceName, privateKey)
}

func (s *Store) GetWireGuardPrivateKey(ctx context.Context, ifaceName string) ([]byte, error) {
	return s.GetSecret(ctx, "wg_private_key_"+ifaceName)
}

// ---------------------------------------------------------------------------
// WireGuard peers (for sync)
// ---------------------------------------------------------------------------

// WGPeerRecord represents a WireGuard peer from the database.
type WGPeerRecord struct {
	NodeID     string
	Endpoint   string
	AllowedIPs string
}

func (s *Store) UpsertWGPeer(ctx context.Context, p WGPeerRecord) error {
	switch s.driver.(type) {
	case *MySQLDriver:
		_, err := s.db.ExecContext(ctx,
			fmt.Sprintf(`INSERT INTO wg_peers (node_id, endpoint, allowed_ips)
				VALUES (%s, %s, %s)
				ON DUPLICATE KEY UPDATE endpoint=VALUES(endpoint), allowed_ips=VALUES(allowed_ips)`,
				s.ph(1), s.ph(2), s.ph(3)),
			p.NodeID, p.Endpoint, p.AllowedIPs)
		return err
	default: // SQLite and PostgreSQL
		_, err := s.db.ExecContext(ctx,
			fmt.Sprintf(`INSERT INTO wg_peers (node_id, endpoint, allowed_ips)
				VALUES (%s, %s, %s)
				ON CONFLICT (node_id) DO UPDATE SET endpoint=EXCLUDED.endpoint, allowed_ips=EXCLUDED.allowed_ips`,
				s.ph(1), s.ph(2), s.ph(3)),
			p.NodeID, p.Endpoint, p.AllowedIPs)
		return err
	}
}

func (s *Store) GetWGPeer(ctx context.Context, nodeID string) (WGPeerRecord, error) {
	q := fmt.Sprintf(`SELECT node_id, endpoint, allowed_ips FROM wg_peers WHERE node_id = %s`, s.ph(1))
	var p WGPeerRecord
	err := s.db.QueryRowContext(ctx, q, nodeID).Scan(&p.NodeID, &p.Endpoint, &p.AllowedIPs)
	if err != nil {
		return WGPeerRecord{}, fmt.Errorf("peer not found")
	}
	return p, nil
}

func (s *Store) UpdateWGPeerEndpoint(ctx context.Context, nodeID, endpoint string) error {
	q := fmt.Sprintf(`UPDATE wg_peers SET endpoint = %s WHERE node_id = %s`, s.ph(1), s.ph(2))
	_, err := s.db.ExecContext(ctx, q, endpoint, nodeID)
	return err
}

func (s *Store) ListWGPeers(ctx context.Context) ([]WGPeerRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT node_id, endpoint, allowed_ips FROM wg_peers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var peers []WGPeerRecord
	for rows.Next() {
		var p WGPeerRecord
		if err := rows.Scan(&p.NodeID, &p.Endpoint, &p.AllowedIPs); err != nil {
			return nil, err
		}
		peers = append(peers, p)
	}
	return peers, rows.Err()
}

// WGPeerHandshakeAges returns a map of nodeID → last_handshake time for all peers
// that have a recorded handshake. Peers with NULL last_handshake are omitted.
func (s *Store) WGPeerHandshakeAges(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_id, last_handshake FROM wg_peers WHERE last_handshake IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]time.Time)
	for rows.Next() {
		var nodeID, hs string
		if err := rows.Scan(&nodeID, &hs); err != nil {
			return nil, err
		}
		// Try RFC3339 first, then SQLite's default DATETIME format.
		t, err := time.Parse(time.RFC3339, hs)
		if err != nil {
			t, err = time.Parse("2006-01-02 15:04:05", hs)
		}
		if err == nil {
			out[nodeID] = t
		}
	}
	return out, rows.Err()
}

// NodeRecord represents a node from the database.
type NodeRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Address   string `json:"address"`
	PublicKey string `json:"public_key"`
	// Status is "approved" or "pending" — see node_require_approval in
	// system_settings. Nodes created while approval isn't required default
	// straight to "approved", so this column changes nothing for installs
	// that never turn the setting on.
	Status string `json:"status"`
}

func (s *Store) ListNodes(ctx context.Context) ([]NodeRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, type, address, public_key, status FROM nodes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []NodeRecord
	for rows.Next() {
		var n NodeRecord
		if err := rows.Scan(&n.ID, &n.Name, &n.Type, &n.Address, &n.PublicKey, &n.Status); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// NodeStatRecord is one row from the node_stats table.
type NodeStatRecord struct {
	ID          string  `json:"id"`
	CPUPercent  float64 `json:"cpu_percent"`
	MemUsed     uint64  `json:"mem_used"`
	MemTotal    uint64  `json:"mem_total"`
	DiskUsed    uint64  `json:"disk_used"`
	DiskTotal   uint64  `json:"disk_total"`
	Load1       float64 `json:"load_1"`
	Load5       float64 `json:"load_5"`
	Load15      float64 `json:"load_15"`
	RecordedAt  string  `json:"recorded_at"`
}

// SaveNodeStats inserts a stats row and prunes entries older than 24 hours.
func (s *Store) SaveNodeStats(ctx context.Context, r NodeStatRecord) error {
	q := fmt.Sprintf(`INSERT INTO node_stats
		(id, cpu_percent, mem_used, mem_total, disk_used, disk_total, load_1, load_5, load_15, recorded_at)
		VALUES (%s,%s,%s,%s,%s,%s,%s,%s,%s,%s)`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9), s.ph(10))
	if _, err := s.db.ExecContext(ctx, q,
		r.ID, r.CPUPercent, r.MemUsed, r.MemTotal,
		r.DiskUsed, r.DiskTotal, r.Load1, r.Load5, r.Load15, s.dbTime(r.RecordedAt),
	); err != nil {
		return err
	}
	// Prune rows older than 24 hours
	cutoff := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM node_stats WHERE recorded_at < %s`, s.ph(1)), s.dbTime(cutoff))
	return nil
}

// LatestNodeStats returns the most recent stats row, or an error if none exist.
func (s *Store) LatestNodeStats(ctx context.Context) (NodeStatRecord, error) {
	q := `SELECT id, cpu_percent, mem_used, mem_total, disk_used, disk_total,
	             load_1, load_5, load_15, recorded_at
	      FROM node_stats ORDER BY recorded_at DESC LIMIT 1`
	row := s.db.QueryRowContext(ctx, q)
	var r NodeStatRecord
	err := row.Scan(&r.ID, &r.CPUPercent, &r.MemUsed, &r.MemTotal,
		&r.DiskUsed, &r.DiskTotal, &r.Load1, &r.Load5, &r.Load15, &r.RecordedAt)
	return r, err
}

// ListNodeStatsHistory returns up to limit stats rows newest-first.
func (s *Store) ListNodeStatsHistory(ctx context.Context, limit int) ([]NodeStatRecord, error) {
	q := fmt.Sprintf(`SELECT id, cpu_percent, mem_used, mem_total, disk_used, disk_total,
	                         load_1, load_5, load_15, recorded_at
	                  FROM node_stats ORDER BY recorded_at DESC LIMIT %s`, s.ph(1))
	rows, err := s.db.QueryContext(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeStatRecord
	for rows.Next() {
		var r NodeStatRecord
		if err := rows.Scan(&r.ID, &r.CPUPercent, &r.MemUsed, &r.MemTotal,
			&r.DiskUsed, &r.DiskTotal, &r.Load1, &r.Load5, &r.Load15, &r.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// WalCheckpoint issues a WAL checkpoint on SQLite to ensure a consistent snapshot
// before a backup copy. Safe to call on PostgreSQL/MySQL — it does nothing.
func (s *Store) WalCheckpoint(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(FULL)`)
	return err
}

// ── Alert rules ───────────────────────────────────────────────────────────────

// AlertRule is a single alerting condition.
type AlertRule struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Condition     string  `json:"condition"` // cpu_percent | mem_percent | disk_percent | node_offline | handshake_age
	Threshold     float64 `json:"threshold"` // percent (0-100) or minutes depending on condition
	Severity      string  `json:"severity"`  // info | warning | critical
	Enabled       bool    `json:"enabled"`
	SilencedUntil string  `json:"silenced_until,omitempty"` // RFC3339 or empty
	CreatedAt     string  `json:"created_at"`
}

// AlertEvent is a fired (and possibly resolved) alert instance.
type AlertEvent struct {
	ID             string `json:"id"`
	RuleID         string `json:"rule_id"`
	RuleName       string `json:"rule_name"`
	Severity       string `json:"severity"`
	Message        string `json:"message"`
	FiredAt        string `json:"fired_at"`
	ResolvedAt     string `json:"resolved_at,omitempty"`
	AcknowledgedAt string `json:"acknowledged_at,omitempty"`
}

func (s *Store) CreateAlertRule(ctx context.Context, r AlertRule) error {
	q := fmt.Sprintf(`INSERT INTO alert_rules (id, name, %s, threshold, severity, enabled, silenced_until, created_at)
		VALUES (%s,%s,%s,%s,%s,%s,%s,%s)`, s.ident("condition"),
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8))
	createdAt := r.CreatedAt
	if createdAt == "" {
		createdAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, q, r.ID, r.Name, r.Condition, r.Threshold, r.Severity, boolToInt(r.Enabled), s.dbTime(r.SilencedUntil), s.dbTime(createdAt))
	return err
}

func (s *Store) ListAlertRules(ctx context.Context) ([]AlertRule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, `+s.ident("condition")+`, threshold, severity, enabled, silenced_until, created_at FROM alert_rules ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertRule
	for rows.Next() {
		var r AlertRule
		var enabled int
		var silenced *string
		if err := rows.Scan(&r.ID, &r.Name, &r.Condition, &r.Threshold, &r.Severity, &enabled, &silenced, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Enabled = enabled != 0
		if silenced != nil {
			r.SilencedUntil = *silenced
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAlertRule(ctx context.Context, r AlertRule) error {
	q := fmt.Sprintf(`UPDATE alert_rules SET name=%s, %s=%s, threshold=%s, severity=%s, enabled=%s, silenced_until=%s WHERE id=%s`,
		s.ph(1), s.ident("condition"), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7))
	_, err := s.db.ExecContext(ctx, q, r.Name, r.Condition, r.Threshold, r.Severity, boolToInt(r.Enabled), s.dbTime(r.SilencedUntil), r.ID)
	return err
}

func (s *Store) DeleteAlertRule(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM alert_rules WHERE id=%s`, s.ph(1)), id)
	return err
}

// ── Alert events ──────────────────────────────────────────────────────────────

func (s *Store) InsertAlertEvent(ctx context.Context, e AlertEvent) error {
	q := fmt.Sprintf(`INSERT INTO alert_events (id, rule_id, rule_name, severity, message, fired_at) VALUES (%s,%s,%s,%s,%s,%s)`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6))
	_, err := s.db.ExecContext(ctx, q, e.ID, e.RuleID, e.RuleName, e.Severity, e.Message, s.dbTime(e.FiredAt))
	return err
}

// OpenAlertEvent returns the most recent unresolved event for a rule, or sql.ErrNoRows.
func (s *Store) OpenAlertEvent(ctx context.Context, ruleID string) (AlertEvent, error) {
	q := fmt.Sprintf(`SELECT id, rule_id, rule_name, severity, message, fired_at FROM alert_events
		WHERE rule_id=%s AND resolved_at IS NULL ORDER BY fired_at DESC LIMIT 1`, s.ph(1))
	row := s.db.QueryRowContext(ctx, q, ruleID)
	var e AlertEvent
	err := row.Scan(&e.ID, &e.RuleID, &e.RuleName, &e.Severity, &e.Message, &e.FiredAt)
	return e, err
}

func (s *Store) ResolveAlertEvent(ctx context.Context, eventID, resolvedAt string) error {
	q := fmt.Sprintf(`UPDATE alert_events SET resolved_at=%s WHERE id=%s`, s.ph(1), s.ph(2))
	_, err := s.db.ExecContext(ctx, q, s.dbTime(resolvedAt), eventID)
	return err
}

func (s *Store) AcknowledgeAlertEvent(ctx context.Context, eventID, ackedAt string) error {
	q := fmt.Sprintf(`UPDATE alert_events SET acknowledged_at=%s WHERE id=%s`, s.ph(1), s.ph(2))
	_, err := s.db.ExecContext(ctx, q, s.dbTime(ackedAt), eventID)
	return err
}

func (s *Store) ListAlertEvents(ctx context.Context, limit int) ([]AlertEvent, error) {
	q := fmt.Sprintf(`SELECT id, rule_id, rule_name, severity, message, fired_at,
		resolved_at, acknowledged_at
		FROM alert_events ORDER BY fired_at DESC LIMIT %s`, s.ph(1))
	rows, err := s.db.QueryContext(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertEvent
	for rows.Next() {
		var e AlertEvent
		// Nullable timestamps: COALESCE(x, '') would mix types, which
		// PostgreSQL rejects.
		var resolved, acked sql.NullString
		if err := rows.Scan(&e.ID, &e.RuleID, &e.RuleName, &e.Severity, &e.Message, &e.FiredAt, &resolved, &acked); err != nil {
			return nil, err
		}
		e.ResolvedAt, e.AcknowledgedAt = resolved.String, acked.String
		out = append(out, e)
	}
	return out, rows.Err()
}

// ── File transfers ──────────────────────────────────────────────────────────
// One row per (node, file) distribution attempt — a group target expands to
// one row per member node, so status/errors are always tracked per-node even
// when the original request named a group.

type FileTransfer struct {
	ID              string `json:"id"`
	TargetType      string `json:"target_type"` // "node" | "group"
	TargetID        string `json:"target_id"`
	NodeID          string `json:"node_id"`
	NodeName        string `json:"node_name"`
	Filename        string `json:"filename"`
	DestinationPath string `json:"destination_path"`
	Permissions     string `json:"permissions"`
	SizeBytes       int64  `json:"size_bytes"`
	Status          string `json:"status"` // pending | in_progress | done | failed
	Error           string `json:"error,omitempty"`
	CreatedAt       string `json:"created_at"`
	CompletedAt     string `json:"completed_at,omitempty"`
}

func (s *Store) CreateFileTransfer(ctx context.Context, t FileTransfer) error {
	q := fmt.Sprintf(`INSERT INTO file_transfers
		(id, target_type, target_id, node_id, node_name, filename, destination_path, permissions, size_bytes, status, created_at)
		VALUES (%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s)`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9), s.ph(10), s.ph(11))
	_, err := s.db.ExecContext(ctx, q, t.ID, t.TargetType, t.TargetID, t.NodeID, t.NodeName, t.Filename,
		t.DestinationPath, t.Permissions, t.SizeBytes, t.Status, s.dbTime(t.CreatedAt))
	return err
}

func (s *Store) UpdateFileTransferStatus(ctx context.Context, id, status, errMsg, completedAt string) error {
	q := fmt.Sprintf(`UPDATE file_transfers SET status=%s, error=%s, completed_at=%s WHERE id=%s`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4))
	_, err := s.db.ExecContext(ctx, q, status, errMsg, s.dbTime(completedAt), id)
	return err
}

func (s *Store) ListFileTransfers(ctx context.Context, limit int) ([]FileTransfer, error) {
	q := fmt.Sprintf(`SELECT id, target_type, target_id, node_id, node_name, filename, destination_path,
		permissions, size_bytes, status, COALESCE(error,''), created_at, completed_at
		FROM file_transfers ORDER BY created_at DESC LIMIT %s`, s.ph(1))
	rows, err := s.db.QueryContext(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileTransfer
	for rows.Next() {
		var t FileTransfer
		var completed sql.NullString
		if err := rows.Scan(&t.ID, &t.TargetType, &t.TargetID, &t.NodeID, &t.NodeName, &t.Filename, &t.DestinationPath,
			&t.Permissions, &t.SizeBytes, &t.Status, &t.Error, &t.CreatedAt, &completed); err != nil {
			return nil, err
		}
		t.CompletedAt = completed.String
		out = append(out, t)
	}
	return out, rows.Err()
}

// ── helpers ───────────────────────────────────────────────────────────────────

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

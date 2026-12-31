package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

type SQLiteDriver struct {
	// Key, when set, opens the database encrypted at rest (see
	// sqlite_encryption.go). dsn must then be a plain file path.
	Key []byte
}

func (d SQLiteDriver) Open(dsn string) (*sql.DB, error) {
	var db *sql.DB
	var err error
	if d.Key != nil {
		if strings.HasPrefix(dsn, "file:") || strings.Contains(dsn, "?") {
			return nil, fmt.Errorf("an encrypted SQLite database needs a plain file path, not %q", dsn)
		}
		db, err = sql.Open("sqlite3", sqliteURI(dsn, d.Key))
	} else {
		db, err = sql.Open("sqlite", dsn)
	}
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite doesn't support concurrent writes
	return db, nil
}

func (d SQLiteDriver) Placeholder(_ int) string { return "?" }

func (d SQLiteDriver) Migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, sqliteSchema); err != nil {
		return err
	}
	// Idempotent column additions for databases created before these columns existed.
	for _, q := range []string{
		`ALTER TABLE users ADD COLUMN totp_secret TEXT`,
		`ALTER TABLE users ADD COLUMN totp_enabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE audit_logs ADD COLUMN actor TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE audit_logs ADD COLUMN actor_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE audit_logs ADD COLUMN outcome TEXT NOT NULL DEFAULT 'success'`,
		// OTEL span fields on traces table
		`ALTER TABLE traces ADD COLUMN trace_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE traces ADD COLUMN span_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE traces ADD COLUMN parent_span_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE traces ADD COLUMN service TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE traces ADD COLUMN kind TEXT NOT NULL DEFAULT 'internal'`,
		`ALTER TABLE traces ADD COLUMN source TEXT NOT NULL DEFAULT 'internal'`,
		`ALTER TABLE traces ADD COLUMN attributes TEXT NOT NULL DEFAULT '{}'`,
		// OTEL fields on system_logs table
		`ALTER TABLE system_logs ADD COLUMN service TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE system_logs ADD COLUMN source TEXT NOT NULL DEFAULT 'internal'`,
		`ALTER TABLE system_logs ADD COLUMN trace_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE system_logs ADD COLUMN span_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE system_logs ADD COLUMN attributes TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE users ADD COLUMN email TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`,
		// Failed-login backoff and lockout (see store/login_guard.go).
		`ALTER TABLE users ADD COLUMN failed_logins INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN lockout_level INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN retry_after INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN locked INTEGER NOT NULL DEFAULT 0`,
		// Audit forwarder position (see store/audit_forwarders.go).
		`ALTER TABLE audit_forwarders ADD COLUMN forward_cursor TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN email TEXT`,
		// 'approved' preserves existing behavior for nodes created before
		// approval workflows existed, and for any node created while
		// node_require_approval is off.
		`ALTER TABLE nodes ADD COLUMN status TEXT NOT NULL DEFAULT 'approved'`,
	} {
		db.ExecContext(ctx, q) // intentionally ignore "duplicate column" errors
	}

	// alert_rules and alert_events tables
	db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS alert_rules (
		id             TEXT PRIMARY KEY,
		name           TEXT NOT NULL,
		condition      TEXT NOT NULL,
		threshold      REAL NOT NULL DEFAULT 0,
		severity       TEXT NOT NULL DEFAULT 'warning',
		enabled        INTEGER NOT NULL DEFAULT 1,
		silenced_until DATETIME,
		created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`)
	db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS alert_events (
		id              TEXT PRIMARY KEY,
		rule_id         TEXT NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
		rule_name       TEXT NOT NULL,
		severity        TEXT NOT NULL,
		message         TEXT NOT NULL,
		fired_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		resolved_at     DATETIME,
		acknowledged_at DATETIME
	)`)

	// file_transfers — one row per (node, file) distribution attempt, whether
	// the original request targeted a single node or a whole group.
	db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS file_transfers (
		id               TEXT PRIMARY KEY,
		target_type      TEXT NOT NULL,
		target_id        TEXT NOT NULL,
		node_id          TEXT NOT NULL,
		node_name        TEXT NOT NULL,
		filename         TEXT NOT NULL,
		destination_path TEXT NOT NULL,
		permissions      TEXT NOT NULL DEFAULT '0644',
		size_bytes       INTEGER NOT NULL DEFAULT 0,
		status           TEXT NOT NULL DEFAULT 'pending',
		error            TEXT NOT NULL DEFAULT '',
		created_at       DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		completed_at     DATETIME
	)`)

	// node_stats table — rolling 24-hour resource metric history
	db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS node_stats (
		id           TEXT PRIMARY KEY,
		cpu_percent  REAL NOT NULL DEFAULT 0,
		mem_used     INTEGER NOT NULL DEFAULT 0,
		mem_total    INTEGER NOT NULL DEFAULT 0,
		disk_used    INTEGER NOT NULL DEFAULT 0,
		disk_total   INTEGER NOT NULL DEFAULT 0,
		load_1       REAL NOT NULL DEFAULT 0,
		load_5       REAL NOT NULL DEFAULT 0,
		load_15      REAL NOT NULL DEFAULT 0,
		recorded_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`)

	// otel_metrics table (new — safe to CREATE IF NOT EXISTS)
	db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS otel_metrics (
		id         TEXT PRIMARY KEY,
		time       DATETIME NOT NULL,
		name       TEXT NOT NULL,
		service    TEXT NOT NULL DEFAULT '',
		source     TEXT NOT NULL DEFAULT '',
		type       TEXT NOT NULL DEFAULT 'gauge',
		value      REAL NOT NULL DEFAULT 0,
		labels     TEXT NOT NULL DEFAULT '{}',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`)

	// Recreate nodes table if it was created with the old type CHECK ('hub','peer','edge').
	var typeCheck string
	db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='nodes'`).Scan(&typeCheck)
	if typeCheck != "" && !strings.Contains(typeCheck, "remote") {
		if _, err := db.ExecContext(ctx, `
			ALTER TABLE nodes RENAME TO nodes_old;
			CREATE TABLE nodes (
				id          TEXT PRIMARY KEY,
				name        TEXT NOT NULL,
				type        TEXT NOT NULL CHECK(type IN ('hub','remote')),
				address     TEXT NOT NULL,
				public_key  TEXT NOT NULL,
				created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
			);
			INSERT INTO nodes SELECT id, name,
				CASE type WHEN 'peer' THEN 'remote' WHEN 'edge' THEN 'remote' WHEN 'combined' THEN 'remote' ELSE type END,
				address, public_key, created_at FROM nodes_old;
			DROP TABLE nodes_old;
		`); err != nil {
			return err
		}
	}

	return nil
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS nodes (
			id          TEXT PRIMARY KEY,
			name        TEXT NOT NULL,
			type        TEXT NOT NULL CHECK(type IN ('hub','remote')),
			address     TEXT NOT NULL,
			public_key  TEXT NOT NULL,
			status      TEXT NOT NULL DEFAULT 'approved',
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS wg_peers (
			node_id         TEXT PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
			endpoint        TEXT NOT NULL,
			allowed_ips     TEXT NOT NULL,
			last_handshake  DATETIME
		);

		CREATE TABLE IF NOT EXISTS git_config (
			id             INTEGER PRIMARY KEY CHECK(id = 1),
			repo_url       TEXT NOT NULL,
			branch         TEXT NOT NULL DEFAULT 'main',
			last_synced_at DATETIME
		);

		CREATE TABLE IF NOT EXISTS s3_config (
			id       INTEGER PRIMARY KEY CHECK(id = 1),
			endpoint TEXT NOT NULL,
			bucket   TEXT NOT NULL,
			region   TEXT NOT NULL
		);

		CREATE TABLE IF NOT EXISTS plugins (
			id        TEXT PRIMARY KEY,
			name      TEXT NOT NULL UNIQUE,
			path      TEXT NOT NULL,
			enabled   INTEGER NOT NULL DEFAULT 1,
			loaded_at DATETIME
		);

		CREATE TABLE IF NOT EXISTS plugin_kv (
			plugin_id  TEXT NOT NULL REFERENCES plugins(id) ON DELETE CASCADE,
			key        TEXT NOT NULL,
			value      BLOB NOT NULL,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (plugin_id, key)
		);

		CREATE TABLE IF NOT EXISTS users (
			id            TEXT PRIMARY KEY,
			username      TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			totp_secret   TEXT,
			totp_enabled  INTEGER NOT NULL DEFAULT 0,
			created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS api_keys (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			key_hash   TEXT NOT NULL UNIQUE,
			name       TEXT NOT NULL,
			expires_at DATETIME,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS roles (
			id          TEXT PRIMARY KEY,
			name        TEXT NOT NULL UNIQUE,
			description TEXT
		);

		CREATE TABLE IF NOT EXISTS permissions (
			id       TEXT PRIMARY KEY,
			name     TEXT NOT NULL UNIQUE,
			resource TEXT NOT NULL,
			action   TEXT NOT NULL,
			UNIQUE(resource, action)
		);

		CREATE TABLE IF NOT EXISTS role_permissions (
			role_id       TEXT NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
			permission_id TEXT NOT NULL REFERENCES permissions(id) ON DELETE CASCADE,
			PRIMARY KEY (role_id, permission_id)
		);

		CREATE TABLE IF NOT EXISTS user_roles (
			user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			role_id TEXT NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
			PRIMARY KEY (user_id, role_id)
		);

		CREATE TABLE IF NOT EXISTS secrets (
			key             TEXT PRIMARY KEY,
			dek_encrypted   BLOB NOT NULL,
			value_encrypted BLOB NOT NULL,
			provider        TEXT NOT NULL,
			updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS app_secrets (
			id          TEXT PRIMARY KEY,
			name        TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL DEFAULT '',
			created_by  TEXT NOT NULL DEFAULT '',
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_by  TEXT NOT NULL DEFAULT '',
			updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS gitops_sources (
			id                     TEXT PRIMARY KEY,
			name                   TEXT NOT NULL,
			repo_url               TEXT NOT NULL,
			branch                 TEXT NOT NULL DEFAULT 'main',
			path                   TEXT NOT NULL DEFAULT '',
			manifest_type          TEXT NOT NULL DEFAULT 'compose',
			target_node_id         TEXT NOT NULL DEFAULT '',
			username               TEXT NOT NULL DEFAULT '',
			poll_interval_seconds  INTEGER NOT NULL DEFAULT 60,
			enabled                INTEGER NOT NULL DEFAULT 1,
			last_synced_at         DATETIME,
			last_commit_sha        TEXT NOT NULL DEFAULT '',
			last_content_hash      TEXT NOT NULL DEFAULT '',
			last_status            TEXT NOT NULL DEFAULT '',
			last_error             TEXT NOT NULL DEFAULT '',
			created_by             TEXT NOT NULL DEFAULT '',
			created_at             DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_by             TEXT NOT NULL DEFAULT '',
			updated_at             DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS gitops_sync_events (
			id           TEXT PRIMARY KEY,
			source_id    TEXT NOT NULL REFERENCES gitops_sources(id) ON DELETE CASCADE,
			commit_sha   TEXT NOT NULL DEFAULT '',
			status       TEXT NOT NULL,
			message      TEXT NOT NULL DEFAULT '',
			triggered_by TEXT NOT NULL DEFAULT '',
			started_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			finished_at  DATETIME
		);

		CREATE TABLE IF NOT EXISTS setup_state (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);

		CREATE TABLE IF NOT EXISTS system_settings (
			id                       INTEGER PRIMARY KEY CHECK(id = 1),
			cluster_name             TEXT NOT NULL DEFAULT '',
			region                   TEXT NOT NULL DEFAULT '',
			log_level                TEXT NOT NULL DEFAULT 'info',
			mesh_mtu                 INTEGER NOT NULL DEFAULT 1420,
			mesh_keepalive_s         INTEGER NOT NULL DEFAULT 25,
			node_default_role        TEXT NOT NULL DEFAULT 'remote',
			node_require_approval    INTEGER NOT NULL DEFAULT 0,
			auth_require_mfa         INTEGER NOT NULL DEFAULT 0,
			auth_session_timeout_min INTEGER NOT NULL DEFAULT 1440
		);

		CREATE TABLE IF NOT EXISTS storage_backends (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL UNIQUE,
		provider   TEXT NOT NULL DEFAULT 'minio',
		endpoint   TEXT NOT NULL,
		region     TEXT NOT NULL DEFAULT 'us-east-1',
		access_key TEXT NOT NULL DEFAULT '',
		path_style INTEGER NOT NULL DEFAULT 1,
		use_ssl    INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS recovery_codes (
		id         TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		code_hash  TEXT NOT NULL UNIQUE,
		used       INTEGER NOT NULL DEFAULT 0,
		used_at    DATETIME,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS audit_logs (
		id        TEXT PRIMARY KEY,
		time      DATETIME NOT NULL,
		action    TEXT NOT NULL,
		actor     TEXT NOT NULL DEFAULT '',
		actor_id  TEXT NOT NULL DEFAULT '',
		outcome   TEXT NOT NULL DEFAULT 'success',
		method    TEXT NOT NULL,
		path      TEXT NOT NULL,
		trace_id  TEXT NOT NULL DEFAULT '',
		client_ip TEXT NOT NULL DEFAULT '',
		extra     TEXT NOT NULL DEFAULT '{}',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS system_logs (
		id         TEXT PRIMARY KEY,
		time       DATETIME NOT NULL,
		level      TEXT NOT NULL,
		message    TEXT NOT NULL,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS traces (
		id          TEXT PRIMARY KEY,
		time        DATETIME NOT NULL,
		name        TEXT NOT NULL,
		duration_ms INTEGER NOT NULL,
		status      TEXT NOT NULL,
		error       TEXT NOT NULL DEFAULT '',
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS hub_leases (
		holder_id  TEXT NOT NULL,
		expires_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		-- single-row table enforced by constant primary key
		id         INTEGER PRIMARY KEY CHECK(id = 1)
	);

	CREATE TABLE IF NOT EXISTS federation_peers (
		id             TEXT PRIMARY KEY,
		name           TEXT NOT NULL,
		hub_url        TEXT NOT NULL,
		wg_endpoint    TEXT NOT NULL,
		wg_public_key  TEXT NOT NULL,
		mesh_cidr      TEXT NOT NULL,
		allowed_ips    TEXT NOT NULL DEFAULT '',
		status         TEXT NOT NULL DEFAULT 'pending',
		last_seen      DATETIME,
		created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS node_labels (
		node_id   TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
		label_key TEXT NOT NULL,
		value     TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (node_id, label_key)
	);

	CREATE TABLE IF NOT EXISTS placement_history (
		id         TEXT PRIMARY KEY,
		workload   TEXT NOT NULL,
		dry_run    INTEGER NOT NULL DEFAULT 0,
		spec       TEXT NOT NULL,
		result     TEXT NOT NULL,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_placement_history_workload ON placement_history(workload, created_at);

	CREATE TABLE IF NOT EXISTS node_groups (
		id          TEXT PRIMARY KEY,
		name        TEXT NOT NULL UNIQUE,
		description TEXT NOT NULL DEFAULT '',
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS webhook_configs (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		url        TEXT NOT NULL,
		secret     TEXT NOT NULL DEFAULT '',
		events     TEXT NOT NULL DEFAULT '[]',
		enabled    INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS scim_tokens (
		id          TEXT PRIMARY KEY,
		token_hash  TEXT NOT NULL UNIQUE,
		description TEXT NOT NULL DEFAULT '',
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS node_group_members (
		group_id TEXT NOT NULL REFERENCES node_groups(id) ON DELETE CASCADE,
		node_id  TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
		PRIMARY KEY (group_id, node_id)
	);

	CREATE TABLE IF NOT EXISTS network_policies (
		id          TEXT PRIMARY KEY,
		name        TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		enabled     INTEGER NOT NULL DEFAULT 1,
		priority    INTEGER NOT NULL DEFAULT 100,
		action      TEXT NOT NULL DEFAULT 'deny',
		protocol    TEXT NOT NULL DEFAULT 'any',
		port        TEXT NOT NULL DEFAULT '',
		src_type    TEXT NOT NULL DEFAULT 'any',
		src_id      TEXT NOT NULL DEFAULT '',
		dst_type    TEXT NOT NULL DEFAULT 'any',
		dst_id      TEXT NOT NULL DEFAULT '',
		created_by  TEXT NOT NULL DEFAULT '',
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_by  TEXT NOT NULL DEFAULT '',
		updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS network_policy_settings (
		id           INTEGER PRIMARY KEY CHECK (id = 1),
		default_deny INTEGER NOT NULL DEFAULT 0,
		updated_by   TEXT NOT NULL DEFAULT '',
		updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS audit_forwarders (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL,
		url        TEXT NOT NULL,
		format     TEXT NOT NULL DEFAULT 'json',
		enabled    INTEGER NOT NULL DEFAULT 1,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS sso_identities (
		id         TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id),
		provider   TEXT NOT NULL,
		subject    TEXT NOT NULL,
		email      TEXT,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(provider, subject)
	);

	PRAGMA journal_mode=WAL;
		PRAGMA foreign_keys=ON;
		PRAGMA secure_delete=ON;
		PRAGMA auto_vacuum=FULL;
`

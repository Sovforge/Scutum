package store

import (
	"context"
	"fmt"
	"strings"
)

type InstallType string

const (
	InstallHub    InstallType = "hub"
	InstallRemote InstallType = "remote"
)

// legacyInstallCombined was an install type that acted as a hub and could
// also connect upstream to another hub. It no longer exists; see
// MigrateCombinedInstall.
const legacyInstallCombined = "combined"

// MigrateCombinedInstall converts a "combined" install, which no longer
// exists, into a hub (the role it ran: it had the WireGuard listen port and
// served edges), and any "combined" node records into "remote". It reports
// whether this install was combined, so the caller can warn that an upstream
// hub link it may have had is no longer managed.
func (s *Store) MigrateCombinedInstall(ctx context.Context) (bool, error) {
	// SQLite and Postgres already reject the type; MySQL has no CHECK.
	if _, err := s.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE nodes SET type = %s WHERE type = %s`, s.ph(1), s.ph(2)),
		string(InstallRemote), legacyInstallCombined); err != nil {
		return false, fmt.Errorf("migrate combined nodes: %w", err)
	}
	t, err := s.GetInstallType(ctx)
	if err != nil || t != legacyInstallCombined {
		return false, nil // not set up yet, or not combined
	}
	if err := s.SetInstallType(ctx, InstallHub); err != nil {
		return false, fmt.Errorf("migrate combined install: %w", err)
	}
	return true, nil
}

func (s *Store) IsSetupComplete(ctx context.Context) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM setup_state WHERE `+s.ident("key")+` = 'complete' AND value = 'true'`,
	).Scan(&count)
	return count > 0, err
}

func (s *Store) MarkSetupComplete(ctx context.Context) error {
	var q string
	switch s.driver.(type) {
	case *MySQLDriver:
		q = "INSERT INTO setup_state (`key`, value) VALUES ('complete', 'true') ON DUPLICATE KEY UPDATE value = 'true'"
	default:
		q = "INSERT INTO setup_state (key, value) VALUES ('complete', 'true') ON CONFLICT(key) DO UPDATE SET value = 'true'"
	}
	_, err := s.db.ExecContext(ctx, q)
	return err
}

func (s *Store) SetKMSProvider(ctx context.Context, provider string) error {
	var q string
	switch s.driver.(type) {
	case *MySQLDriver:
		q = fmt.Sprintf("INSERT INTO setup_state (`key`, value) VALUES ('kms_provider', %s) ON DUPLICATE KEY UPDATE value = VALUES(value)", s.ph(1))
	default:
		q = fmt.Sprintf("INSERT INTO setup_state (key, value) VALUES ('kms_provider', %s) ON CONFLICT(key) DO UPDATE SET value = excluded.value", s.ph(1))
	}
	_, err := s.db.ExecContext(ctx, q, provider)
	return err
}

func (s *Store) GetKMSProvider(ctx context.Context) (string, error) {
	var provider string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM setup_state WHERE `+s.ident("key")+` = 'kms_provider'`,
	).Scan(&provider)
	if err != nil {
		return "", fmt.Errorf("kms provider not set: %w", err)
	}
	return provider, nil
}

func (s *Store) SetInstallType(ctx context.Context, t InstallType) error {
	var q string
	switch s.driver.(type) {
	case *MySQLDriver:
		q = fmt.Sprintf("INSERT INTO setup_state (`key`, value) VALUES ('install_type', %s) ON DUPLICATE KEY UPDATE value = VALUES(value)", s.ph(1))
	default:
		q = fmt.Sprintf("INSERT INTO setup_state (key, value) VALUES ('install_type', %s) ON CONFLICT(key) DO UPDATE SET value = excluded.value", s.ph(1))
	}
	_, err := s.db.ExecContext(ctx, q, string(t))
	return err
}

func (s *Store) GetInstallType(ctx context.Context) (InstallType, error) {
	var t string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM setup_state WHERE `+s.ident("key")+` = 'install_type'`,
	).Scan(&t)
	if err != nil {
		return "", fmt.Errorf("install type not set: %w", err)
	}
	return InstallType(t), nil
}

func NewDriver(name string) (Driver, error) {
	switch name {
	case "sqlite":
		return &SQLiteDriver{}, nil
	case "postgres":
		return &PostgresDriver{}, nil
	case "mysql":
		return &MySQLDriver{}, nil
	default:
		return nil, fmt.Errorf("unknown database driver: %q", name)
	}
}

// TrimNodePublicKeys removes surrounding whitespace from stored WireGuard
// public keys. Setups before this fix stored a node's own key straight from
// `wg show`, including its trailing newline, which `wg set` rejects and which
// never matches the keys `wg` reports. It returns how many keys it fixed.
func (s *Store) TrimNodePublicKeys(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, public_key FROM nodes`)
	if err != nil {
		return 0, err
	}
	type fix struct{ id, key string }
	var fixes []fix
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return 0, err
		}
		if t := strings.TrimSpace(key); t != key {
			fixes = append(fixes, fix{id, t})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	q := fmt.Sprintf(`UPDATE nodes SET public_key = %s WHERE id = %s`, s.ph(1), s.ph(2))
	for _, f := range fixes {
		if _, err := s.db.ExecContext(ctx, q, f.key, f.id); err != nil {
			return 0, err
		}
	}
	return len(fixes), nil
}

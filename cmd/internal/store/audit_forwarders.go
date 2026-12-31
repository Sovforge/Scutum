package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"scutum/cmd/internal/utils"
)

type AuditForwarder struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	Format    string    `json:"format"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateAuditForwarder(ctx context.Context, id, name, url, format string) error {
	_, err := s.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO audit_forwarders (id,name,url,format,enabled) VALUES (%s,%s,%s,%s,1)`,
			s.ph(1), s.ph(2), s.ph(3), s.ph(4)),
		id, name, url, format)
	return err
}

func (s *Store) ListAuditForwarders(ctx context.Context) ([]AuditForwarder, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,name,url,format,enabled,created_at FROM audit_forwarders ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditForwarder
	for rows.Next() {
		var f AuditForwarder
		var enabled int
		if err := rows.Scan(&f.ID, &f.Name, &f.URL, &f.Format, &enabled, &f.CreatedAt); err != nil {
			return nil, err
		}
		f.Enabled = enabled != 0
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) GetAuditForwarder(ctx context.Context, id string) (AuditForwarder, error) {
	var f AuditForwarder
	var enabled int
	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT id,name,url,format,enabled,created_at FROM audit_forwarders WHERE id=%s`, s.ph(1)), id).
		Scan(&f.ID, &f.Name, &f.URL, &f.Format, &enabled, &f.CreatedAt)
	if err != nil {
		return AuditForwarder{}, err
	}
	f.Enabled = enabled != 0
	return f, nil
}

func (s *Store) UpdateAuditForwarder(ctx context.Context, id, name, url, format string, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	_, err := s.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE audit_forwarders SET name=%s,url=%s,format=%s,enabled=%s WHERE id=%s`,
			s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5)),
		name, url, format, en, id)
	return err
}

func (s *Store) DeleteAuditForwarder(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM audit_forwarders WHERE id=%s`, s.ph(1)), id)
	return err
}

func (s *Store) ListEnabledAuditForwarders(ctx context.Context) ([]AuditForwarder, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,name,url,format,enabled,created_at FROM audit_forwarders WHERE enabled=1 ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditForwarder
	for rows.Next() {
		var f AuditForwarder
		var enabled int
		if err := rows.Scan(&f.ID, &f.Name, &f.URL, &f.Format, &enabled, &f.CreatedAt); err != nil {
			return nil, err
		}
		f.Enabled = enabled != 0
		out = append(out, f)
	}
	return out, rows.Err()
}

// AuditRecord is an audit log entry with its row ID.
type AuditRecord struct {
	ID string
	utils.AuditEntry
}

// ListAuditLogsSince returns audit entries with time >= since, oldest first,
// at most limit of them.
func (s *Store) ListAuditLogsSince(ctx context.Context, since time.Time, limit int) ([]AuditRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT id, time, action, actor, actor_id, outcome, method, path, trace_id, client_ip, extra
		             FROM audit_logs WHERE time >= %s ORDER BY time ASC, id ASC LIMIT %s`, s.ph(1), s.ph(2)),
		since.UTC(), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AuditRecord
	for rows.Next() {
		var r AuditRecord
		var extraJSON string
		if err := rows.Scan(&r.ID, &r.Time, &r.Action, &r.Actor, &r.ActorID, &r.Outcome,
			&r.Method, &r.Path, &r.TraceID, &r.ClientIP, &extraJSON); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(extraJSON), &r.Extra)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetAuditForwarderCursor returns the forwarder's stored position ("" if none).
func (s *Store) GetAuditForwarderCursor(ctx context.Context, id string) (string, error) {
	var cursor sql.NullString
	err := s.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT forward_cursor FROM audit_forwarders WHERE id=%s`, s.ph(1)), id).Scan(&cursor)
	return cursor.String, err
}

// SetAuditForwarderCursor stores the forwarder's position.
func (s *Store) SetAuditForwarderCursor(ctx context.Context, id, cursor string) error {
	_, err := s.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE audit_forwarders SET forward_cursor=%s WHERE id=%s`, s.ph(1), s.ph(2)), cursor, id)
	return err
}

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// PlacementRecord is one placement decision for a workload: the spec it was
// made with and the result (selected / eligible / skipped nodes), both as
// JSON, for a deploy or a dry run.
type PlacementRecord struct {
	ID        string    `json:"id"`
	Workload  string    `json:"workload"`
	DryRun    bool      `json:"dry_run"`
	Spec      string    `json:"spec"`
	Result    string    `json:"result"`
	CreatedAt time.Time `json:"created_at"`
}

// RecordPlacement stores a placement decision.
func (s *Store) RecordPlacement(ctx context.Context, workload string, dryRun bool, spec, result string) (PlacementRecord, error) {
	rec := PlacementRecord{ID: uuid.New().String(), Workload: workload, DryRun: dryRun, Spec: spec, Result: result, CreatedAt: time.Now().UTC()}
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO placement_history (id, workload, dry_run, spec, result, created_at) VALUES (%s, %s, %s, %s, %s, %s)`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6)),
		rec.ID, rec.Workload, rec.DryRun, rec.Spec, rec.Result, rec.CreatedAt)
	return rec, err
}

// ListPlacementHistory returns the newest placement decisions, for one
// workload or (workload "") all, up to limit.
func (s *Store) ListPlacementHistory(ctx context.Context, workload string, limit int) ([]PlacementRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, workload, dry_run, spec, result, created_at FROM placement_history`
	args := []any{}
	if workload != "" {
		q += fmt.Sprintf(` WHERE workload = %s`, s.ph(1))
		args = append(args, workload)
	}
	q += fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d`, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlacementRecord{}
	for rows.Next() {
		var r PlacementRecord
		if err := rows.Scan(&r.ID, &r.Workload, &r.DryRun, &r.Spec, &r.Result, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

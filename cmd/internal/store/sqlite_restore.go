package store

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// PendingRestoreSuffix marks a database file staged by a restore. It is
// swapped in by ApplyPendingSQLiteRestore on the next start.
const PendingRestoreSuffix = ".restore-pending"

// ApplyPendingSQLiteRestore replaces the SQLite database at dbPath with a
// staged restore, if there is one. It must run before the database is
// opened. The old database's -wal and -shm files are removed too: left in
// place, SQLite would replay the old write-ahead log onto the restored file.
// The replaced database is kept as dbPath + ".before-restore".
func ApplyPendingSQLiteRestore(dbPath string) (bool, error) {
	staged := dbPath + PendingRestoreSuffix
	if _, err := os.Stat(staged); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	if _, err := os.Stat(dbPath); err == nil {
		if err := os.Rename(dbPath, dbPath+".before-restore"); err != nil {
			return false, fmt.Errorf("keep the current database: %w", err)
		}
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(dbPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("remove %s: %w", dbPath+suffix, err)
		}
	}
	if err := os.Rename(staged, dbPath); err != nil {
		return false, fmt.Errorf("move the restored database into place: %w", err)
	}
	return true, nil
}

// SQLiteSnapshot runs fn while the database file on disk is complete and
// unchanging, so fn can copy it. It checkpoints the WAL into the main file,
// then holds a transaction on the store's only connection: nothing can
// write, and no checkpoint can run, until fn returns.
func (s *Store) SQLiteSnapshot(ctx context.Context, fn func() error) error {
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil {
		return err
	}
	return fn()
}

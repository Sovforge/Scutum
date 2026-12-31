package store

import (
	"context"
	"fmt"
)

// LoginState is an account's failed-login record: consecutive failures,
// how many times backoff has kicked in, when the next attempt is allowed
// (unix seconds) and whether the account is locked.
type LoginState struct {
	Failed     int
	Level      int
	RetryAfter int64
	Locked     bool
}

func (s *Store) GetLoginState(ctx context.Context, userID string) (LoginState, error) {
	var st LoginState
	var locked int
	err := s.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT COALESCE(failed_logins,0), COALESCE(lockout_level,0), COALESCE(retry_after,0), COALESCE(locked,0) FROM users WHERE id = %s`, s.ph(1)),
		userID).Scan(&st.Failed, &st.Level, &st.RetryAfter, &locked)
	st.Locked = locked != 0
	return st, err
}

func (s *Store) SaveLoginState(ctx context.Context, userID string, st LoginState) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(
		`UPDATE users SET failed_logins = %s, lockout_level = %s, retry_after = %s, locked = %s WHERE id = %s`,
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5)),
		st.Failed, st.Level, st.RetryAfter, boolToInt(st.Locked), userID)
	return err
}

// UnlockUser clears an account's lock and failure record and sets a new
// password: whoever guessed at the old one may still be trying it.
func (s *Store) UnlockUser(ctx context.Context, userID, passwordHash string) error {
	res, err := s.db.ExecContext(ctx, fmt.Sprintf(
		`UPDATE users SET password_hash = %s, failed_logins = 0, lockout_level = 0, retry_after = 0, locked = 0 WHERE id = %s`,
		s.ph(1), s.ph(2)), passwordHash, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("user not found")
	}
	return nil
}

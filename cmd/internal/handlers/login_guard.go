package handlers

import (
	"time"

	"scutum/cmd/internal/store"
)

// Failed-login policy, per account (whatever IP the attempts come from):
// every loginFailuresPerBackoff failures (wrong password or wrong
// authenticator code) trigger a backoff, during which the account can't
// try again; the delay grows with each backoff, and when backoff has
// kicked in loginLockAfterBackoffs times without a successful login in
// between, the account is locked. Only an admin can unlock it, and
// unlocking sets a new password.
const (
	loginFailuresPerBackoff = 5
	loginLockAfterBackoffs  = 3
)

var loginBackoffDelays = []time.Duration{time.Minute, 5 * time.Minute}

// registerLoginFailure returns the state after one more failure, and
// whether this failure locked the account.
func registerLoginFailure(st store.LoginState, now time.Time) (store.LoginState, bool) {
	st.Failed++
	if st.Failed < loginFailuresPerBackoff {
		return st, false
	}
	st.Failed = 0
	st.Level++
	if st.Level >= loginLockAfterBackoffs {
		st.Locked = true
		st.RetryAfter = 0
		return st, true
	}
	delay := loginBackoffDelays[len(loginBackoffDelays)-1]
	if st.Level-1 < len(loginBackoffDelays) {
		delay = loginBackoffDelays[st.Level-1]
	}
	st.RetryAfter = now.Add(delay).Unix()
	return st, false
}

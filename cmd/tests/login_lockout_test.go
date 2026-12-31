package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
)

func TestLoginBackoffThenLock(t *testing.T) {
	ctx := context.Background()
	st, err := store.New(ctx, ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hash, _ := auth.HashPassword("Erin-Pass-2026-xyz!")
	if err := st.CreateUser(ctx, "u1", "erin", hash); err != nil {
		t.Fatal(err)
	}
	h := handlers.NewAuthHandler(st, []byte("test-secret-test-secret-test-secret"))
	login := func(password string) (int, string) {
		rec := httptest.NewRecorder()
		h.HandleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
			strings.NewReader(`{"username":"erin","password":"`+password+`"}`)))
		return rec.Code, rec.Body.String()
	}
	// Skip a backoff period without waiting.
	expireBackoff := func() {
		s, _ := st.GetLoginState(ctx, "u1")
		s.RetryAfter = 0
		st.SaveLoginState(ctx, "u1", s)
	}

	for round := 1; round <= 2; round++ {
		for i := 0; i < 5; i++ {
			if code, _ := login("wrong-password-1"); code != http.StatusUnauthorized {
				t.Fatalf("round %d failure %d: %d", round, i, code)
			}
		}
		// Backoff: even the right password has to wait.
		if code, body := login("Erin-Pass-2026-xyz!"); code != http.StatusTooManyRequests || !strings.Contains(body, "too_many_attempts") {
			t.Fatalf("round %d: expected backoff, got %d %s", round, code, body)
		}
		expireBackoff()
	}
	// Third round: locked.
	for i := 0; i < 4; i++ {
		login("wrong-password-1")
	}
	if code, body := login("wrong-password-1"); code != http.StatusForbidden || !strings.Contains(body, "account_locked") {
		t.Fatalf("expected lock, got %d %s", code, body)
	}
	if code, _ := login("Erin-Pass-2026-xyz!"); code != http.StatusForbidden {
		t.Fatalf("locked account logged in with the right password: %d", code)
	}

	// A password reset can't undo the lock.
	codes := []string{}
	for i := 0; i < 2; i++ {
		plain, hashed, _ := auth.GenerateRecoveryCode()
		codes = append(codes, plain)
		st.CreateRecoveryCodes(ctx, "u1", []string{hashed})
	}
	rec := httptest.NewRecorder()
	h.HandleForgotPassword(rec, httptest.NewRequest(http.MethodPost, "/api/auth/forgot-password",
		strings.NewReader(`{"username":"erin","new_password":"Erin-New-Pass-2026!","recovery_code":"`+codes[0]+`"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reset of a locked account: %d", rec.Code)
	}

	// An admin unlocks it with a generated password.
	uh := handlers.NewUserHandler(st)
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/users/u1/unlock", nil)
	req.SetPathValue("id", "u1")
	uh.HandleUnlock(rec, req)
	var unlocked struct {
		Password string `json:"password"`
	}
	json.Unmarshal(rec.Body.Bytes(), &unlocked)
	if rec.Code != http.StatusOK || unlocked.Password == "" {
		t.Fatalf("unlock: %d %s", rec.Code, rec.Body)
	}
	if code, _ := login("Erin-Pass-2026-xyz!"); code != http.StatusUnauthorized {
		t.Fatalf("old password still works after unlock: %d", code)
	}
	if code, body := login(unlocked.Password); code != http.StatusOK {
		t.Fatalf("new password: %d %s", code, body)
	}
	if s, _ := st.GetLoginState(ctx, "u1"); s != (store.LoginState{}) {
		t.Fatalf("state not cleared: %+v", s)
	}
}

// Password reset works only with a recovery code, and says the same for
// unknown accounts as for wrong codes.
func TestForgotPasswordRecoveryCodeOnly(t *testing.T) {
	ctx := context.Background()
	st, err := store.New(ctx, ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hash, _ := auth.HashPassword("Finn-Pass-2026-xyz!")
	st.CreateUser(ctx, "u2", "finn", hash)
	h := handlers.NewAuthHandler(st, []byte("test-secret-test-secret-test-secret"))
	reset := func(body string) (int, string) {
		rec := httptest.NewRecorder()
		h.HandleForgotPassword(rec, httptest.NewRequest(http.MethodPost, "/api/auth/forgot-password", strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	if code, _ := reset(`{"username":"finn","new_password":"Finn-New-Pass-2026!","totp_code":"123456"}`); code != http.StatusBadRequest {
		t.Fatalf("TOTP-only reset should be refused: %d", code)
	}
	_, unknown := reset(`{"username":"nobody","new_password":"Finn-New-Pass-2026!","recovery_code":"aaaa-bbbb-cccc-dddd"}`)
	_, wrong := reset(`{"username":"finn","new_password":"Finn-New-Pass-2026!","recovery_code":"aaaa-bbbb-cccc-dddd"}`)
	if unknown != wrong {
		t.Fatalf("unknown account and wrong code answer differently: %q vs %q", unknown, wrong)
	}
}

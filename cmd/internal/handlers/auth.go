package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/skip2/go-qrcode"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/webhooks"

	"github.com/google/uuid"
)

type authStore interface {
	CreateUser(ctx context.Context, id, username, passwordHash string) error
	UserByUsername(ctx context.Context, username string) (id, passwordHash string, err error)
	UpdateUserPassword(ctx context.Context, id, passwordHash string) error
	CreateAPIKey(ctx context.Context, id, userID, name, keyHash string, expiresAt *time.Time) error
	GetUserTOTP(ctx context.Context, userID string) (secret string, enabled bool, err error)
	SetUserTOTPSecret(ctx context.Context, userID, secret string) error
	SetUserTOTPEnabled(ctx context.Context, userID string, enabled bool) error
	CreateRecoveryCodes(ctx context.Context, userID string, codeHashes []string) error
	UseRecoveryCode(ctx context.Context, userID, codeHash string) error
	CountRemainingRecoveryCodes(ctx context.Context, userID string) (int, error)
	GetSystemSettings(ctx context.Context) (store.SystemSettings, error)
	UserActive(userID string) (bool, error)
	GetLoginState(ctx context.Context, userID string) (store.LoginState, error)
	SaveLoginState(ctx context.Context, userID string, st store.LoginState) error
}

type AuthHandler struct {
	store     authStore
	jwtSecret []byte
}

func NewAuthHandler(store authStore, jwtSecret []byte) *AuthHandler {
	return &AuthHandler{store: store, jwtSecret: jwtSecret}
}

type registerRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code,omitempty"`
}

type createKeyRequest struct {
	Name      string `json:"name"`
	ExpiresAt string `json:"expires_at"` // RFC3339, optional
}

func (h *AuthHandler) HandleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Username == "" || req.Password == "" {
		http.Error(w, "username and password are required", http.StatusBadRequest)
		return
	}
	if len(req.Password) < 12 {
		http.Error(w, "password must be at least 12 characters", http.StatusBadRequest)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("USER_REGISTER", r, "username", req.Username)

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		http.Error(w, "failed to hash password", http.StatusInternalServerError)
		return
	}

	id := uuid.New().String()
	if err := h.store.CreateUser(r.Context(), id, req.Username, hash); err != nil {
		http.Error(w, "username already exists", http.StatusConflict)
		return
	}
	emitUserCreated(id, req.Username, "register")

	// Generate recovery codes and store their hashes.
	plainCodes := make([]string, auth.RecoveryCodeCount)
	hashes := make([]string, auth.RecoveryCodeCount)
	for i := range plainCodes {
		plain, hashed, err := auth.GenerateRecoveryCode()
		if err != nil {
			http.Error(w, "failed to generate recovery codes", http.StatusInternalServerError)
			return
		}
		plainCodes[i] = plain
		hashes[i] = hashed
	}
	if err := h.store.CreateRecoveryCodes(r.Context(), id, hashes); err != nil {
		http.Error(w, "failed to store recovery codes", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":             id,
		"username":       req.Username,
		"recovery_codes": plainCodes,
	})
}

func (h *AuthHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Username == "" || req.Password == "" {
		http.Error(w, "username and password are required", http.StatusBadRequest)
		return
	}

	id, hash, err := h.store.UserByUsername(r.Context(), req.Username)
	if err != nil {
		base := NewBaseHandler(nil)
		base.Audit("LOGIN_FAILED", r, "username", req.Username, "reason", "user_not_found")
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	loginState, allowed := h.loginAllowed(w, r, id, req.Username)
	if !allowed {
		return
	}

	ok, err := auth.VerifyPassword(req.Password, hash)
	if err != nil || !ok {
		h.loginFailed(w, r, id, req.Username, "invalid_password", loginState)
		return
	}

	// A user disabled through SCIM keeps its password hash; refuse it here
	// (the auth middleware would reject its token anyway).
	if active, err := h.store.UserActive(id); err != nil || !active {
		base := NewBaseHandler(nil)
		base.Audit("LOGIN_FAILED", r, "username", req.Username, "reason", "account_disabled")
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	// Check TOTP if enabled for this user.
	totpSecret, totpEnabled, _ := h.store.GetUserTOTP(r.Context(), id)
	if totpEnabled {
		if req.TOTPCode == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":         "totp_required",
				"totp_required": true,
			})
			return
		}
		if !auth.VerifyTOTP(totpSecret, req.TOTPCode) {
			h.loginFailed(w, r, id, req.Username, "invalid_totp", loginState)
			return
		}
	}
	if loginState != (store.LoginState{}) {
		h.store.SaveLoginState(r.Context(), id, store.LoginState{}) //nolint:errcheck
	}

	settings, err := h.store.GetSystemSettings(r.Context())
	if err != nil {
		// Fall back to the documented defaults rather than blocking every
		// login because the settings row can't be read.
		settings = store.SystemSettings{AuthSessionTimeoutMin: 1440}
	}
	ttl := 24 * time.Hour
	if settings.AuthSessionTimeoutMin > 0 {
		ttl = time.Duration(settings.AuthSessionTimeoutMin) * time.Minute
	}

	// The cluster requires MFA and this user hasn't set it up: the session
	// can only set up MFA (enforced by the auth middleware), not use the
	// rest of the API. Enabling MFA returns a full session.
	mfaSetupRequired := settings.AuthRequireMFA && !totpEnabled
	var token string
	if mfaSetupRequired {
		token, err = auth.IssueScopedJWT(id, req.Username, h.jwtSecret, 30*time.Minute, auth.ScopeMFASetup)
	} else {
		token, err = auth.IssueJWT(id, req.Username, h.jwtSecret, ttl)
	}
	if err != nil {
		http.Error(w, "failed to issue token", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("LOGIN_SUCCESS", r, "actor", req.Username, "actor_id", id)

	resp := map[string]interface{}{"token": token}
	// Cluster policy requires MFA but this user hasn't set it up yet. They
	// authenticated correctly, so they get in, but only far enough to set
	// up MFA, rather than being locked out entirely, which would risk no
	// admin ever being able to log back in and turn the policy back off.
	if mfaSetupRequired {
		resp["mfa_setup_required"] = true
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// loginAllowed loads the account's failed-login state and answers the request
// itself (false) when the account is locked or in a backoff.
func (h *AuthHandler) loginAllowed(w http.ResponseWriter, r *http.Request, id, username string) (store.LoginState, bool) {
	loginState, err := h.store.GetLoginState(r.Context(), id)
	if err != nil {
		http.Error(w, "login unavailable", http.StatusInternalServerError)
		return loginState, false
	}
	if loginState.Locked {
		NewBaseHandler(nil).Audit("LOGIN_FAILED", r, "username", username, "reason", "account_locked")
		writeAuthError(w, http.StatusForbidden, "account_locked", "This account is locked after repeated failed logins. An administrator has to unlock it.")
		return loginState, false
	}
	if wait := loginState.RetryAfter - time.Now().Unix(); wait > 0 {
		NewBaseHandler(nil).Audit("LOGIN_FAILED", r, "username", username, "reason", "backoff")
		w.Header().Set("Retry-After", strconv.FormatInt(wait, 10))
		writeAuthError(w, http.StatusTooManyRequests, "too_many_attempts", fmt.Sprintf("Too many failed logins. Try again in %d seconds.", wait))
		return loginState, false
	}
	return loginState, true
}

// HandleSSOTOTP finishes an SSO login for a user with TOTP enabled: the SSO
// callback only hands out a short ScopeSSOTOTP session, which this exchanges
// for a full one given a valid authenticator code. Wrong codes count toward
// the account's backoff and lockout like on password login.
func (h *AuthHandler) HandleSSOTOTP(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok || claims.Scope != auth.ScopeSSOTOTP {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		http.Error(w, "code is required", http.StatusBadRequest)
		return
	}
	loginState, ok := h.loginAllowed(w, r, claims.UserID, claims.Username)
	if !ok {
		return
	}
	secret, enabled, err := h.store.GetUserTOTP(r.Context(), claims.UserID)
	if err != nil || !enabled {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !auth.VerifyTOTP(secret, req.Code) {
		h.loginFailed(w, r, claims.UserID, claims.Username, "invalid_totp", loginState)
		return
	}
	if loginState != (store.LoginState{}) {
		h.store.SaveLoginState(r.Context(), claims.UserID, store.LoginState{}) //nolint:errcheck
	}

	ttl := 24 * time.Hour
	if settings, err := h.store.GetSystemSettings(r.Context()); err == nil && settings.AuthSessionTimeoutMin > 0 {
		ttl = time.Duration(settings.AuthSessionTimeoutMin) * time.Minute
	}
	token, err := auth.IssueJWT(claims.UserID, claims.Username, h.jwtSecret, ttl)
	if err != nil {
		http.Error(w, "failed to issue token", http.StatusInternalServerError)
		return
	}
	NewBaseHandler(nil).Audit("LOGIN_SUCCESS", r, "actor", claims.Username, "actor_id", claims.UserID, "sso", "true", "mfa", "totp")
	emitWebhook(webhooks.EventSSOLogin, map[string]any{
		"user_id": claims.UserID, "username": claims.Username, "mfa": "totp",
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"token": token})
}

func (h *AuthHandler) HandleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var req createKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}

	var expiresAt *time.Time
	if req.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, req.ExpiresAt)
		if err != nil {
			http.Error(w, "invalid expires_at format, use RFC3339", http.StatusBadRequest)
			return
		}
		expiresAt = &t
	}

	rawKey, err := auth.GenerateAPIKey()
	if err != nil {
		http.Error(w, "failed to generate key", http.StatusInternalServerError)
		return
	}

	id := uuid.New().String()
	if err := h.store.CreateAPIKey(r.Context(), id, claims.UserID, req.Name,
		auth.HashAPIKey(rawKey), expiresAt); err != nil {
		http.Error(w, "failed to store key", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("API_KEY_CREATED", r,
		"actor_id", claims.UserID,
		"key_id", id,
		"key_name", req.Name)

	// Return the raw key once — it cannot be retrieved again
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"id":  id,
		"key": rawKey,
	})
}

// HandleMFAStatus returns whether TOTP is enabled for the current user.
func (h *AuthHandler) HandleMFAStatus(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	_, enabled, err := h.store.GetUserTOTP(r.Context(), claims.UserID)
	if err != nil {
		http.Error(w, "failed to get mfa status", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"enabled": enabled})
}

// HandleMFASetup generates a new TOTP secret and returns the secret and URI.
// The secret is stored but MFA is NOT yet enabled — the user must confirm with
// a valid code via HandleMFAEnable first.
func (h *AuthHandler) HandleMFASetup(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		http.Error(w, "failed to generate secret", http.StatusInternalServerError)
		return
	}

	if err := h.store.SetUserTOTPSecret(r.Context(), claims.UserID, secret); err != nil {
		http.Error(w, "failed to store secret", http.StatusInternalServerError)
		return
	}

	uri := auth.TOTPUri(secret, claims.Username, "Scutum")

	var pngBytes []byte
	pngBytes, err = qrcode.Encode(uri, qrcode.Medium, 256)
	if err != nil {
		http.Error(w, "Failed to generate QR code", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"secret":  secret,
		"uri":     uri,
		"qr_code": base64.StdEncoding.EncodeToString(pngBytes),
	})
}

// HandleMFAEnable verifies a TOTP code against the pending secret and enables MFA.
func (h *AuthHandler) HandleMFAEnable(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		http.Error(w, "code is required", http.StatusBadRequest)
		return
	}

	secret, _, err := h.store.GetUserTOTP(r.Context(), claims.UserID)
	if err != nil || secret == "" {
		http.Error(w, "no pending mfa setup — call /auth/mfa/setup first", http.StatusBadRequest)
		return
	}

	if !auth.VerifyTOTP(secret, req.Code) {
		http.Error(w, "invalid code", http.StatusUnprocessableEntity)
		return
	}

	if err := h.store.SetUserTOTPEnabled(r.Context(), claims.UserID, true); err != nil {
		http.Error(w, "failed to enable mfa", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("MFA_ENABLED", r, "actor_id", claims.UserID)

	resp := map[string]any{"enabled": true}
	// A setup-only session becomes a full one now that MFA is on: the user
	// just proved the second factor.
	if claims.Scope == auth.ScopeMFASetup {
		ttl := 24 * time.Hour
		if settings, err := h.store.GetSystemSettings(r.Context()); err == nil && settings.AuthSessionTimeoutMin > 0 {
			ttl = time.Duration(settings.AuthSessionTimeoutMin) * time.Minute
		}
		if token, err := auth.IssueJWT(claims.UserID, claims.Username, h.jwtSecret, ttl); err == nil {
			resp["token"] = token
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// HandleMFADisable verifies a TOTP code then disables MFA.
func (h *AuthHandler) HandleMFADisable(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		http.Error(w, "code is required", http.StatusBadRequest)
		return
	}

	secret, enabled, err := h.store.GetUserTOTP(r.Context(), claims.UserID)
	if err != nil {
		http.Error(w, "failed to get mfa status", http.StatusInternalServerError)
		return
	}
	if !enabled {
		http.Error(w, "mfa is not enabled", http.StatusBadRequest)
		return
	}

	if !auth.VerifyTOTP(secret, req.Code) {
		http.Error(w, "invalid code", http.StatusUnprocessableEntity)
		return
	}

	if err := h.store.SetUserTOTPEnabled(r.Context(), claims.UserID, false); err != nil {
		http.Error(w, "failed to disable mfa", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("MFA_DISABLED", r, "actor_id", claims.UserID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"enabled": false})
}

// HandleForgotPassword resets a user's password using either a recovery code or
// (if MFA is enabled) a valid TOTP code.
// POST /auth/forgot-password
// Body: { username, new_password, recovery_code? | totp_code? }
func (h *AuthHandler) HandleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username     string `json:"username"`
		NewPassword  string `json:"new_password"`
		RecoveryCode string `json:"recovery_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Username == "" || req.NewPassword == "" || req.RecoveryCode == "" {
		http.Error(w, "username, new_password and recovery_code are required", http.StatusBadRequest)
		return
	}
	if len(req.NewPassword) < 12 {
		http.Error(w, "password must be at least 12 characters", http.StatusBadRequest)
		return
	}

	// A recovery code (64 random bits, single use) is the only way to
	// reset a password without an admin. A 6-digit authenticator code is
	// not: it's guessable, and it's meant as a second factor next to the
	// password, not a replacement for it. Every failure gets the same
	// answer, so this can't be used to find out which accounts exist.
	fail := func(reason string) {
		base := NewBaseHandler(nil)
		base.Audit("PASSWORD_RESET_FAILED", r, "username", req.Username, "reason", reason)
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
	}
	userID, _, err := h.store.UserByUsername(r.Context(), req.Username)
	if err != nil {
		fail("unknown_user")
		return
	}
	// A locked account stays locked until an admin unlocks it: a reset
	// would otherwise undo the lock.
	if st, err := h.store.GetLoginState(r.Context(), userID); err != nil || st.Locked {
		fail("account_locked")
		return
	}
	if err := h.store.UseRecoveryCode(r.Context(), userID, auth.HashRecoveryCode(req.RecoveryCode)); err != nil {
		fail("invalid_recovery_code")
		return
	}

	newHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		http.Error(w, "failed to hash password", http.StatusInternalServerError)
		return
	}
	if err := h.store.UpdateUserPassword(r.Context(), userID, newHash); err != nil {
		http.Error(w, "failed to update password", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("PASSWORD_RESET", r, "username", req.Username)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"message": "password updated"})
}

// HandleRecoveryCodeStatus returns the number of unused recovery codes for the current user.
// GET /auth/recovery-codes
func (h *AuthHandler) HandleRecoveryCodeStatus(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	count, err := h.store.CountRemainingRecoveryCodes(r.Context(), claims.UserID)
	if err != nil {
		http.Error(w, "failed to count codes", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int{"remaining": count})
}

// HandleRegenerateRecoveryCodes generates a fresh set of recovery codes,
// invalidating all existing ones. Returns the new plaintext codes once.
// POST /auth/recovery-codes/regenerate
func (h *AuthHandler) HandleRegenerateRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	plainCodes := make([]string, auth.RecoveryCodeCount)
	hashes := make([]string, auth.RecoveryCodeCount)
	for i := range plainCodes {
		plain, hashed, err := auth.GenerateRecoveryCode()
		if err != nil {
			http.Error(w, "failed to generate recovery codes", http.StatusInternalServerError)
			return
		}
		plainCodes[i] = plain
		hashes[i] = hashed
	}
	if err := h.store.CreateRecoveryCodes(r.Context(), claims.UserID, hashes); err != nil {
		http.Error(w, "failed to store recovery codes", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("RECOVERY_CODES_REGENERATED", r, "user_id", claims.UserID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"recovery_codes": plainCodes})
}

// loginFailed records a failed password or authenticator code for an
// account and answers the client; see login_guard.go for the policy.
func (h *AuthHandler) loginFailed(w http.ResponseWriter, r *http.Request, userID, username, reason string, st store.LoginState) {
	base := NewBaseHandler(nil)
	base.Audit("LOGIN_FAILED", r, "username", username, "reason", reason)
	next, lockedNow := registerLoginFailure(st, time.Now())
	if err := h.store.SaveLoginState(r.Context(), userID, next); err != nil && handlerLogger != nil {
		handlerLogger.Error("saving failed-login state failed", "user_id", userID, "error", err)
	}
	if lockedNow {
		base.Audit("ACCOUNT_LOCKED", r, "username", username, "actor_id", userID)
		writeAuthError(w, http.StatusForbidden, "account_locked", "This account is locked after repeated failed logins. An administrator has to unlock it.")
		return
	}
	http.Error(w, "invalid credentials", http.StatusUnauthorized)
}

func writeAuthError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "message": message})
}

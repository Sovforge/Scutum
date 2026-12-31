package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/store"
)

// KMS recovery mode.
//
// Scutum was set up with the local KMS, but its key file is gone, so nothing
// in the database can be decrypted. Instead of generating a new key (which
// would make all of it unreadable for good), the server serves only the web
// UI's recovery page and the endpoints below until the key is restored.
//
// Restoring takes several people: each key holder (permission
// recovery:holder) signs in on the recovery page and submits their own
// recovery share. Once enough different holders have submitted shares to
// meet the threshold, the key is rebuilt and checked by decrypting this
// installation's data, then written back and the server restarts normally.

const recoverySubmissionTTL = time.Hour

type keySubmission struct {
	userID   string
	username string
	password string // only kept when the database can't be read yet (encrypted SQLite)
	share    kms.Share
	at       time.Time
}

type kmsRecovery struct {
	secretsDir string
	keyFile    string
	info       kms.RecoveryInfo
	infoKnown  bool

	// authStore reads users while the key is missing; nil when the database
	// itself is encrypted with a key sealed by the missing KMS key, in which
	// case holders are checked once the key has been rebuilt.
	authStore *store.Store

	mu          sync.Mutex
	submissions map[string]keySubmission // by user (username when deferred)
	restored    bool
}

// restartProcess re-executes the server once the key is restored. Tests
// replace it.
var restartProcess = func() {
	exe, err := os.Executable()
	if err != nil {
		logger.Fatal("restart after key recovery failed; restart Scutum manually", "error", err)
	}
	logger.Info("key restored; restarting")
	if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
		logger.Fatal("restart after key recovery failed; restart Scutum manually", "error", err)
	}
}

func newKMSRecovery(ctx context.Context, secretsDir string) *kmsRecovery {
	cfg, _ := kms.LoadConfig(filepath.Join(secretsDir, "kms.toml"))
	keyFile := cfg.Local.KeyFile
	if keyFile == "" {
		keyFile = "/run/secrets/master.key"
	}
	rec := &kmsRecovery{secretsDir: secretsDir, keyFile: keyFile, submissions: map[string]keySubmission{}}
	rec.info, rec.infoKnown = kms.ReadRecoveryInfo(filepath.Dir(keyFile))
	if st, err := openStoreForRecovery(ctx, secretsDir); err == nil {
		rec.authStore = st
	} else {
		logger.Warn("KMS recovery: the database can't be read without the key; key holders are checked once the key is rebuilt", "reason", err)
	}
	return rec
}

func runKMSRecoveryMode(ctx context.Context, secretsDir string) {
	rec := newKMSRecovery(ctx, secretsDir)
	if rec.authStore != nil {
		defer rec.authStore.Close()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"status": "kms_recovery"})
	})
	mux.HandleFunc("GET /api/setup/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"complete": true, "kms_recovery_required": true})
	})
	mux.HandleFunc("GET /api/recovery/key-status", rec.handleStatus)
	mux.HandleFunc("POST /api/recovery/key-share", rec.handleSubmit)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"error": "kms_recovery_required"})
	})
	mux.Handle("/", frontendHandler())

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if !strings.HasPrefix(port, ":") {
		port = ":" + port
	}
	srv := &http.Server{Addr: port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	certFile, keyFileTLS := os.Getenv("CERT_FILE"), os.Getenv("KEY_FILE")
	if certFile == "" {
		certFile = filepath.Join(secretsDir, "server.crt")
	}
	if keyFileTLS == "" {
		keyFileTLS = filepath.Join(secretsDir, "server.key")
	}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	logger.Warn("serving the KMS recovery page only; key holders must restore the key", "addr", port)
	var err error
	if _, e1 := os.Stat(certFile); e1 == nil {
		if _, e2 := os.Stat(keyFileTLS); e2 == nil {
			srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			err = srv.ListenAndServeTLS(certFile, keyFileTLS)
		} else {
			err = srv.ListenAndServe()
		}
	} else {
		err = srv.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Fatal("recovery server failed", "error", err)
	}
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// threshold is how many different holders are needed; 0 when unknown
// (installs set up before it was recorded: rebuilding is then tried from
// two shares on).
func (rec *kmsRecovery) threshold() int {
	if rec.infoKnown {
		return rec.info.Threshold
	}
	return 0
}

func (rec *kmsRecovery) pruneLocked() {
	for k, s := range rec.submissions {
		if time.Since(s.at) > recoverySubmissionTTL {
			delete(rec.submissions, k)
		}
	}
}

func (rec *kmsRecovery) statusLocked() map[string]any {
	rec.pruneLocked()
	holders := make([]string, 0, len(rec.submissions))
	for _, s := range rec.submissions {
		holders = append(holders, s.username)
	}
	sort.Strings(holders)
	return map[string]any{
		"kms_recovery_required": !rec.restored,
		"threshold":             rec.threshold(),
		"submitted":             len(holders),
		"holders":               holders,
		"deferred_auth":         rec.authStore == nil,
		"restored":              rec.restored,
	}
}

func (rec *kmsRecovery) handleStatus(w http.ResponseWriter, r *http.Request) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	writeJSONResp(w, http.StatusOK, rec.statusLocked())
}

type keyShareRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code,omitempty"`
	Share    string `json:"share"`
}

func (rec *kmsRecovery) handleSubmit(w http.ResponseWriter, r *http.Request) {
	var req keyShareRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.Username == "" || req.Password == "" || req.Share == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"error": "username, password and share are required"})
		return
	}
	share, err := kms.ParseShare(strings.TrimSpace(req.Share))
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"error": "that is not a valid recovery share"})
		return
	}

	// One request at a time keeps password guessing slow, and the
	// submissions consistent.
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.restored {
		writeJSONResp(w, http.StatusConflict, map[string]any{"error": "the key has already been restored; the server is restarting"})
		return
	}
	rec.pruneLocked()

	sub := keySubmission{username: req.Username, share: share, at: time.Now()}
	if rec.authStore != nil {
		userID, err := checkKeyHolder(r.Context(), rec.authStore, req.Username, req.Password, req.TOTPCode, true)
		if err != nil {
			time.Sleep(time.Second)
			recoveryAudit("KMS_RECOVERY_SHARE_REJECTED", req.Username, r, err.Error())
			status := http.StatusUnauthorized
			if errors.Is(err, errTOTPRequired) {
				writeJSONResp(w, status, map[string]any{"error": "totp_required", "totp_required": true})
				return
			}
			if errors.Is(err, errNotKeyHolder) {
				status = http.StatusForbidden
			}
			writeJSONResp(w, status, map[string]any{"error": err.Error()})
			return
		}
		sub.userID = userID
	} else {
		sub.userID = req.Username
		sub.password = req.Password
	}

	if _, dup := rec.submissions[sub.userID]; dup {
		writeJSONResp(w, http.StatusConflict, map[string]any{"error": "you have already submitted a share; another key holder has to submit the next one"})
		return
	}
	for _, s := range rec.submissions {
		if s.share.X == share.X {
			writeJSONResp(w, http.StatusConflict, map[string]any{"error": "this share has already been submitted by another key holder"})
			return
		}
	}
	rec.submissions[sub.userID] = sub
	recoveryAudit("KMS_RECOVERY_SHARE_SUBMITTED", req.Username, r, "")

	n := len(rec.submissions)
	t := rec.threshold()
	if (t > 0 && n < t) || n < 2 {
		writeJSONResp(w, http.StatusAccepted, rec.statusLocked())
		return
	}

	if err := rec.tryRestoreLocked(r.Context()); err != nil {
		if t > 0 {
			// Enough shares, and still no key: at least one is wrong.
			// Start over rather than keep a bad share around.
			rec.submissions = map[string]keySubmission{}
			recoveryAudit("KMS_RECOVERY_FAILED", req.Username, r, err.Error())
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]any{"error": "the submitted shares don't rebuild this installation's key (a share is wrong, or belongs to another installation); every key holder has to submit again", "detail": err.Error()})
			return
		}
		// Threshold unknown: probably just not enough shares yet.
		writeJSONResp(w, http.StatusAccepted, rec.statusLocked())
		return
	}
	writeJSONResp(w, http.StatusOK, rec.statusLocked())
}

// tryRestoreLocked rebuilds the key from the submitted shares, proves it
// decrypts this installation's data, checks the holders (now, if the
// database couldn't be read before), writes the key file and restarts.
func (rec *kmsRecovery) tryRestoreLocked(ctx context.Context) error {
	shares := make([]kms.Share, 0, len(rec.submissions))
	holders := make([]string, 0, len(rec.submissions))
	for _, s := range rec.submissions {
		shares = append(shares, s.share)
		holders = append(holders, s.username)
	}
	key, err := kms.ReconstructMasterKey(shares)
	if err != nil {
		return err
	}
	provider, err := kms.NewLocalKeyProviderFromKey(key, rec.keyFile)
	for i := range key {
		key[i] = 0
	}
	if err != nil {
		return err
	}
	st, err := openStoreWithKey(ctx, provider, rec.secretsDir)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := verifyDecrypts(ctx, st); err != nil {
		return err
	}
	if rec.authStore == nil {
		// Deferred check, now that the database is readable. The TOTP
		// codes from submission time have expired, so this is password
		// and permission only.
		for _, s := range rec.submissions {
			if _, err := checkKeyHolder(ctx, st, s.username, s.password, "", false); err != nil {
				rec.submissions = map[string]keySubmission{}
				return fmt.Errorf("%s: %w", s.username, err)
			}
		}
	}
	if err := provider.SaveMasterKey(); err != nil {
		return fmt.Errorf("write %s: %w", rec.keyFile, err)
	}
	rec.restored = true
	sort.Strings(holders)
	logger.Audit("KMS_KEY_RESTORED", "holders", strings.Join(holders, ","), "key_file", rec.keyFile)
	for k, s := range rec.submissions {
		s.password = ""
		rec.submissions[k] = s
	}

	go func() {
		time.Sleep(2 * time.Second)
		restartProcess()
	}()
	return nil
}

var (
	errTOTPRequired = errors.New("totp_required")
	errNotKeyHolder = errors.New("this user is not a key holder (permission recovery:holder)")
)

// checkKeyHolder authenticates username/password (and TOTP when enabled and
// checkTOTP is set) against st and requires the recovery:holder permission.
func checkKeyHolder(ctx context.Context, st *store.Store, username, password, totpCode string, checkTOTP bool) (string, error) {
	id, hash, err := st.UserByUsername(ctx, username)
	if err != nil {
		return "", errors.New("invalid credentials")
	}
	if ok, err := auth.VerifyPassword(password, hash); err != nil || !ok {
		return "", errors.New("invalid credentials")
	}
	if active, err := st.UserActive(id); err != nil || !active {
		return "", errors.New("invalid credentials")
	}
	if checkTOTP {
		if secret, enabled, _ := st.GetUserTOTP(ctx, id); enabled {
			if totpCode == "" {
				return "", errTOTPRequired
			}
			if !auth.VerifyTOTP(secret, totpCode) {
				return "", errors.New("invalid credentials")
			}
		}
	}
	if ok, err := st.UserHasPermission(id, "recovery", "holder"); err != nil || !ok {
		return "", errNotKeyHolder
	}
	return id, nil
}

func recoveryAudit(action, username string, r *http.Request, reason string) {
	args := []any{"actor", username, "client_ip", r.RemoteAddr}
	if reason != "" {
		args = append(args, "reason", reason)
	}
	logger.Audit(action, args...)
}

// openStoreForRecovery opens the database to check key holders while the
// KMS key is missing. Users aren't sealed with the KMS, but an encrypted
// SQLite file is (its db.key is), so that case can't be opened yet.
func openStoreForRecovery(ctx context.Context, secretsDir string) (*store.Store, error) {
	placeholder := make([]byte, 32)
	if _, err := rand.Read(placeholder); err != nil {
		return nil, err
	}
	// A random key: it can't decrypt anything, and has no file to save to.
	provider, err := kms.NewLocalKeyProviderFromKey(placeholder, "")
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(secretsDir, store.DBKeyFile)); err == nil {
		return nil, errors.New("the database is encrypted with a key sealed by the missing KMS key")
	}
	st, err := openStoreWithKey(ctx, provider, secretsDir)
	if err != nil {
		return nil, err
	}
	if err := st.Seed(ctx); err != nil { // the recovery:holder permission
		st.Close()
		return nil, err
	}
	return st, nil
}

// openStoreWithKey opens the database the server uses with provider.
// Nothing is converted or restored on the way.
func openStoreWithKey(ctx context.Context, provider kms.Provider, secretsDir string) (*store.Store, error) {
	dbURL := os.Getenv("DATABASE_URL")
	var cfg interface{}
	sqlitePath := ""
	switch {
	case dbURL == "":
		sqlitePath = filepath.Join(getDataDir(), "scutum.db")
	case strings.HasPrefix(dbURL, "postgres://") || strings.HasPrefix(dbURL, "postgresql://"):
		cfg = store.Config{Driver: store.DriverPostgres, DSN: dbURL}
	case strings.HasPrefix(dbURL, "mysql://"):
		cfg = store.Config{Driver: store.DriverMySQL, DSN: strings.TrimPrefix(dbURL, "mysql://")}
	case !strings.HasPrefix(dbURL, "file:") && !strings.Contains(dbURL, "://"):
		sqlitePath = dbURL
	default:
		cfg = dbURL
	}
	if sqlitePath != "" {
		if _, err := os.Stat(sqlitePath); err != nil {
			return nil, fmt.Errorf("database %s: %w", sqlitePath, err)
		}
		// enable=false: never convert. With an existing db.key this unseals
		// it, which is itself a check of the KMS key.
		setup, err := store.PrepareSQLiteEncryption(ctx, provider, sqlitePath, filepath.Join(secretsDir, store.DBKeyFile), false)
		if err != nil {
			return nil, err
		}
		cfg = store.Config{Driver: store.DriverSQLite, DSN: sqlitePath, EncryptionKey: setup.Key}
	}
	return store.New(ctx, cfg, provider)
}

// verifyDecrypts decrypts secrets every installation has.
func verifyDecrypts(ctx context.Context, st *store.Store) error {
	checked := 0
	for _, name := range []string{"jwt_secret", "sync_hmac_key", "wg0_config", "hub_hmac_key"} {
		_, err := st.GetSecret(ctx, name)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", name, err)
		}
		checked++
	}
	if checked == 0 {
		return errors.New("found no encrypted secrets to check the key against")
	}
	return nil
}

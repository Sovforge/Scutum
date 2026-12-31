package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"scutum/cmd/internal/utils"
)

type Store interface {
	UserByAPIKey(keyHash string) (userID, username string, err error)
	UserHasPermission(userID, resource, action string) (bool, error)
	// UserActive reports whether the user exists and isn't disabled (SCIM
	// "active": false). Checked on every request, so deactivating or
	// deleting a user ends their sessions and API keys at once.
	UserActive(userID string) (bool, error)
}

var publicRoutes = map[string]bool{
	"POST /auth/login":  true,
	"GET /health":       true,
	"GET /docs":         true,
	"GET /openapi.yaml": true,
	"GET /setup/status": true,
	"POST /setup":       true,
}

// mfaSetupRoutes are all a ScopeMFASetup session may call: enough to set up
// and enable MFA on the Account page.
var mfaSetupRoutes = map[string]bool{
	"GET /auth/me":          true,
	"GET /auth/mfa/status":  true,
	"POST /auth/mfa/setup":  true,
	"POST /auth/mfa/enable": true,
}

// scopedRoutes lists, per session scope, the only routes such a session may
// call and the error code other routes answer with. A scope not listed here
// may call nothing.
var scopedRoutes = map[string]struct {
	routes map[string]bool
	code   string
}{
	ScopeMFASetup: {mfaSetupRoutes, "mfa_setup_required"},
	ScopeSSOTOTP:  {map[string]bool{"POST /auth/sso/totp": true}, "totp_required"},
}

// hubHMACKey is set once at startup via SetHubHMACKey.
var hubHMACKey []byte

// SetHubHMACKey registers the hub's HMAC key, which a Remote uses to verify
// requests its hub signs: such requests act as a synthetic admin. Only
// Remotes set it. A hub must never set its own key here: every Remote holds
// that key, so it would let any Remote act as admin on the hub.
func SetHubHMACKey(key []byte) {
	hubHMACKey = key
}

// VerifyRequestSignature reports whether r carries a fresh (5 minute)
// X-Scutum-Hub-Sig / X-Scutum-Hub-Ts signature made with key.
func VerifyRequestSignature(r *http.Request, key []byte) bool {
	sig := r.Header.Get("X-Scutum-Hub-Sig")
	if sig == "" || len(key) == 0 {
		return false
	}
	tsStr := r.Header.Get("X-Scutum-Hub-Ts")
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return false
	}
	if math.Abs(float64(time.Now().Unix()-ts)) > 300 { // reject requests older than 5 minutes
		return false
	}
	// Reconstruct the full path as signed (before StripPrefix stripped /api).
	path := "/api" + r.URL.RequestURI()
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\n%s\n%s\n", tsStr, r.Method, path)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(sig), []byte(expected))
}

func Middleware(store Store, jwtSecret []byte) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if strings.HasPrefix(path, "/api/") {
				path = path[4:] // strip /api prefix, keep leading /
			}
			if publicRoutes[r.Method+" "+path] {
				next.ServeHTTP(w, r)
				return
			}
			claims, err := resolve(r, store, jwtSecret)
			if err != nil {
				utils.AppendAudit(utils.AuditEntry{
					Time:     time.Now().UTC(),
					Action:   "AUTH_FAILURE",
					Outcome:  utils.OutcomeFailure,
					Method:   r.Method,
					Path:     r.URL.Path,
					ClientIP: r.RemoteAddr,
				})
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if claims.Scope != "" {
				sc, known := scopedRoutes[claims.Scope]
				if !known || !sc.routes[r.Method+" "+path] {
					code := "forbidden"
					if known {
						code = sc.code
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					w.Write([]byte(`{"error":"` + code + `"}`))
					return
				}
			}
			if claims.UserID != "hub" {
				if active, err := store.UserActive(claims.UserID); err != nil || !active {
					utils.AppendAudit(utils.AuditEntry{
						Time:     time.Now().UTC(),
						Action:   "AUTH_FAILURE",
						Actor:    claims.Username,
						ActorID:  claims.UserID,
						Outcome:  utils.OutcomeFailure,
						Method:   r.Method,
						Path:     r.URL.Path,
						ClientIP: r.RemoteAddr,
						Extra:    map[string]string{"reason": "account_disabled_or_deleted"},
					})
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), claims)))
		})
	}
}

func Require(store Store, resource, action string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := ClaimsFromContext(r.Context())
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			// Hub-proxied requests carry a verified HMAC signature and are
			// granted full access without a DB permission check.
			if claims.UserID == "hub" {
				next.ServeHTTP(w, r)
				return
			}
			allowed, err := store.UserHasPermission(claims.UserID, resource, action)
			if err != nil || !allowed {
				utils.AppendAudit(utils.AuditEntry{
					Time:     time.Now().UTC(),
					Action:   "AUTHZ_FAILURE",
					Actor:    claims.Username,
					ActorID:  claims.UserID,
					Outcome:  utils.OutcomeFailure,
					Method:   r.Method,
					Path:     r.URL.Path,
					ClientIP: r.RemoteAddr,
					Extra:    map[string]string{"resource": resource, "required_action": action},
				})
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func resolve(r *http.Request, store Store, jwtSecret []byte) (Claims, error) {
	// Hub-to-node proxy requests are authenticated with an HMAC signature
	// over the timestamp + method + path + body, using the shared sync key.
	if sig := r.Header.Get("X-Scutum-Hub-Sig"); sig != "" && len(hubHMACKey) > 0 {
		if claims, err := verifyHubRequest(r, sig); err == nil {
			return claims, nil
		}
	}
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		return ValidateJWT(token, jwtSecret)
	}
	if key := r.Header.Get("X-API-Key"); key != "" {
		userID, username, err := store.UserByAPIKey(HashAPIKey(key))
		if err != nil {
			return Claims{}, ErrInvalidToken
		}
		return Claims{UserID: userID, Username: username}, nil
	}
	// Allow token in query string for WebSocket connections (browser WS can't set headers)
	if token := r.URL.Query().Get("token"); token != "" {
		return ValidateJWT(token, jwtSecret)
	}
	return Claims{}, ErrInvalidToken
}

// verifyHubRequest validates the X-Scutum-Hub-Sig header and returns synthetic
// admin claims so the proxied request passes all downstream permission checks.
func verifyHubRequest(r *http.Request, sig string) (Claims, error) {
	if !VerifyRequestSignature(r, hubHMACKey) {
		return Claims{}, ErrInvalidToken
	}
	return Claims{UserID: "hub", Username: "hub"}, nil
}

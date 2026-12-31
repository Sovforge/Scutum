package handlers

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/webhooks"
)

type ssoStore interface {
	UserByID(ctx context.Context, id string) (username string, err error)
	UserByEmail(ctx context.Context, email string) (id, username string, err error)
	UserByUsername(ctx context.Context, username string) (id, passwordHash string, err error)
	UserBySSOIdentity(ctx context.Context, provider, subject string) (userID string, err error)
	CreateUserWithEmail(ctx context.Context, id, username, email string) error
	UpsertSSOIdentity(ctx context.Context, id, userID, provider, subject, email string) error
	GetSystemSettings(ctx context.Context) (store.SystemSettings, error)
	GetLoginState(ctx context.Context, userID string) (store.LoginState, error)
	UserActive(userID string) (bool, error)
	GetUserTOTP(ctx context.Context, userID string) (secret string, enabled bool, err error)
}

type SSOHandler struct {
	store     ssoStore
	jwtSecret []byte

	mu        sync.Mutex
	states    map[string]stateEntry
	providers []ssoProvider
}

type stateEntry struct {
	provider string
	expiry   time.Time
}

type ssoProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Icon string `json:"icon"`
}

// ssoIdentity is what a provider tells us about the person signing in.
// EmailVerified is only true when the provider vouches that the person
// controls Email; only then may the identity be linked to an existing
// local account with that email.
type ssoIdentity struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// ssoStateCookie binds the OAuth state to the browser that started the
// login, so a callback URL carrying someone else's code and state (login
// CSRF) is rejected.
const ssoStateCookie = "scutum_sso_state"

func NewSSOHandler(store ssoStore, jwtSecret []byte) *SSOHandler {
	h := &SSOHandler{
		store:     store,
		jwtSecret: jwtSecret,
		states:    make(map[string]stateEntry),
	}
	h.providers = buildProviders()
	return h
}

func buildProviders() []ssoProvider {
	var out []ssoProvider
	if os.Getenv("SSO_MICROSOFT_CLIENT_ID") != "" && os.Getenv("SSO_MICROSOFT_CLIENT_SECRET") != "" {
		out = append(out, ssoProvider{ID: "microsoft", Name: "Microsoft", Icon: "microsoft"})
	}
	if os.Getenv("SSO_GITHUB_CLIENT_ID") != "" && os.Getenv("SSO_GITHUB_CLIENT_SECRET") != "" {
		out = append(out, ssoProvider{ID: "github", Name: "GitHub", Icon: "github"})
	}
	if os.Getenv("SSO_AUTHENTIK_CLIENT_ID") != "" && os.Getenv("SSO_AUTHENTIK_CLIENT_SECRET") != "" {
		out = append(out, ssoProvider{ID: "authentik", Name: "Authentik", Icon: "authentik"})
	}
	if os.Getenv("SSO_KEYCLOAK_CLIENT_ID") != "" && os.Getenv("SSO_KEYCLOAK_CLIENT_SECRET") != "" {
		out = append(out, ssoProvider{ID: "keycloak", Name: "Keycloak", Icon: "keycloak"})
	}
	if os.Getenv("SSO_OIDC_CLIENT_ID") != "" && os.Getenv("SSO_OIDC_CLIENT_SECRET") != "" {
		name := os.Getenv("SSO_OIDC_NAME")
		if name == "" {
			name = "OIDC"
		}
		out = append(out, ssoProvider{ID: "oidc", Name: name, Icon: "oidc"})
	}
	return out
}

func (h *SSOHandler) configured(provider string) bool {
	for _, p := range h.providers {
		if p.ID == provider {
			return true
		}
	}
	return false
}

func (h *SSOHandler) HandleProviders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.providers == nil {
		json.NewEncoder(w).Encode([]ssoProvider{})
		return
	}
	json.NewEncoder(w).Encode(h.providers)
}

func (h *SSOHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	if !h.configured(provider) {
		http.Error(w, "unknown provider", http.StatusBadRequest)
		return
	}
	cfg, err := h.oauth2Config(r.Context(), provider, r)
	if err != nil {
		h.fail(w, r, provider, "provider_unavailable", err)
		return
	}

	state := h.newState(provider)
	http.SetCookie(w, &http.Cookie{
		Name:     ssoStateCookie,
		Value:    state,
		Path:     "/api/auth/sso/",
		MaxAge:   int((10 * time.Minute).Seconds()),
		HttpOnly: true,
		Secure:   strings.HasPrefix(redirectBase(r), "https://"),
		// Lax, not Strict: the callback is a top-level redirect from the
		// provider's site, which Strict would strip the cookie from.
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, cfg.AuthCodeURL(state, oauth2.AccessTypeOnline), http.StatusFound)
}

func (h *SSOHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	provider := r.PathValue("provider")
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")

	cookie, cookieErr := r.Cookie(ssoStateCookie)
	http.SetCookie(w, &http.Cookie{Name: ssoStateCookie, Value: "", Path: "/api/auth/sso/", MaxAge: -1, HttpOnly: true})

	if !h.validateState(state, provider) || cookieErr != nil ||
		subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		h.fail(w, r, provider, "invalid_state", errors.New("state missing, expired or not issued to this browser"))
		return
	}

	// The user declined, or the provider refused, at the consent screen.
	if e := r.URL.Query().Get("error"); e != "" {
		code := "provider_error"
		if e == "access_denied" {
			code = "access_denied"
		}
		h.fail(w, r, provider, code, fmt.Errorf("provider returned error %q", e))
		return
	}

	cfg, err := h.oauth2Config(r.Context(), provider, r)
	if err != nil {
		h.fail(w, r, provider, "provider_unavailable", err)
		return
	}

	token, err := cfg.Exchange(r.Context(), code)
	if err != nil {
		h.fail(w, r, provider, "exchange_failed", err)
		return
	}

	id, err := h.userInfo(r.Context(), provider, cfg, token)
	if err != nil {
		h.fail(w, r, provider, "userinfo_failed", err)
		return
	}

	userID, username, err := h.resolveUser(r.Context(), provider, id)
	if err != nil {
		h.fail(w, r, provider, "account_failed", err)
		return
	}
	if st, err := h.store.GetLoginState(r.Context(), userID); err != nil || st.Locked {
		h.fail(w, r, provider, "account_locked", fmt.Errorf("account %s is locked", username))
		return
	}
	// A user disabled through SCIM is refused here too, as on password login
	// (the auth middleware would reject its token anyway).
	if active, err := h.store.UserActive(userID); err != nil || !active {
		h.fail(w, r, provider, "account_disabled", fmt.Errorf("account %s is disabled", username))
		return
	}

	// The same MFA rules as password login apply: a user with TOTP enabled
	// still has to enter a code, and when the cluster requires MFA a user
	// without it only gets a session that can set it up.
	_, totpEnabled, err := h.store.GetUserTOTP(r.Context(), userID)
	if err != nil {
		h.fail(w, r, provider, "account_failed", err)
		return
	}
	if totpEnabled {
		pending, err := auth.IssueScopedJWT(userID, username, h.jwtSecret, 5*time.Minute, auth.ScopeSSOTOTP)
		if err != nil {
			h.fail(w, r, provider, "token_failed", err)
			return
		}
		NewBaseHandler(nil).Audit("SSO_TOTP_REQUIRED", r, "actor", username, "actor_id", userID, "sso_provider", provider)
		http.Redirect(w, r, "/login#sso-totp="+pending, http.StatusFound)
		return
	}

	settings, err := h.store.GetSystemSettings(r.Context())
	if err != nil {
		settings = store.SystemSettings{AuthSessionTimeoutMin: 1440}
	}
	ttl := 24 * time.Hour
	if settings.AuthSessionTimeoutMin > 0 {
		ttl = time.Duration(settings.AuthSessionTimeoutMin) * time.Minute
	}

	var jwt string
	mfaSetup := settings.AuthRequireMFA
	if mfaSetup {
		jwt, err = auth.IssueScopedJWT(userID, username, h.jwtSecret, 30*time.Minute, auth.ScopeMFASetup)
	} else {
		jwt, err = auth.IssueJWT(userID, username, h.jwtSecret, ttl)
	}
	if err != nil {
		h.fail(w, r, provider, "token_failed", err)
		return
	}
	NewBaseHandler(nil).Audit("LOGIN_SUCCESS", r, "actor", username, "actor_id", userID, "sso_provider", provider)
	emitWebhook(webhooks.EventSSOLogin, map[string]any{
		"user_id": userID, "username": username, "provider": provider,
	})

	// /login is where the hash gets consumed (see Login.tsx's sso-token
	// handling) — not "/", which is a public marketing page in this
	// frontend, not a protected dashboard.
	target := "/login#sso-token=" + jwt
	if mfaSetup {
		target += "&mfa-setup=1"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// fail records a failed SSO login and sends the browser back to the login
// page with a short reason code the page turns into a message. The detailed
// error only goes to the audit log.
func (h *SSOHandler) fail(w http.ResponseWriter, r *http.Request, provider, code string, err error) {
	NewBaseHandler(nil).Audit("LOGIN_FAILED", r, "sso_provider", provider, "reason", code, "error", err.Error())
	http.Redirect(w, r, "/login#sso-error="+url.QueryEscape(code), http.StatusFound)
}

func (h *SSOHandler) resolveUser(ctx context.Context, provider string, id ssoIdentity) (userID, username string, err error) {
	userID, lookupErr := h.store.UserBySSOIdentity(ctx, provider, id.Subject)
	if lookupErr == nil {
		username, err = h.store.UserByID(ctx, userID)
		return
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		err = lookupErr
		return
	}

	// Link to an existing local account only when the provider has verified
	// the email. Otherwise anyone who can put an admin's address on their
	// GitHub/IdP profile would be signed in as that admin.
	email := ""
	if id.EmailVerified {
		email = strings.TrimSpace(id.Email)
	}
	if email != "" {
		var existingID string
		existingID, username, lookupErr = h.store.UserByEmail(ctx, email)
		if lookupErr == nil {
			userID = existingID
			err = h.store.UpsertSSOIdentity(ctx, uuid.New().String(), userID, provider, id.Subject, email)
			return
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			err = lookupErr
			return
		}
	}

	userID = uuid.New().String()
	username, err = h.freeUsername(ctx, usernameFromNameEmail(id.Name, id.Email, provider, id.Subject))
	if err != nil {
		return
	}
	if err = h.store.CreateUserWithEmail(ctx, userID, username, email); err != nil {
		return
	}
	emitUserCreated(userID, username, "sso")
	err = h.store.UpsertSSOIdentity(ctx, uuid.New().String(), userID, provider, id.Subject, email)
	return
}

// freeUsername returns base, or base with a numeric suffix, whichever is
// not taken yet. Two people called "Alex" both get an account.
func (h *SSOHandler) freeUsername(ctx context.Context, base string) (string, error) {
	for i := 1; i <= 100; i++ {
		candidate := base
		if i > 1 {
			candidate = fmt.Sprintf("%s-%d", base, i)
		}
		_, _, err := h.store.UserByUsername(ctx, candidate)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free username for %q", base)
}

func usernameFromNameEmail(name, email, provider, subject string) string {
	if name != "" {
		return sanitizeUsername(name)
	}
	if email != "" {
		if at := strings.IndexByte(email, '@'); at > 0 {
			return sanitizeUsername(email[:at])
		}
		return sanitizeUsername(email)
	}
	l := len(subject)
	if l > 8 {
		l = 8
	}
	return provider + "_" + subject[:l]
}

func sanitizeUsername(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return "sso_user"
	}
	return string(out)
}

func (h *SSOHandler) userInfo(ctx context.Context, provider string, cfg *oauth2.Config, token *oauth2.Token) (ssoIdentity, error) {
	if provider == "github" {
		return h.githubUserInfo(ctx, cfg, token)
	}
	return h.oidcUserInfo(ctx, provider, cfg, token)
}

// githubURLs returns the web base (for OAuth) and the REST API base.
// SSO_GITHUB_URL points at a GitHub Enterprise Server instance; it
// defaults to github.com.
func githubURLs() (web, api string) {
	web = strings.TrimRight(os.Getenv("SSO_GITHUB_URL"), "/")
	if web == "" || web == "https://github.com" {
		return "https://github.com", "https://api.github.com"
	}
	return web, web + "/api/v3"
}

func githubGet(client *http.Client, url string, out any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (h *SSOHandler) githubUserInfo(ctx context.Context, cfg *oauth2.Config, token *oauth2.Token) (ssoIdentity, error) {
	client := cfg.Client(ctx, token)
	_, api := githubURLs()

	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := githubGet(client, api+"/user", &user); err != nil {
		return ssoIdentity{}, err
	}
	if user.ID == 0 {
		return ssoIdentity{}, errors.New("GitHub returned no user id")
	}
	id := ssoIdentity{Subject: fmt.Sprintf("%d", user.ID), Name: user.Name}
	if id.Name == "" {
		id.Name = user.Login
	}

	// The profile's public email carries no verification flag, so the
	// email always comes from /user/emails: the primary address if it is
	// verified, otherwise any verified one.
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := githubGet(client, api+"/user/emails", &emails); err == nil {
		for _, e := range emails {
			if e.Verified && (e.Primary || id.Email == "") {
				id.Email, id.EmailVerified = e.Email, true
			}
		}
	}
	return id, nil
}

// msMultiTenant reports whether the Entra ID tenant setting accepts users
// from more than one tenant. Discovery for these returns the templated
// issuer https://login.microsoftonline.com/{tenantid}/v2.0, which never
// matches the URL it was fetched from, and each token's issuer names the
// user's own tenant.
func msMultiTenant(tenant string) bool {
	switch strings.ToLower(tenant) {
	case "common", "organizations", "consumers":
		return true
	}
	return false
}

func msTenant() string {
	if t := os.Getenv("SSO_MICROSOFT_TENANT_ID"); t != "" {
		return t
	}
	return "common"
}

// discover fetches the provider's OIDC discovery document.
func discover(ctx context.Context, provider string) (*gooidc.Provider, error) {
	issuerURL := issuerURLForProvider(provider)
	if issuerURL == "" {
		return nil, fmt.Errorf("no issuer URL configured for %s", provider)
	}
	if provider == "microsoft" && msMultiTenant(msTenant()) {
		ctx = gooidc.InsecureIssuerURLContext(ctx, "https://login.microsoftonline.com/{tenantid}/v2.0")
	}
	return gooidc.NewProvider(ctx, issuerURL)
}

func (h *SSOHandler) oidcUserInfo(ctx context.Context, provider string, cfg *oauth2.Config, token *oauth2.Token) (ssoIdentity, error) {
	oidcProvider, err := discover(ctx, provider)
	if err != nil {
		return ssoIdentity{}, err
	}

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return ssoIdentity{}, errors.New("no id_token in response")
	}

	multiTenant := provider == "microsoft" && msMultiTenant(msTenant())
	verifier := oidcProvider.Verifier(&gooidc.Config{ClientID: cfg.ClientID, SkipIssuerCheck: multiTenant})
	idToken, err := verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return ssoIdentity{}, err
	}

	var claims struct {
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"`
		Name          string `json:"name"`
		TenantID      string `json:"tid"`
		// Entra ID sends no email_verified; xms_edov (an optional claim)
		// says the email's domain is verified by the user's tenant.
		DomainVerified any `json:"xms_edov"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return ssoIdentity{}, err
	}
	if multiTenant {
		// The issuer check was skipped above, so check it here: it must
		// be Microsoft's issuer for the tenant named in the token.
		want := "https://login.microsoftonline.com/" + claims.TenantID + "/v2.0"
		if claims.TenantID == "" || idToken.Issuer != want {
			return ssoIdentity{}, fmt.Errorf("unexpected issuer %q", idToken.Issuer)
		}
	}
	if claims.Sub == "" {
		return ssoIdentity{}, errors.New("id_token has no subject")
	}
	verified := truthy(claims.EmailVerified)
	if provider == "microsoft" {
		verified = truthy(claims.DomainVerified)
	}
	return ssoIdentity{
		Subject:       claims.Sub,
		Email:         claims.Email,
		EmailVerified: verified && claims.Email != "",
		Name:          claims.Name,
	}, nil
}

// truthy accepts a JSON boolean or the string "true"/"1"; some IdPs send
// boolean claims as strings.
func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1"
	}
	return false
}

func (h *SSOHandler) oauth2Config(ctx context.Context, provider string, r *http.Request) (*oauth2.Config, error) {
	redirectURI := redirectBase(r) + "/api/auth/sso/" + provider + "/callback"

	var clientID, clientSecret string
	switch provider {
	case "microsoft":
		clientID, clientSecret = os.Getenv("SSO_MICROSOFT_CLIENT_ID"), os.Getenv("SSO_MICROSOFT_CLIENT_SECRET")
	case "github":
		web, _ := githubURLs()
		return &oauth2.Config{
			ClientID:     os.Getenv("SSO_GITHUB_CLIENT_ID"),
			ClientSecret: os.Getenv("SSO_GITHUB_CLIENT_SECRET"),
			Endpoint: oauth2.Endpoint{
				AuthURL:  web + "/login/oauth/authorize",
				TokenURL: web + "/login/oauth/access_token",
			},
			RedirectURL: redirectURI,
			Scopes:      []string{"read:user", "user:email"},
		}, nil
	case "authentik":
		clientID, clientSecret = os.Getenv("SSO_AUTHENTIK_CLIENT_ID"), os.Getenv("SSO_AUTHENTIK_CLIENT_SECRET")
	case "keycloak":
		clientID, clientSecret = os.Getenv("SSO_KEYCLOAK_CLIENT_ID"), os.Getenv("SSO_KEYCLOAK_CLIENT_SECRET")
	case "oidc":
		clientID, clientSecret = os.Getenv("SSO_OIDC_CLIENT_ID"), os.Getenv("SSO_OIDC_CLIENT_SECRET")
	default:
		return nil, fmt.Errorf("unknown provider: %s", provider)
	}

	oidcProvider, err := discover(ctx, provider)
	if err != nil {
		return nil, err
	}
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     oidcProvider.Endpoint(),
		RedirectURL:  redirectURI,
		Scopes:       []string{gooidc.ScopeOpenID, "email", "profile"},
	}, nil
}

func issuerURLForProvider(provider string) string {
	switch provider {
	case "microsoft":
		return fmt.Sprintf("https://login.microsoftonline.com/%s/v2.0", msTenant())
	case "authentik":
		return os.Getenv("SSO_AUTHENTIK_ISSUER_URL")
	case "keycloak":
		return os.Getenv("SSO_KEYCLOAK_ISSUER_URL")
	default:
		return os.Getenv("SSO_OIDC_ISSUER_URL")
	}
}

func redirectBase(r *http.Request) string {
	if base := os.Getenv("SSO_REDIRECT_BASE_URL"); base != "" {
		return strings.TrimRight(base, "/")
	}
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

func (h *SSOHandler) newState(provider string) string {
	b := make([]byte, 32)
	rand.Read(b)
	state := base64.RawURLEncoding.EncodeToString(b)

	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for k, v := range h.states {
		if now.After(v.expiry) {
			delete(h.states, k)
		}
	}
	h.states[state] = stateEntry{provider: provider, expiry: now.Add(10 * time.Minute)}
	return state
}

func (h *SSOHandler) validateState(state, provider string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.states[state]
	if !ok {
		return false
	}
	delete(h.states, state)
	return entry.provider == provider && time.Now().Before(entry.expiry)
}

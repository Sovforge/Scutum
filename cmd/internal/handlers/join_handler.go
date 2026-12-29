package handlers

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	gosync "sync"
	"time"

	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/jointoken"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"

	"github.com/google/uuid"
)

// joinTokensSecret holds every outstanding join token (hashed) in one
// encrypted secret, so allocating an address and redeeming a token can read
// and update them together.
const joinTokensSecret = "join_tokens"

type joinStore interface {
	GetSecret(ctx context.Context, key string) ([]byte, error)
	SetSecret(ctx context.Context, key string, value []byte) error
	ListNodes(ctx context.Context) ([]store.NodeRecord, error)
	CreateNode(ctx context.Context, n store.NodeRecord) error
	ListWGPeers(ctx context.Context) ([]store.WGPeerRecord, error)
	UpsertWGPeer(ctx context.Context, p store.WGPeerRecord) error
	GetSystemSettings(ctx context.Context) (store.SystemSettings, error)
}

// pendingJoinToken is what the hub keeps for an unredeemed token.
type pendingJoinToken struct {
	SecretHash string `json:"secret_hash"`
	Expires    int64  `json:"exp"`
	Address    string `json:"address"`
	CreatedBy  string `json:"created_by"`
}

// JoinHandler creates join tokens on the hub and redeems them.
type JoinHandler struct {
	store joinStore
	// certFingerprint returns the hex SHA-256 of the hub's TLS certificate,
	// or "" when the certificate is publicly trusted (ACME).
	certFingerprint func() string
	// addPeer adds an approved node to the hub's WireGuard interface.
	addPeer func(ctx context.Context, publicKey, allowedIPs string) error

	// MTLSRequired is true when the hub demands client certificates, which a
	// Remote that hasn't joined yet can't present.
	MTLSRequired bool

	mu gosync.Mutex
}

// NewJoinHandler creates a JoinHandler.
func NewJoinHandler(st joinStore, certFingerprint func() string, addPeer func(ctx context.Context, publicKey, allowedIPs string) error) *JoinHandler {
	return &JoinHandler{store: st, certFingerprint: certFingerprint, addPeer: addPeer}
}

type createJoinTokenRequest struct {
	// HubURL is how Remotes reach this hub's API, normally the address the
	// admin's browser is using (window.location.origin).
	HubURL string `json:"hub_url"`
}

type createJoinTokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	Address   string    `json:"address"`
	// Warning is set when the hub address in the token is one Remotes often
	// can't resolve.
	Warning string `json:"warning,omitempty"`
}

// hubAddressWarning explains why a token's hub host may not work on a Remote,
// or returns "" when it is an IP address or a fully qualified name.
func hubAddressWarning(host string) string {
	if net.ParseIP(host) != nil {
		return ""
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	switch {
	case strings.HasSuffix(h, ".local"):
		return fmt.Sprintf("This token uses the hub address %q. .local names are resolved with mDNS, which containers and many Linux hosts don't support, so a Remote may not be able to join. If it fails, open the hub UI through its IP address and create a new token there.", host)
	case !strings.Contains(h, "."):
		return fmt.Sprintf("This token uses the hub address %q, a name without a domain. A Remote can only join if its DNS resolves that name. If it fails, open the hub UI through its IP address or full domain name and create a new token there.", host)
	}
	return ""
}

// HandleCreateToken is POST /nodes/join-tokens.
func (h *JoinHandler) HandleCreateToken(w http.ResponseWriter, r *http.Request) {
	var req createJoinTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	hubURL, err := url.Parse(strings.TrimSpace(req.HubURL))
	if err != nil || hubURL.Scheme != "https" || hubURL.Hostname() == "" {
		http.Error(w, "hub_url must be the hub's https:// address", http.StatusBadRequest)
		return
	}
	if ip := net.ParseIP(hubURL.Hostname()); hubURL.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
		http.Error(w, "open the hub UI through its public address to create a join token; Remotes can't reach localhost", http.StatusBadRequest)
		return
	}
	if h.MTLSRequired {
		http.Error(w, "this hub requires client certificates (CA_CERT_FILE), so a new Remote can't reach the join endpoint; enroll the node manually instead", http.StatusConflict)
		return
	}
	ctx := r.Context()

	var wgCfg utils.InterfaceConfig
	if raw, err := h.store.GetSecret(ctx, "wg0_config"); err != nil || json.Unmarshal(raw, &wgCfg) != nil || wgCfg.Address == "" || wgCfg.Port == 0 {
		http.Error(w, "this node has no hub WireGuard configuration", http.StatusConflict)
		return
	}
	subnet, err := jointoken.SubnetOf(wgCfg.Address)
	if err != nil {
		http.Error(w, "invalid hub mesh address", http.StatusInternalServerError)
		return
	}
	hmacKey, err := h.store.GetSecret(ctx, "sync_hmac_key")
	if err != nil || len(hmacKey) == 0 {
		http.Error(w, "hub proxy key not available", http.StatusInternalServerError)
		return
	}
	nodes, err := h.store.ListNodes(ctx)
	if err != nil {
		http.Error(w, "failed to list nodes", http.StatusInternalServerError)
		return
	}
	var hub store.NodeRecord
	for _, n := range nodes {
		if n.Type == "hub" {
			hub = n
			break
		}
	}
	if hub.PublicKey == "" {
		http.Error(w, "no hub node found", http.StatusConflict)
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	pending, err := h.loadPending(ctx)
	if err != nil {
		http.Error(w, "failed to read join tokens", http.StatusInternalServerError)
		return
	}
	used, err := h.usedAddresses(ctx, wgCfg.Address, nodes, pending)
	if err != nil {
		http.Error(w, "failed to read mesh addresses", http.StatusInternalServerError)
		return
	}
	address, err := jointoken.NextFreeAddress(subnet, used)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		http.Error(w, "failed to generate token", http.StatusInternalServerError)
		return
	}
	// Remotes dial WireGuard at the API host by default. When WireGuard is
	// exposed elsewhere (its own load balancer IP, a NodePort, a port
	// forward), WG_PUBLIC_ENDPOINT says where.
	wgEndpoint := net.JoinHostPort(hubURL.Hostname(), strconv.Itoa(wgCfg.Port))
	if ep := strings.TrimSpace(os.Getenv("WG_PUBLIC_ENDPOINT")); ep != "" {
		host, port, err := net.SplitHostPort(ep)
		if p, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || p < 1 || p > 65535 {
			http.Error(w, "WG_PUBLIC_ENDPOINT must be host:port", http.StatusInternalServerError)
			return
		}
		wgEndpoint = ep
	}
	expires := time.Now().Add(jointoken.TTL).UTC()
	tok := jointoken.Token{
		ID:            uuid.New().String(),
		Secret:        base64.RawURLEncoding.EncodeToString(secret),
		Expires:       expires.Unix(),
		HubAPI:        "https://" + hubURL.Host,
		HubCertSHA256: h.certFingerprint(),
		HubEndpoint:   wgEndpoint,
		HubPublicKey:  strings.TrimSpace(hub.PublicKey), // hubs set up before this fix stored it with a newline
		HubAllowedIPs: subnet,
		HubAPIAddress: hub.Address,
		HubHMACKey:    base64.StdEncoding.EncodeToString(hmacKey),
		Address:       address,
	}
	encoded, err := tok.Encode()
	if err != nil {
		http.Error(w, "failed to encode token", http.StatusInternalServerError)
		return
	}

	createdBy := ""
	if claims, ok := auth.ClaimsFromContext(r.Context()); ok {
		createdBy = claims.Username
	}
	pending[tok.ID] = pendingJoinToken{
		SecretHash: jointoken.HashSecret(tok.Secret),
		Expires:    tok.Expires,
		Address:    address,
		CreatedBy:  createdBy,
	}
	if err := h.savePending(ctx, pending); err != nil {
		http.Error(w, "failed to store join token", http.StatusInternalServerError)
		return
	}

	audit("JOIN_TOKEN_CREATED", r, "token_id", tok.ID, "address", address, "expires_at", expires.Format(time.RFC3339))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(createJoinTokenResponse{Token: encoded, ExpiresAt: expires, Address: address,
		Warning: hubAddressWarning(hubURL.Hostname())})
}

// HandleJoin is POST /nodes/join. It is public: the token secret is the
// credential, and it works once.
func (h *JoinHandler) HandleJoin(w http.ResponseWriter, r *http.Request) {
	var req jointoken.JoinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	// Remotes set up before this fix send their key with a trailing newline,
	// which base64 decoding ignores but `wg` rejects.
	req.PublicKey = strings.TrimSpace(req.PublicKey)
	if req.TokenID == "" || req.Secret == "" || req.PublicKey == "" {
		http.Error(w, "token_id, secret and public_key are required", http.StatusBadRequest)
		return
	}
	if k, err := base64.StdEncoding.DecodeString(req.PublicKey); err != nil || len(k) != 32 {
		http.Error(w, "public_key must be a WireGuard public key", http.StatusBadRequest)
		return
	}
	apiPort := strings.TrimPrefix(strings.TrimSpace(req.APIPort), ":")
	if apiPort == "" {
		apiPort = "8080"
	}
	if p, err := strconv.Atoi(apiPort); err != nil || p < 1 || p > 65535 {
		http.Error(w, "api_port must be a port number", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "remote-" + req.TokenID[:min(8, len(req.TokenID))]
	}
	ctx := r.Context()

	h.mu.Lock()
	defer h.mu.Unlock()
	pending, err := h.loadPending(ctx)
	if err != nil {
		http.Error(w, "failed to read join tokens", http.StatusInternalServerError)
		return
	}
	tok, ok := pending[req.TokenID]
	if !ok || !jointoken.SecretMatches(req.Secret, tok.SecretHash) {
		audit("JOIN_TOKEN_REJECTED", r, "token_id", req.TokenID, "outcome", "failure")
		http.Error(w, "invalid or already used join token", http.StatusForbidden)
		return
	}
	if time.Now().Unix() > tok.Expires {
		delete(pending, req.TokenID)
		_ = h.savePending(ctx, pending)
		http.Error(w, "join token has expired", http.StatusForbidden)
		return
	}

	nodes, err := h.store.ListNodes(ctx)
	if err != nil {
		http.Error(w, "failed to list nodes", http.StatusInternalServerError)
		return
	}
	for _, n := range nodes {
		if n.PublicKey == req.PublicKey {
			http.Error(w, "a node with this public key is already enrolled", http.StatusConflict)
			return
		}
	}

	// Spend the token before creating anything, so it can't be used twice
	// even if a later step fails.
	delete(pending, req.TokenID)
	if err := h.savePending(ctx, pending); err != nil {
		http.Error(w, "failed to update join tokens", http.StatusInternalServerError)
		return
	}

	meshIP := jointoken.HostOf(tok.Address)
	allowedIPs := meshIP.String() + "/32"
	status := "approved"
	if settings, err := h.store.GetSystemSettings(ctx); err == nil && settings.NodeRequireApproval {
		status = "pending"
	}
	node := store.NodeRecord{
		ID:        uuid.New().String(),
		Name:      name,
		Type:      "remote",
		Address:   net.JoinHostPort(meshIP.String(), apiPort),
		PublicKey: req.PublicKey,
		Status:    status,
	}
	if err := h.store.CreateNode(ctx, node); err != nil {
		http.Error(w, "failed to create node", http.StatusInternalServerError)
		return
	}
	// The endpoint is learned from the Remote's first handshake; it dials out.
	if err := h.store.UpsertWGPeer(ctx, store.WGPeerRecord{NodeID: node.ID, AllowedIPs: allowedIPs}); err != nil {
		http.Error(w, "failed to store peer", http.StatusInternalServerError)
		return
	}
	// A pending node gets no tunnel until it is approved.
	if status == "approved" {
		if err := h.addPeer(ctx, node.PublicKey, allowedIPs); err != nil && handlerLogger != nil {
			handlerLogger.Warn("join: adding WireGuard peer failed", "node_id", node.ID, "error", err)
		}
		emitNodeEnrolled(node) // a pending node emits it on approval instead
	}

	audit("NODE_JOINED", r, "node_id", node.ID, "node_name", node.Name, "status", status,
		"token_id", req.TokenID, "token_created_by", tok.CreatedBy)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(jointoken.JoinResponse{NodeID: node.ID, Status: status})
}

// loadPending returns the unexpired outstanding tokens.
func (h *JoinHandler) loadPending(ctx context.Context) (map[string]pendingJoinToken, error) {
	pending := map[string]pendingJoinToken{}
	raw, err := h.store.GetSecret(ctx, joinTokensSecret)
	if err != nil || len(raw) == 0 {
		return pending, nil // none created yet
	}
	if err := json.Unmarshal(raw, &pending); err != nil {
		return nil, fmt.Errorf("decode join tokens: %w", err)
	}
	now := time.Now().Unix()
	for id, t := range pending {
		if now > t.Expires {
			delete(pending, id)
		}
	}
	return pending, nil
}

func (h *JoinHandler) savePending(ctx context.Context, pending map[string]pendingJoinToken) error {
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	return h.store.SetSecret(ctx, joinTokensSecret, raw)
}

// usedAddresses collects every mesh address already taken by the hub, a
// node, a WireGuard peer or an outstanding token.
func (h *JoinHandler) usedAddresses(ctx context.Context, hubAddr string, nodes []store.NodeRecord, pending map[string]pendingJoinToken) (map[netip.Addr]bool, error) {
	used := map[netip.Addr]bool{}
	add := func(s string) {
		for _, part := range strings.Split(s, ",") {
			if a := jointoken.HostOf(part); a.IsValid() {
				used[a] = true
			}
		}
	}
	add(hubAddr)
	for _, n := range nodes {
		add(n.Address)
	}
	peers, err := h.store.ListWGPeers(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range peers {
		// Only single-host routes name a node's address; a subnet route
		// (e.g. a Remote's hub peer) doesn't reserve its network address.
		if ip := singleHostRoute(p.AllowedIPs); ip.IsValid() {
			used[ip] = true
		}
	}
	for _, t := range pending {
		add(t.Address)
	}
	return used, nil
}

func singleHostRoute(allowedIPs string) netip.Addr {
	for _, part := range strings.Split(allowedIPs, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err == nil && p.IsSingleIP() {
			return p.Addr()
		}
	}
	return netip.Addr{}
}

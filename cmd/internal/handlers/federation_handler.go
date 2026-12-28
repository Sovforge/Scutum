package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

type federationStore interface {
	CreateFederationPeer(ctx context.Context, id, name, hubURL, wgEndpoint, wgPublicKey, meshCIDR, allowedIPs string) error
	ListFederationPeers(ctx context.Context) ([]store.FederationPeer, error)
	GetFederationPeer(ctx context.Context, id string) (store.FederationPeer, error)
	UpdateFederationPeerStatus(ctx context.Context, id, status string) error
	DeleteFederationPeer(ctx context.Context, id string) error
}

type FederationHandler struct {
	store  federationStore
	runner utils.CommandRunner
}

func NewFederationHandler(s federationStore) *FederationHandler {
	return &FederationHandler{store: s, runner: utils.DefaultCommandRunner}
}

// NewFederationHandlerWithRunner is NewFederationHandler with the command
// runner replaced. For tests.
func NewFederationHandlerWithRunner(s federationStore, r utils.CommandRunner) *FederationHandler {
	return &FederationHandler{store: s, runner: r}
}

// federationChanged is called after a federation peer is added or removed,
// so edges are told about the new set of federated networks.
var federationChanged = func() {}

// SetFederationChangeHook registers fn to run when federation peers change.
func SetFederationChangeHook(fn func()) { federationChanged = fn }

type federationPeerRequest struct {
	Name        string `json:"name"`
	HubURL      string `json:"hub_url"`
	WGEndpoint  string `json:"wg_endpoint"`
	WGPublicKey string `json:"wg_public_key"`
	MeshCIDR    string `json:"mesh_cidr"`
	AllowedIPs  string `json:"allowed_ips"`
}

// Federation peer status, derived from the WireGuard handshake.
const (
	fedStatusPending     = "pending"     // no handshake yet
	fedStatusConnected   = "connected"   // handshake within fedHandshakeFresh
	fedStatusUnreachable = "unreachable" // had a handshake, but not recently
)

// WireGuard re-handshakes every two minutes while traffic or keepalives flow.
const fedHandshakeFresh = 3 * time.Minute

func (h *FederationHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	peers, err := h.store.ListFederationPeers(r.Context())
	if err != nil {
		http.Error(w, "failed to list federation peers", http.StatusInternalServerError)
		return
	}
	if peers == nil {
		peers = []store.FederationPeer{}
	}
	h.refreshStatus(r.Context(), peers)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(peers)
}

func (h *FederationHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	var req federationPeerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Name == "" || req.WGEndpoint == "" || req.WGPublicKey == "" || req.MeshCIDR == "" {
		http.Error(w, "name, wg_endpoint, wg_public_key, and mesh_cidr are required", http.StatusBadRequest)
		return
	}
	allowedIPs := req.AllowedIPs
	if allowedIPs == "" {
		allowedIPs = req.MeshCIDR
	}
	cidrs, err := h.validatePeer(req.WGPublicKey, req.WGEndpoint, req.MeshCIDR, allowedIPs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	allowedIPs = strings.Join(cidrs, ",")

	id := uuid.New().String()
	if err := h.store.CreateFederationPeer(r.Context(), id, req.Name, req.HubURL,
		req.WGEndpoint, req.WGPublicKey, req.MeshCIDR, allowedIPs); err != nil {
		http.Error(w, "failed to create federation peer", http.StatusInternalServerError)
		return
	}

	if err := applyFederationPeer(h.runner, req.WGPublicKey, req.WGEndpoint, cidrs); err != nil {
		// Don't keep a peer that isn't configured: it would show up as
		// federated while no traffic can flow.
		h.store.DeleteFederationPeer(r.Context(), id) //nolint:errcheck
		removeFederationPeer(h.runner, req.WGPublicKey, cidrs)
		http.Error(w, "configuring WireGuard failed: "+err.Error(), http.StatusBadGateway)
		return
	}

	federationChanged()
	peer, _ := h.store.GetFederationPeer(r.Context(), id)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(peer)
}

func (h *FederationHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	peer, err := h.store.GetFederationPeer(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "peer not found", http.StatusNotFound)
		return
	}
	peers := []store.FederationPeer{peer}
	h.refreshStatus(r.Context(), peers)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(peers[0])
}

func (h *FederationHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	peer, err := h.store.GetFederationPeer(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "peer not found", http.StatusNotFound)
		return
	}
	removeFederationPeer(h.runner, peer.WGPublicKey, splitCIDRs(peer.AllowedIPs))

	if err := h.store.DeleteFederationPeer(r.Context(), r.PathValue("id")); err != nil {
		http.Error(w, "failed to delete peer", http.StatusInternalServerError)
		return
	}
	federationChanged()
	w.WriteHeader(http.StatusNoContent)
}

// validatePeer checks the peer's key, endpoint and networks, and returns the
// normalised list of CIDRs to route to it. A federated network may not
// overlap this hub's own mesh: its route would take local traffic away.
func (h *FederationHandler) validatePeer(publicKey, endpoint, meshCIDR, allowedIPs string) ([]string, error) {
	if key, err := base64.StdEncoding.DecodeString(publicKey); err != nil || len(key) != 32 {
		return nil, fmt.Errorf("wg_public_key must be a base64 WireGuard public key")
	}
	host, port, err := net.SplitHostPort(endpoint)
	if p, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || p < 1 || p > 65535 {
		return nil, fmt.Errorf("wg_endpoint must be host:port")
	}
	if _, _, err := net.ParseCIDR(meshCIDR); err != nil {
		return nil, fmt.Errorf("mesh_cidr must be a network such as 10.200.0.0/24")
	}
	own := localMeshNets(h.runner)
	var out []string
	for _, c := range splitCIDRs(allowedIPs) {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("allowed_ips: %q is not a network", c)
		}
		for _, o := range own {
			if o.Contains(n.IP) || n.Contains(o.IP) {
				return nil, fmt.Errorf("%s overlaps this hub's own mesh %s", n, o)
			}
		}
		out = append(out, n.String())
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("allowed_ips is empty")
	}
	return out, nil
}

// localMeshNets returns the networks of wg0's own addresses.
func localMeshNets(runner utils.CommandRunner) []*net.IPNet {
	out, err := runner.Output("ip", "-o", "addr", "show", "dev", "wg0")
	if err != nil {
		return nil
	}
	var nets []*net.IPNet
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		for i := 0; i+1 < len(f); i++ {
			if f[i] == "inet" || f[i] == "inet6" {
				if _, n, err := net.ParseCIDR(f[i+1]); err == nil {
					nets = append(nets, n)
				}
			}
		}
	}
	return nets
}

func splitCIDRs(s string) []string {
	var out []string
	for _, c := range strings.Split(s, ",") {
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// applyFederationPeer adds the other hub as a WireGuard peer and routes its
// networks through wg0. WireGuard only filters by allowed-ips; without the
// route the kernel never sends that traffic into the tunnel.
func applyFederationPeer(runner utils.CommandRunner, publicKey, endpoint string, cidrs []string) error {
	if out, err := runner.CombinedOutput("wg", "set", "wg0",
		"peer", publicKey,
		"endpoint", endpoint,
		"allowed-ips", strings.Join(cidrs, ","),
		"persistent-keepalive", "25"); err != nil {
		return fmt.Errorf("wg set: %s", strings.TrimSpace(string(out)))
	}
	for _, c := range cidrs {
		if out, err := runner.CombinedOutput("ip", "route", "replace", c, "dev", "wg0"); err != nil {
			return fmt.Errorf("ip route %s: %s", c, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func removeFederationPeer(runner utils.CommandRunner, publicKey string, cidrs []string) {
	for _, c := range cidrs {
		runner.CombinedOutput("ip", "route", "del", c, "dev", "wg0") //nolint:errcheck
	}
	runner.CombinedOutput("wg", "set", "wg0", "peer", publicKey, "remove") //nolint:errcheck
}

// RestoreFederationPeers re-applies every federation peer after wg0 has been
// (re)created at startup; WireGuard peers and routes don't survive a restart.
func RestoreFederationPeers(ctx context.Context, st federationStore) error {
	peers, err := st.ListFederationPeers(ctx)
	if err != nil {
		return err
	}
	var errs []string
	for _, p := range peers {
		if err := applyFederationPeer(utils.DefaultCommandRunner, p.WGPublicKey, p.WGEndpoint, splitCIDRs(p.AllowedIPs)); err != nil {
			errs = append(errs, p.Name+": "+err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// refreshStatus sets each peer's Status from WireGuard's latest handshake
// and stores changes.
func (h *FederationHandler) refreshStatus(ctx context.Context, peers []store.FederationPeer) {
	out, err := h.runner.Output("wg", "show", "wg0", "latest-handshakes")
	if err != nil {
		return
	}
	handshake := map[string]int64{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			ts, _ := strconv.ParseInt(f[1], 10, 64)
			handshake[f[0]] = ts
		}
	}
	for i := range peers {
		status := fedStatusPending
		if ts := handshake[peers[i].WGPublicKey]; ts > 0 {
			status = fedStatusUnreachable
			if time.Since(time.Unix(ts, 0)) < fedHandshakeFresh {
				status = fedStatusConnected
			}
		}
		if status != peers[i].Status {
			peers[i].Status = status
			h.store.UpdateFederationPeerStatus(ctx, peers[i].ID, status) //nolint:errcheck
		}
	}
}

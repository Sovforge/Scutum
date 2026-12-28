package handlers

import (
	"context"
	"encoding/json"
	"net/http"

	"scutum/cmd/internal/store"
	"scutum/cmd/internal/webhooks"

	"github.com/google/uuid"
)

type nodeStore interface {
	ListNodes(ctx context.Context) ([]store.NodeRecord, error)
	GetNode(ctx context.Context, id string) (store.NodeRecord, error)
	CreateNode(ctx context.Context, n store.NodeRecord) error
	DeleteNode(ctx context.Context, id string) error
	UpdateNodeStatus(ctx context.Context, id, status string) error
	GetSystemSettings(ctx context.Context) (store.SystemSettings, error)
}

type NodeHandler struct {
	store nodeStore
	// activatePeer, if set, adds an approved node's stored WireGuard peer to
	// the interface. Nodes that joined with a token while approval was
	// required get no tunnel until then.
	activatePeer func(ctx context.Context, node store.NodeRecord) error
}

// SetPeerActivator sets what HandleApprove calls to bring up the node's tunnel.
func (h *NodeHandler) SetPeerActivator(fn func(ctx context.Context, node store.NodeRecord) error) {
	h.activatePeer = fn
}

func NewNodeHandler(s nodeStore) *NodeHandler {
	return &NodeHandler{store: s}
}

type createNodeRequest struct {
	Name      string `json:"name"`
	Type      string `json:"type"`       // hub | remote
	Address   string `json:"address"`    // host:port
	PublicKey string `json:"public_key"` // WireGuard public key
}

func (h *NodeHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	nodes, err := h.store.ListNodes(r.Context())
	if err != nil {
		http.Error(w, "failed to list nodes", http.StatusInternalServerError)
		return
	}
	if nodes == nil {
		nodes = []store.NodeRecord{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(nodes)
}

func (h *NodeHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	node, err := h.store.GetNode(r.Context(), id)
	if err != nil {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(node)
}

func (h *NodeHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	var req createNodeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Name == "" || req.Type == "" || req.Address == "" || req.PublicKey == "" {
		http.Error(w, "name, type, address, and public_key are required", http.StatusBadRequest)
		return
	}
	switch req.Type {
	case "hub", "remote":
	default:
		http.Error(w, "type must be hub or remote", http.StatusBadRequest)
		return
	}

	status := "approved"
	if settings, err := h.store.GetSystemSettings(r.Context()); err == nil && settings.NodeRequireApproval {
		status = "pending"
	}

	node := store.NodeRecord{
		ID:        uuid.New().String(),
		Name:      req.Name,
		Type:      req.Type,
		Address:   req.Address,
		PublicKey: req.PublicKey,
		Status:    status,
	}
	if err := h.store.CreateNode(r.Context(), node); err != nil {
		http.Error(w, "failed to create node", http.StatusInternalServerError)
		return
	}

	base := NewBaseHandler(nil)
	base.Audit("NODE_CREATED", r, "node_id", node.ID, "node_name", node.Name, "status", status)
	if status == "approved" {
		emitNodeEnrolled(node)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(node)
}

func (h *NodeHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.store.DeleteNode(r.Context(), id); err != nil {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleApprove approves a node stuck in "pending" status because
// node_require_approval was on when it was enrolled.
func (h *NodeHandler) HandleApprove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.store.UpdateNodeStatus(r.Context(), id, "approved"); err != nil {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}
	base := NewBaseHandler(nil)
	base.Audit("NODE_APPROVED", r, "node_id", id)
	if node, err := h.store.GetNode(r.Context(), id); err == nil {
		if h.activatePeer != nil {
			if err := h.activatePeer(r.Context(), node); err != nil && handlerLogger != nil {
				handlerLogger.Warn("approve: adding WireGuard peer failed", "node_id", id, "error", err)
			}
		}
		emitNodeEnrolled(node)
	}
	w.WriteHeader(http.StatusOK)
}

func emitNodeEnrolled(n store.NodeRecord) {
	emitWebhook(webhooks.EventNodeEnrolled, map[string]any{
		"node_id": n.ID, "node_name": n.Name, "node_type": n.Type, "address": n.Address,
	})
}

// HandleReject discards a pending node enrollment. Unlike disabling an
// approved node, a rejected enrollment never joined the fleet, so there's
// nothing worth keeping a record of — same as declining a join request.
func (h *NodeHandler) HandleReject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.store.DeleteNode(r.Context(), id); err != nil {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}
	base := NewBaseHandler(nil)
	base.Audit("NODE_REJECTED", r, "node_id", id)
	w.WriteHeader(http.StatusOK)
}

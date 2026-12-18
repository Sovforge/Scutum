package handlers

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"

	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sync"
)

type SyncHandler struct {
	db        *store.Store
	pusher    *sync.Pusher
	mesh      *MeshPusher
	tlsConfig *tls.Config
}

func NewSyncHandler(db *store.Store, pusher *sync.Pusher, mesh *MeshPusher, tlsConfig *tls.Config) *SyncHandler {
	return &SyncHandler{db: db, pusher: pusher, mesh: mesh, tlsConfig: tlsConfig}
}

type RegisterEdgeRequest struct {
	NodeID  string `json:"node_id"`
	URL     string `json:"url"`
	Token   string `json:"token"`
}

func (h *SyncHandler) HandleRegisterEdge(w http.ResponseWriter, r *http.Request) {
	var req RegisterEdgeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.NodeID == "" || req.URL == "" {
		http.Error(w, "node_id and url are required", http.StatusBadRequest)
		return
	}

	sink := sync.NewHTTPEdgeSink(req.NodeID, req.URL, req.Token, h.tlsConfig)
	h.pusher.Register(sink)

	if req.Token != "" {
		h.db.SetSecret(context.Background(), "edge_token_"+req.NodeID, []byte(req.Token))
	}

	base := NewBaseHandler(nil)
	base.Audit("EDGE_REGISTERED", r, "node_id", req.NodeID)

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{"status": "registered"})
}

// HandlePush re-sends the direct-peer list to every edge right away.
func (h *SyncHandler) HandlePush(w http.ResponseWriter, r *http.Request) {
	base := NewBaseHandler(nil)
	base.Audit("SYNC_PUSH", r)

	if h.mesh == nil {
		http.Error(w, "mesh push unavailable", http.StatusServiceUnavailable)
		return
	}
	success, failed, err := h.mesh.PushNow(r.Context())
	if err != nil {
		base.Audit("SYNC_PUSH_FAILED", r, "error", err.Error())
		http.Error(w, "push failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	base.Audit("SYNC_PUSH_COMPLETED", r, "success", success, "failed", failed)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int{
		"success": success,
		"failed":  failed,
		"total":   success + failed,
	})
}

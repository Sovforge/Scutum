package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sync"
	"scutum/cmd/internal/utils"
)

func newSyncTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	provider, err := kms.NewLocalKeyProvider(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("NewLocalKeyProvider: %v", err)
	}
	s, err := store.New(context.Background(), filepath.Join(dir, "db.sqlite"), provider)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newSyncHandler(t *testing.T) (*handlers.SyncHandler, *sync.Pusher) {
	h, pusher, _, _ := newSyncHandlerWithMesh(t, nil)
	return h, pusher
}

// newSyncHandlerWithMesh wires a MeshPusher whose deliveries go to post
// (nil means every delivery succeeds) and whose live endpoints are endpoints.
func newSyncHandlerWithMesh(t *testing.T, endpoints map[string]string) (*handlers.SyncHandler, *sync.Pusher, *store.Store, *[]string) {
	t.Helper()
	utils.InitLogger(0, false)
	s := newSyncTestStore(t)
	hmacKey, err := sync.NewHMACKey()
	if err != nil {
		t.Fatalf("NewHMACKey: %v", err)
	}
	handlers.SetProxyHMACKey(hmacKey)
	t.Cleanup(func() { handlers.SetProxyHMACKey(nil) })
	pusher := sync.NewPusher(sync.PushConfig{HMACKey: hmacKey})
	t.Cleanup(pusher.Stop)
	mesh := handlers.NewMeshPusher(s,
		func(context.Context) bool { return true },
		func() (map[string]string, error) { return endpoints, nil })
	var delivered []string
	mesh.SetPoster(func(_ context.Context, n store.NodeRecord, _ []byte) error {
		delivered = append(delivered, n.ID)
		return nil
	})
	return handlers.NewSyncHandler(s, pusher, mesh, nil), pusher, s, &delivered
}

// --- HandleRegisterEdge ---

func TestHandleRegisterEdgeInvalidJSON(t *testing.T) {
	h, _ := newSyncHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/sync/register-edge", bytes.NewReader([]byte("{")))
	w := httptest.NewRecorder()
	h.HandleRegisterEdge(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandleRegisterEdgeMissingNodeID(t *testing.T) {
	h, _ := newSyncHandler(t)
	body, _ := json.Marshal(map[string]string{"url": "http://edge1:8080/sync"})
	req := httptest.NewRequest(http.MethodPost, "/sync/register-edge", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.HandleRegisterEdge(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandleRegisterEdgeMissingURL(t *testing.T) {
	h, _ := newSyncHandler(t)
	body, _ := json.Marshal(map[string]string{"node_id": "edge-1"})
	req := httptest.NewRequest(http.MethodPost, "/sync/register-edge", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.HandleRegisterEdge(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandleRegisterEdgeSuccess(t *testing.T) {
	h, pusher := newSyncHandler(t)
	body, _ := json.Marshal(map[string]string{
		"node_id": "edge-42",
		"url":     "http://edge42:8080/sync",
		"token":   "secret-token",
	})
	req := httptest.NewRequest(http.MethodPost, "/sync/register-edge", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.HandleRegisterEdge(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["status"] != "registered" {
		t.Errorf("expected status=registered, got %q", resp["status"])
	}
	if pusher.EdgeCount() != 1 {
		t.Errorf("expected 1 registered edge, got %d", pusher.EdgeCount())
	}
}

func TestHandleRegisterEdgeNoToken(t *testing.T) {
	h, pusher := newSyncHandler(t)
	body, _ := json.Marshal(map[string]string{
		"node_id": "edge-no-token",
		"url":     "http://edge:8080/sync",
	})
	req := httptest.NewRequest(http.MethodPost, "/sync/register-edge", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.HandleRegisterEdge(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if pusher.EdgeCount() != 1 {
		t.Errorf("expected 1 registered edge, got %d", pusher.EdgeCount())
	}
}

func TestHandleRegisterEdgeMultipleEdges(t *testing.T) {
	h, pusher := newSyncHandler(t)

	for i := 0; i < 3; i++ {
		body, _ := json.Marshal(map[string]string{
			"node_id": "edge-" + string(rune('a'+i)),
			"url":     "http://edge:8080/sync",
		})
		req := httptest.NewRequest(http.MethodPost, "/sync/register-edge", bytes.NewReader(body))
		w := httptest.NewRecorder()
		h.HandleRegisterEdge(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("edge %d: expected 200, got %d", i, w.Code)
		}
	}
	if pusher.EdgeCount() != 3 {
		t.Errorf("expected 3 edges, got %d", pusher.EdgeCount())
	}
}

// --- HandlePush ---

func TestHandlePushNoEdges(t *testing.T) {
	h, _ := newSyncHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/sync/push", nil)
	w := httptest.NewRecorder()
	h.HandlePush(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]int
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["total"] != 0 {
		t.Errorf("expected total=0, got %d", resp["total"])
	}
}

func TestHandlePushResponseShape(t *testing.T) {
	h, _ := newSyncHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/sync/push", nil)
	w := httptest.NewRecorder()
	h.HandlePush(w, req)

	var resp map[string]int
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// All three keys must be present.
	for _, key := range []string{"success", "failed", "total"} {
		if _, ok := resp[key]; !ok {
			t.Errorf("response missing key %q", key)
		}
	}
	if resp["success"]+resp["failed"] != resp["total"] {
		t.Errorf("success+failed != total: %d+%d != %d", resp["success"], resp["failed"], resp["total"])
	}
}

func TestHandlePushWithEdge(t *testing.T) {
	h, _, s, delivered := newSyncHandlerWithMesh(t, nil)
	ctx := context.Background()
	if err := s.CreateNode(ctx, store.NodeRecord{ID: "edge-1", Name: "edge-1", Type: "remote", Address: "10.0.0.2:8081", PublicKey: "pk1=", Status: "approved"}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}

	pushReq := httptest.NewRequest(http.MethodPost, "/sync/push", nil)
	pushW := httptest.NewRecorder()
	h.HandlePush(pushW, pushReq)

	if pushW.Code != http.StatusOK {
		t.Fatalf("push: expected 200, got %d: %s", pushW.Code, pushW.Body.String())
	}
	var resp map[string]int
	json.NewDecoder(pushW.Body).Decode(&resp)
	if resp["total"] != 1 || resp["success"] != 1 {
		t.Errorf("expected 1 successful push, got %v", resp)
	}
	if len(*delivered) != 1 || (*delivered)[0] != "edge-1" {
		t.Errorf("expected delivery to edge-1, got %v", *delivered)
	}
}

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

type auditForwarderStore interface {
	CreateAuditForwarder(ctx context.Context, id, name, url, format string) error
	ListAuditForwarders(ctx context.Context) ([]store.AuditForwarder, error)
	GetAuditForwarder(ctx context.Context, id string) (store.AuditForwarder, error)
	UpdateAuditForwarder(ctx context.Context, id, name, url, format string, enabled bool) error
	DeleteAuditForwarder(ctx context.Context, id string) error
	ListEnabledAuditForwarders(ctx context.Context) ([]store.AuditForwarder, error)
	ListAuditLogsSince(ctx context.Context, since time.Time, limit int) ([]store.AuditRecord, error)
	GetAuditForwarderCursor(ctx context.Context, id string) (string, error)
	SetAuditForwarderCursor(ctx context.Context, id, cursor string) error
}

type AuditForwarderHandler struct {
	store auditForwarderStore
}

func NewAuditForwarderHandler(s auditForwarderStore) *AuditForwarderHandler {
	return &AuditForwarderHandler{store: s}
}

func (h *AuditForwarderHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	fwds, err := h.store.ListAuditForwarders(r.Context())
	if err != nil {
		http.Error(w, "failed to list forwarders", http.StatusInternalServerError)
		return
	}
	if fwds == nil {
		fwds = []store.AuditForwarder{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(fwds)
}

func (h *AuditForwarderHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		Format string `json:"format"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" || req.URL == "" {
		http.Error(w, "name and url are required", http.StatusBadRequest)
		return
	}
	if req.Format == "" {
		req.Format = "json"
	}
	if req.Format != "json" && req.Format != "cef" {
		http.Error(w, "format must be json or cef", http.StatusBadRequest)
		return
	}
	id := uuid.New().String()
	if err := h.store.CreateAuditForwarder(r.Context(), id, req.Name, req.URL, req.Format); err != nil {
		http.Error(w, "failed to create forwarder", http.StatusInternalServerError)
		return
	}
	fwd, _ := h.store.GetAuditForwarder(r.Context(), id)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(fwd)
}

func (h *AuditForwarderHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	fwd, err := h.store.GetAuditForwarder(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "forwarder not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(fwd)
}

func (h *AuditForwarderHandler) HandleUpdate(w http.ResponseWriter, r *http.Request) {
	existing, err := h.store.GetAuditForwarder(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, "forwarder not found", http.StatusNotFound)
		return
	}
	var req struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		Format  string `json:"format"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Name == "" {
		req.Name = existing.Name
	}
	if req.URL == "" {
		req.URL = existing.URL
	}
	if req.Format == "" {
		req.Format = existing.Format
	}
	enabled := existing.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	if err := h.store.UpdateAuditForwarder(r.Context(), existing.ID, req.Name, req.URL, req.Format, enabled); err != nil {
		http.Error(w, "failed to update forwarder", http.StatusInternalServerError)
		return
	}
	fwd, _ := h.store.GetAuditForwarder(r.Context(), existing.ID)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(fwd)
}

func (h *AuditForwarderHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	if _, err := h.store.GetAuditForwarder(r.Context(), r.PathValue("id")); err != nil {
		http.Error(w, "forwarder not found", http.StatusNotFound)
		return
	}
	if err := h.store.DeleteAuditForwarder(r.Context(), r.PathValue("id")); err != nil {
		http.Error(w, "failed to delete forwarder", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RunForwarder polls audit logs every 30 seconds and ships new entries to all
// enabled forwarders. Intended to run as a long-lived goroutine; stops when
// ctx is cancelled.
func RunForwarder(ctx context.Context, s auditForwarderStore) {
	client := &http.Client{Timeout: 10 * time.Second}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ForwardAuditLogsOnce(ctx, s, client)
		}
	}
}

const (
	// forwardBatch is the most entries sent in one request.
	forwardBatch = 500
	// forwardMaxBatches caps the requests per forwarder per round, so a long
	// backlog is caught up over a few rounds instead of in one burst.
	forwardMaxBatches = 20
	// forwardOverlap is how far before the cursor each round looks again.
	// Audit entries are written asynchronously, so one stamped slightly
	// before the newest entry already sent can show up later; the IDs sent
	// inside this window are remembered so nothing is sent twice.
	forwardOverlap = time.Minute
)

// forwardCursor is a forwarder's persisted position: the newest entry time it
// has delivered, and the IDs it delivered within forwardOverlap of that time.
type forwardCursor struct {
	Time time.Time            `json:"time"`
	Sent map[string]time.Time `json:"sent"`
}

// ForwardAuditLogsOnce runs one forwarding round. Each forwarder gets only the
// entries it has not received yet, oldest first, in batches of at most
// forwardBatch. Its position advances only after the receiver answers 2xx, so
// entries are retried, not lost, while it is down.
func ForwardAuditLogsOnce(ctx context.Context, s auditForwarderStore, client *http.Client) {
	fwds, err := s.ListEnabledAuditForwarders(ctx)
	if err != nil {
		return
	}
	for _, fwd := range fwds {
		forwardTo(ctx, s, client, fwd)
	}
}

func forwardTo(ctx context.Context, s auditForwarderStore, client *http.Client, fwd store.AuditForwarder) {
	// A forwarder that has sent nothing yet starts at its creation time.
	cur := forwardCursor{Time: fwd.CreatedAt.UTC(), Sent: map[string]time.Time{}}
	since := cur.Time
	if raw, err := s.GetAuditForwarderCursor(ctx, fwd.ID); err == nil && raw != "" {
		var stored forwardCursor
		if json.Unmarshal([]byte(raw), &stored) == nil && !stored.Time.IsZero() {
			cur = stored
			if cur.Sent == nil {
				cur.Sent = map[string]time.Time{}
			}
			since = cur.Time.Add(-forwardOverlap)
		}
	}

	for i := 0; i < forwardMaxBatches; i++ {
		recs, err := s.ListAuditLogsSince(ctx, since, forwardBatch+len(cur.Sent))
		if err != nil {
			NewBaseHandler(nil).Logger.Warn("audit forwarder: read audit log", "forwarder", fwd.Name, "error", err)
			return
		}
		var batch []store.AuditRecord
		for _, r := range recs {
			if _, done := cur.Sent[r.ID]; done {
				continue
			}
			batch = append(batch, r)
			if len(batch) == forwardBatch {
				break
			}
		}
		if len(batch) == 0 {
			return
		}

		if err := sendAuditBatch(ctx, client, fwd, batch); err != nil {
			NewBaseHandler(nil).Logger.Warn("audit forwarder: send failed, will retry", "forwarder", fwd.Name, "error", err)
			return
		}

		for _, r := range batch {
			cur.Sent[r.ID] = r.Time
			if r.Time.After(cur.Time) {
				cur.Time = r.Time.UTC()
			}
		}
		cutoff := cur.Time.Add(-forwardOverlap)
		for id, t := range cur.Sent {
			if t.Before(cutoff) {
				delete(cur.Sent, id)
			}
		}
		since = cur.Time.Add(-forwardOverlap)
		raw, _ := json.Marshal(cur)
		if err := s.SetAuditForwarderCursor(ctx, fwd.ID, string(raw)); err != nil {
			NewBaseHandler(nil).Logger.Warn("audit forwarder: save position", "forwarder", fwd.Name, "error", err)
			return
		}
		if len(batch) < forwardBatch {
			return
		}
	}
}

func sendAuditBatch(ctx context.Context, client *http.Client, fwd store.AuditForwarder, batch []store.AuditRecord) error {
	entries := make([]utils.AuditEntry, len(batch))
	for i, r := range batch {
		entries[i] = r.AuditEntry
	}
	var body []byte
	contentType := "application/json"
	if fwd.Format == "cef" {
		body = encodeCEF(entries)
		contentType = "text/plain; charset=utf-8"
	} else {
		body, _ = json.Marshal(map[string]any{
			"forwarder": fwd.Name,
			"timestamp": time.Now().UTC(),
			"events":    entries,
		})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fwd.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("receiver answered %s", resp.Status)
	}
	return nil
}

func encodeCEF(entries []utils.AuditEntry) []byte {
	var buf bytes.Buffer
	for _, e := range entries {
		outcome := e.Outcome
		if outcome == "" {
			outcome = "success"
		}
		line := fmt.Sprintf("CEF:0|Scutum|Scutum|1.0|%s|%s|5|src=%s suser=%s outcome=%s requestMethod=%s request=%s\n",
			e.Action, e.Action, e.ClientIP, e.Actor, outcome, e.Method, e.Path)
		buf.WriteString(line)
	}
	return buf.Bytes()
}

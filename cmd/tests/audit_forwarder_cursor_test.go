package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/utils"
)

// The forwarder must send each audit entry once, oldest first, and keep
// entries it could not deliver for the next round.
func TestAuditForwarderSendsEachEntryOnce(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	var mu sync.Mutex
	var got []string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body struct {
			Events []utils.AuditEntry `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, e := range body.Events {
			got = append(got, e.Action)
		}
	}))
	defer srv.Close()

	if err := s.CreateAuditForwarder(ctx, "fwd1", "SIEM", srv.URL, "json"); err != nil {
		t.Fatal(err)
	}
	persist := func(actions ...string) {
		for _, a := range actions {
			s.PersistAudit(utils.AuditEntry{Time: time.Now().UTC(), Action: a})
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond) // PersistAudit writes asynchronously
	}
	client := &http.Client{Timeout: 5 * time.Second}

	persist("A", "B")
	handlers.ForwardAuditLogsOnce(ctx, s, client)
	handlers.ForwardAuditLogsOnce(ctx, s, client) // nothing new: sends nothing

	persist("C")
	mu.Lock()
	fail = true
	mu.Unlock()
	handlers.ForwardAuditLogsOnce(ctx, s, client) // receiver down: C is kept
	mu.Lock()
	fail = false
	mu.Unlock()
	handlers.ForwardAuditLogsOnce(ctx, s, client)

	mu.Lock()
	defer mu.Unlock()
	want := []string{"A", "B", "C"}
	if len(got) != len(want) {
		t.Fatalf("forwarded %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("forwarded %v, want %v", got, want)
		}
	}
}

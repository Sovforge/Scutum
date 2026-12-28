package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/sync"
	"scutum/cmd/internal/utils"
	"scutum/cmd/internal/webhooks"
)

type recordingSender struct {
	mu     gosync.Mutex
	events []webhooks.Event
}

func (r *recordingSender) Send(e webhooks.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recordingSender) types() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	for i, e := range r.events {
		out[i] = e.Type
	}
	return out
}

// switchableWGChecker reports a handshake age that the test can change while the healer runs.
type switchableWGChecker struct {
	mu  gosync.Mutex
	age time.Duration
}

func (c *switchableWGChecker) set(age time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.age = age
}

func (c *switchableWGChecker) PeerHandshakeAge(context.Context, string, string) (time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.age, nil
}

func (c *switchableWGChecker) ReAddPeer(context.Context, sync.WGPeer) error { return nil }

func TestHealerReportsPeerTransitions(t *testing.T) {
	var mu gosync.Mutex
	var changes []bool
	var nodeIDs []string
	checker := &switchableWGChecker{age: 10 * time.Second}
	h := sync.NewHealer(sync.HealerConfig{
		Interval:        20 * time.Millisecond,
		HandshakeMaxAge: time.Minute,
		OnPeerStateChange: func(p sync.WGPeer, online bool) {
			mu.Lock()
			defer mu.Unlock()
			changes = append(changes, online)
			nodeIDs = append(nodeIDs, p.NodeID)
		},
	}, checker)
	h.AddPeer(sync.WGPeer{NodeID: "n1", IfaceName: "wg0", PublicKey: "abc="})
	h.Start(context.Background())
	time.Sleep(70 * time.Millisecond)
	checker.set(5 * time.Minute)
	time.Sleep(70 * time.Millisecond)
	checker.set(10 * time.Second)
	time.Sleep(70 * time.Millisecond)
	h.Stop()

	mu.Lock()
	defer mu.Unlock()
	if len(changes) != 2 || changes[0] != false || changes[1] != true {
		t.Fatalf("expected [offline, online] transitions, got %v", changes)
	}
	if nodeIDs[0] != "n1" {
		t.Errorf("expected node ID n1 in callback, got %q", nodeIDs[0])
	}
}

func TestHealerNoTransitionForFirstObservation(t *testing.T) {
	called := false
	h := sync.NewHealer(sync.HealerConfig{
		Interval:          20 * time.Millisecond,
		HandshakeMaxAge:   time.Minute,
		OnPeerStateChange: func(sync.WGPeer, bool) { called = true },
	}, &switchableWGChecker{age: 5 * time.Minute})
	h.AddPeer(sync.WGPeer{IfaceName: "wg0", PublicKey: "abc="})
	h.Start(context.Background())
	time.Sleep(70 * time.Millisecond)
	h.Stop()
	if called {
		t.Error("a peer that was never seen online should not report a transition")
	}
}

func TestHealerReportsServiceRestart(t *testing.T) {
	var mu gosync.Mutex
	var restarted []string
	h := sync.NewHealer(sync.HealerConfig{
		Interval: 20 * time.Millisecond,
		OnServiceRestart: func(name string, err error) {
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				restarted = append(restarted, name)
			}
		},
	}, nil)
	h.AddService(sync.ServiceEntry{
		Name:    "svc",
		Check:   func(context.Context) error { return context.DeadlineExceeded },
		Restart: func(context.Context) error { return nil },
	})
	h.Start(context.Background())
	time.Sleep(50 * time.Millisecond)
	h.Stop()
	mu.Lock()
	defer mu.Unlock()
	if len(restarted) == 0 || restarted[0] != "svc" {
		t.Fatalf("expected a restart report for svc, got %v", restarted)
	}
}

func TestAuditHookSeesEveryEntry(t *testing.T) {
	var got []string
	utils.SetAuditHook(func(e utils.AuditEntry) { got = append(got, e.Action) })
	t.Cleanup(func() { utils.SetAuditHook(nil) })

	utils.AppendAudit(utils.AuditEntry{Action: "ROLE_DELETED"})
	utils.AppendAudit(utils.AuditEntry{Action: "CONTAINER_STARTED"})

	if len(got) != 2 || got[0] != "ROLE_DELETED" {
		t.Fatalf("expected hook to see both entries, got %v", got)
	}
	if !webhooks.IsCriticalAuditAction("ROLE_DELETED") {
		t.Error("ROLE_DELETED should be critical")
	}
	if webhooks.IsCriticalAuditAction("CONTAINER_STARTED") {
		t.Error("CONTAINER_STARTED should not be critical")
	}
}

func TestNodeCreateSendsNodeEnrolled(t *testing.T) {
	sender := &recordingSender{}
	handlers.SetWebhookSender(sender)
	t.Cleanup(func() { handlers.SetWebhookSender(nil) })

	h := handlers.NewNodeHandler(newTestStore(t))
	body := `{"name":"edge-1","type":"remote","address":"10.0.0.2:8081","public_key":"pk="}`
	w := httptest.NewRecorder()
	h.HandleCreate(w, httptest.NewRequest(http.MethodPost, "/nodes", strings.NewReader(body)))

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	types := sender.types()
	if len(types) != 1 || types[0] != webhooks.EventNodeEnrolled {
		t.Fatalf("expected one node.enrolled event, got %v", types)
	}
	if name := sender.events[0].Payload["node_name"]; name != "edge-1" {
		t.Errorf("expected node_name edge-1, got %v", name)
	}
}

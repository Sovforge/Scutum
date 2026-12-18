package tests

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

func TestParseTraceparent(t *testing.T) {
	const trace = "4bf92f3577b34da6a3ce929d0e0e4736"
	const span = "00f067aa0ba902b7"
	cases := []struct {
		in string
		ok bool
	}{
		{"00-" + trace + "-" + span + "-01", true},
		{"00-" + trace + "-" + span + "-00", true},
		{"01-" + trace + "-" + span + "-01-extra", true}, // future version, extra field
		{"00-" + trace + "-" + span + "-01-extra", false},
		{"ff-" + trace + "-" + span + "-01", false},
		{"00-" + strings.ToUpper(trace) + "-" + span + "-01", false},
		{"00-00000000000000000000000000000000-" + span + "-01", false},
		{"00-" + trace + "-0000000000000000-01", false},
		{"00-" + trace[:30] + "-" + span + "-01", false},
		{"garbage", false},
		{"", false},
	}
	for _, c := range cases {
		gotTrace, gotSpan, ok := utils.ParseTraceparent(c.in)
		if ok != c.ok {
			t.Errorf("ParseTraceparent(%q) ok = %v, want %v", c.in, ok, c.ok)
			continue
		}
		if ok && (gotTrace != trace || gotSpan != span) {
			t.Errorf("ParseTraceparent(%q) = %s,%s", c.in, gotTrace, gotSpan)
		}
	}

	v := utils.FormatTraceparent(trace, span)
	if tr, sp, ok := utils.ParseTraceparent(v); !ok || tr != trace || sp != span {
		t.Errorf("round trip of %q failed", v)
	}
}

func TestInjectTraceContext(t *testing.T) {
	h := http.Header{}
	utils.InjectTraceContext(context.Background(), h)
	if h.Get("traceparent") != "" {
		t.Error("injected a traceparent without a trace in context")
	}
	ctx := utils.WithTraceContext(context.Background(), utils.NewTraceID(), utils.NewSpanID())
	utils.InjectTraceContext(ctx, h)
	tr, sp, ok := utils.ParseTraceparent(h.Get("traceparent"))
	if !ok || tr != utils.TraceIDFromContext(ctx) || sp != utils.SpanIDFromContext(ctx) {
		t.Errorf("traceparent = %q", h.Get("traceparent"))
	}
}

// The hub relaying a request to a node (X-Target-Node) must carry its trace:
// the node sees a traceparent with the hub's trace ID whose parent is a hub
// client span, itself a child of the hub's server span.
func TestProxyPropagatesTraceContext(t *testing.T) {
	var gotTraceparent string
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		w.Write([]byte(`{}`))
	}))
	defer node.Close()

	handlers.SetProxyTLSConfig(&tls.Config{InsecureSkipVerify: true})
	t.Cleanup(func() { handlers.SetProxyTLSConfig(nil) })

	s := newTestStore(t)
	ctx := context.Background()
	if err := s.CreateNode(ctx, store.NodeRecord{
		ID: "n1", Name: "edge", Type: "remote",
		Address: strings.TrimPrefix(node.URL, "https://"), PublicKey: "pk", Status: "approved",
	}); err != nil {
		t.Fatal(err)
	}

	traceID, serverSpan := utils.NewTraceID(), utils.NewSpanID()
	req := httptest.NewRequest(http.MethodGet, "/system/stats", nil)
	req.Header.Set("X-Target-Node", "n1")
	// A traceparent from the browser must not reach the node as-is.
	req.Header.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
	req = req.WithContext(utils.WithTraceContext(req.Context(), traceID, serverSpan))
	rec := httptest.NewRecorder()

	handlers.NewSystemHandler(s, s).HandleSystemStats(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d: %s", rec.Code, rec.Body.String())
	}

	gotTrace, parent, ok := utils.ParseTraceparent(gotTraceparent)
	if !ok {
		t.Fatalf("node received traceparent %q", gotTraceparent)
	}
	if gotTrace != traceID {
		t.Errorf("node trace ID = %s, want hub's %s", gotTrace, traceID)
	}
	if parent == serverSpan {
		t.Error("node's parent is the hub server span, want a client span in between")
	}

	var client *utils.TraceEntry
	for _, e := range utils.GetTraceEntries() {
		if e.SpanID == parent {
			e := e
			client = &e
		}
	}
	if client == nil {
		t.Fatal("hub recorded no client span for the relay")
	}
	if client.Kind != "client" || client.TraceID != traceID || client.ParentSpanID != serverSpan {
		t.Errorf("client span = %+v", *client)
	}
	if client.Attributes["scutum.node_id"] != "n1" || client.Attributes["http.status_code"] != "200" {
		t.Errorf("client span attributes = %v", client.Attributes)
	}
}

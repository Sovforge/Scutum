package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// fedRunner records commands and fakes wg/ip output.
type fedRunner struct {
	cmds      []string
	failWG    bool
	handshake map[string]int64
}

func (r *fedRunner) record(name string, args []string) string {
	c := name + " " + strings.Join(args, " ")
	r.cmds = append(r.cmds, c)
	return c
}
func (r *fedRunner) Run(name string, args ...string) error {
	_, err := r.CombinedOutput(name, args...)
	return err
}
func (r *fedRunner) Output(name string, args ...string) ([]byte, error) {
	return r.CombinedOutput(name, args...)
}
func (r *fedRunner) CombinedOutput(name string, args ...string) ([]byte, error) {
	c := r.record(name, args)
	switch {
	case strings.HasPrefix(c, "ip -o addr show dev wg0"):
		return []byte("5: wg0    inet 10.100.0.1/24 scope global wg0\n"), nil
	case strings.HasPrefix(c, "wg show wg0 latest-handshakes"):
		var b strings.Builder
		for k, v := range r.handshake {
			fmt.Fprintf(&b, "%s\t%d\n", k, v)
		}
		return []byte(b.String()), nil
	case strings.HasPrefix(c, "wg set") && r.failWG && !strings.HasSuffix(c, "remove"):
		return []byte("Unable to modify interface: No such device"), errors.New("exit status 1")
	}
	return nil, nil
}
func (r *fedRunner) StdinPipe(name string, args ...string) (utils.PipeWriter, error) {
	return nil, errors.New("unused")
}
func (r *fedRunner) ran(prefix string) bool {
	for _, c := range r.cmds {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

const fedKey = "ZY7QxtE+VbXRH+G5KSBHZy2dSvyQoOWv8d17IohesBk="

func fedCreate(t *testing.T, h *handlers.FederationHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleCreate(rec, httptest.NewRequest(http.MethodPost, "/federation/peers", strings.NewReader(body)))
	return rec
}

func TestFederationInstallsRouteAndTracksStatus(t *testing.T) {
	st, err := store.New(context.Background(), ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := &fedRunner{handshake: map[string]int64{}}
	h := handlers.NewFederationHandlerWithRunner(st, r)

	rec := fedCreate(t, h, `{"name":"hub-b","wg_endpoint":"203.0.113.10:51820","wg_public_key":"`+fedKey+`","mesh_cidr":"10.200.0.0/24"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if !r.ran("wg set wg0 peer " + fedKey + " endpoint 203.0.113.10:51820 allowed-ips 10.200.0.0/24") {
		t.Fatalf("no wg set: %v", r.cmds)
	}
	if !r.ran("ip route replace 10.200.0.0/24 dev wg0") {
		t.Fatalf("no route installed: %v", r.cmds)
	}

	status := func() string {
		rec := httptest.NewRecorder()
		h.HandleList(rec, httptest.NewRequest(http.MethodGet, "/federation/peers", nil))
		var peers []store.FederationPeer
		json.Unmarshal(rec.Body.Bytes(), &peers)
		return peers[0].Status
	}
	if s := status(); s != "pending" {
		t.Fatalf("before handshake: %s", s)
	}
	r.handshake[fedKey] = time.Now().Add(-10 * time.Second).Unix()
	if s := status(); s != "connected" {
		t.Fatalf("after handshake: %s", s)
	}
	r.handshake[fedKey] = time.Now().Add(-10 * time.Minute).Unix()
	if s := status(); s != "unreachable" {
		t.Fatalf("stale handshake: %s", s)
	}

	var peers []store.FederationPeer
	peers, _ = st.ListFederationPeers(context.Background())
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/", nil)
	req.SetPathValue("id", peers[0].ID)
	h.HandleDelete(rec, req)
	if rec.Code != http.StatusNoContent || !r.ran("ip route del 10.200.0.0/24 dev wg0") || !r.ran("wg set wg0 peer "+fedKey+" remove") {
		t.Fatalf("delete: %d %v", rec.Code, r.cmds)
	}
}

func TestFederationRejectsBadPeers(t *testing.T) {
	st, err := store.New(context.Background(), ":memory:", &mockKMS{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h := handlers.NewFederationHandlerWithRunner(st, &fedRunner{})

	for name, body := range map[string]string{
		"bad key":      `{"name":"x","wg_endpoint":"203.0.113.10:51820","wg_public_key":"not-a-key","mesh_cidr":"10.200.0.0/24"}`,
		"bad endpoint": `{"name":"x","wg_endpoint":"203.0.113.10","wg_public_key":"` + fedKey + `","mesh_cidr":"10.200.0.0/24"}`,
		"bad cidr":     `{"name":"x","wg_endpoint":"203.0.113.10:51820","wg_public_key":"` + fedKey + `","mesh_cidr":"10.200.0.0"}`,
		"own mesh":     `{"name":"x","wg_endpoint":"203.0.113.10:51820","wg_public_key":"` + fedKey + `","mesh_cidr":"10.100.0.0/16"}`,
	} {
		if rec := fedCreate(t, h, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// wg fails: the peer must not be stored as if it were federated.
	h = handlers.NewFederationHandlerWithRunner(st, &fedRunner{failWG: true})
	rec := fedCreate(t, h, `{"name":"x","wg_endpoint":"203.0.113.10:51820","wg_public_key":"`+fedKey+`","mesh_cidr":"10.200.0.0/24"}`)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "No such device") {
		t.Fatalf("wg failure: %d %s", rec.Code, rec.Body)
	}
	if peers, _ := st.ListFederationPeers(context.Background()); len(peers) != 0 {
		t.Fatalf("failed peer was stored: %v", peers)
	}
}

package tests

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// fakeProbe reports fixed free capacity and running workloads per node ID.
type fakeProbe struct {
	cpu, mem  map[string]float64
	workloads map[string][]string
	down      map[string]bool
}

func (p fakeProbe) FreeCapacity(_ context.Context, n store.NodeRecord) (float64, float64, error) {
	if p.down[n.ID] {
		return 0, 0, errors.New("connection refused")
	}
	return p.cpu[n.ID], p.mem[n.ID], nil
}

func (p fakeProbe) Workloads(_ context.Context, n store.NodeRecord) ([]string, error) {
	if p.down[n.ID] {
		return nil, errors.New("connection refused")
	}
	return p.workloads[n.ID], nil
}

// placementHub: a hub, three approved remotes with labels, a pending remote
// and a node group "edge" (r1, r2).
func placementHub(t *testing.T, probe fakeProbe) (*handlers.DockerHandler, *store.Store) {
	t.Helper()
	s := newTestStore(t)
	ctx := context.Background()
	s.SetInstallType(ctx, store.InstallHub)
	for _, n := range []store.NodeRecord{
		{ID: "hub", Name: "hub", Type: "hub", Address: "10.0.0.1:8080", PublicKey: "h", Status: "approved"},
		{ID: "r1", Name: "r1", Type: "remote", Address: "10.0.0.2:8081", PublicKey: "a", Status: "approved"},
		{ID: "r2", Name: "r2", Type: "remote", Address: "10.0.0.3:8081", PublicKey: "b", Status: "approved"},
		{ID: "r3", Name: "r3", Type: "remote", Address: "10.0.0.4:8081", PublicKey: "c", Status: "approved"},
		{ID: "r4", Name: "r4", Type: "remote", Address: "10.0.0.5:8081", PublicKey: "d", Status: "pending"},
	} {
		if err := s.CreateNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	s.SetNodeLabels(ctx, "r1", map[string]string{"region": "eu", "gpu": "true"})
	s.SetNodeLabels(ctx, "r2", map[string]string{"region": "eu"})
	s.SetNodeLabels(ctx, "r3", map[string]string{"region": "us"})
	s.SetNodeLabels(ctx, "r4", map[string]string{"region": "eu"})
	s.CreateNodeGroup(ctx, "g1", "edge", "")
	s.AddNodeToGroup(ctx, "g1", "r1")
	s.AddNodeToGroup(ctx, "g1", "r2")

	h := handlers.NewDockerHandler(s, s)
	h.SetPlacementStore(s)
	h.SetNodeProbe(probe)
	return h, s
}

func idleProbe() fakeProbe {
	all := map[string]float64{"hub": 80, "r1": 80, "r2": 80, "r3": 80, "r4": 80}
	return fakeProbe{cpu: all, mem: all, workloads: map[string][]string{}}
}

type placementResp struct {
	Placement struct {
		Selected   int
		Candidates []struct {
			NodeID  string   `json:"node_id"`
			Status  string   `json:"status"`
			Reasons []string `json:"reasons"`
		}
	}
	Deployments []struct {
		NodeID string `json:"node_id"`
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
	}
}

func dryRun(t *testing.T, h *handlers.DockerHandler, body string) (int, placementResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/docker/placement/dry-run", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.HandlePlacementDryRun(rec, req)
	var resp placementResp
	json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp
}

func statuses(r placementResp) map[string]string {
	out := map[string]string{}
	for _, c := range r.Placement.Candidates {
		out[c.NodeID] = c.Status
	}
	return out
}

func wantStatuses(t *testing.T, r placementResp, want map[string]string) {
	t.Helper()
	got := statuses(r)
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %s, want %s (all: %v; candidates %+v)", id, got[id], w, got, r.Placement.Candidates)
		}
	}
}

func TestPlacementLabelsAndPreference(t *testing.T) {
	h, _ := placementHub(t, idleProbe())
	code, r := dryRun(t, h, `{"name":"web","placement":{"require_labels":{"region":"eu"},"prefer_labels":{"gpu":"true"}}}`)
	if code != http.StatusOK {
		t.Fatalf("dry run: %d", code)
	}
	wantStatuses(t, r, map[string]string{"r1": "selected", "r2": "eligible", "r3": "skipped", "r4": "skipped", "hub": "skipped"})
	for _, c := range r.Placement.Candidates {
		if c.NodeID == "r3" && !strings.Contains(strings.Join(c.Reasons, ";"), "region=us, required eu") {
			t.Errorf("r3 reasons = %v", c.Reasons)
		}
	}
}

func TestPlacementReplicasAndGroups(t *testing.T) {
	h, _ := placementHub(t, idleProbe())
	_, r := dryRun(t, h, `{"name":"web","placement":{"replicas":5,"groups":["edge"]}}`)
	wantStatuses(t, r, map[string]string{"r1": "selected", "r2": "selected", "r3": "skipped", "hub": "skipped"})
	if r.Placement.Selected != 2 {
		t.Errorf("selected %d, want 2", r.Placement.Selected)
	}
	if code, _ := dryRun(t, h, `{"name":"web","placement":{"groups":["nope"]}}`); code != http.StatusBadRequest {
		t.Errorf("unknown group: %d, want 400", code)
	}
}

func TestPlacementResources(t *testing.T) {
	p := idleProbe()
	p.cpu["r1"] = 30
	p.mem["r2"] = 10
	p.down = map[string]bool{"r3": true}
	h, _ := placementHub(t, p)
	_, r := dryRun(t, h, `{"name":"web","placement":{"node_types":["remote"],"min_free_cpu_percent":50,"min_free_memory_percent":20,"replicas":3}}`)
	wantStatuses(t, r, map[string]string{"r1": "skipped", "r2": "skipped", "r3": "skipped", "hub": "skipped"})
	if r.Placement.Selected != 0 {
		t.Errorf("selected %d", r.Placement.Selected)
	}
}

func TestPlacementAffinityAndStickiness(t *testing.T) {
	p := idleProbe()
	p.workloads = map[string][]string{"r2": {"db", "web"}, "r3": {"cache"}}
	h, _ := placementHub(t, p)

	_, r := dryRun(t, h, `{"name":"api","placement":{"node_types":["remote"],"anti_affinity":["db"],"replicas":3}}`)
	wantStatuses(t, r, map[string]string{"r1": "selected", "r2": "skipped", "r3": "selected"})

	_, r = dryRun(t, h, `{"name":"api","placement":{"affinity":["db"]}}`)
	wantStatuses(t, r, map[string]string{"r2": "selected", "r1": "skipped", "r3": "skipped"})

	// Redeploying "web" prefers the node that already runs it.
	_, r = dryRun(t, h, `{"name":"web","placement":{"node_types":["remote"]}}`)
	wantStatuses(t, r, map[string]string{"r2": "selected"})
}

func TestPlacementOnlyOnHub(t *testing.T) {
	h, s := placementHub(t, idleProbe())
	s.SetInstallType(context.Background(), store.InstallRemote)
	if code, _ := dryRun(t, h, `{"name":"web"}`); code != http.StatusNotImplemented {
		t.Errorf("on a remote: %d, want 501", code)
	}
}

// A placed deploy dispatches the Compose file, under the workload's project
// name, to the selected remote node and records the placement.
func TestPlacedDeployDispatchesAndRecordsHistory(t *testing.T) {
	var gotPath, gotBody string
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		json.NewEncoder(w).Encode(map[string]string{"output": "started"})
	}))
	defer node.Close()
	handlers.SetProxyTLSConfig(&tls.Config{InsecureSkipVerify: true})
	t.Cleanup(func() { handlers.SetProxyTLSConfig(nil) })

	h, s := placementHub(t, idleProbe())
	ctx := context.Background()
	r1, _ := s.GetNode(ctx, "r1")
	s.DeleteNode(ctx, "r1")
	r1.Address = strings.TrimPrefix(node.URL, "https://")
	s.CreateNode(ctx, r1)
	s.SetNodeLabels(ctx, "r1", map[string]string{"region": "eu", "gpu": "true"})

	body := `{"name":"web","compose":"services:\n  web:\n    image: nginx\n","placement":{"prefer_labels":{"gpu":"true"},"node_types":["remote"]}}`
	req := httptest.NewRequest(http.MethodPost, "/docker/deploy-compose", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.HandleDeployCompose(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
	}
	var resp placementResp
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Deployments) != 1 || resp.Deployments[0].NodeID != "r1" || !resp.Deployments[0].OK {
		t.Fatalf("deployments = %+v", resp.Deployments)
	}
	if gotPath != "/api/docker/deploy-compose?project=web" || !strings.Contains(gotBody, "image: nginx") {
		t.Errorf("node got %s with %q", gotPath, gotBody)
	}

	hist := httptest.NewRecorder()
	h.HandlePlacementHistory(hist, httptest.NewRequest(http.MethodGet, "/docker/placement/history?workload=web", nil))
	var entries []struct {
		Workload string `json:"workload"`
		DryRun   bool   `json:"dry_run"`
		Result   placementResp
	}
	json.Unmarshal(hist.Body.Bytes(), &entries)
	if len(entries) != 1 || entries[0].Workload != "web" || entries[0].DryRun || len(entries[0].Result.Deployments) != 1 {
		t.Errorf("history = %s", hist.Body.String())
	}

	// Nothing matches: 409, nothing deployed.
	gotPath = ""
	req = httptest.NewRequest(http.MethodPost, "/docker/deploy-compose",
		strings.NewReader(`{"name":"web","compose":"services: {}","placement":{"require_labels":{"region":"mars"}}}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.HandleDeployCompose(rec, req)
	if rec.Code != http.StatusConflict || gotPath != "" {
		t.Errorf("no match: %d, node called with %q", rec.Code, gotPath)
	}
}

// A raw YAML deploy with ?project= runs Compose under that project name.
func TestComposeProjectName(t *testing.T) {
	bin := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "calls")
	os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >> "+logFile+"\n"), 0o755)
	t.Setenv("PATH", bin)
	sock := filepath.Join(t.TempDir(), "docker.sock")
	os.WriteFile(sock, nil, 0o600)
	orig := utils.DockerSocketPath
	utils.DockerSocketPath = sock
	t.Cleanup(func() { utils.DockerSocketPath = orig })

	s := newTestStore(t)
	h := handlers.NewDockerHandler(s, s)
	for _, c := range []struct {
		query string
		code  int
	}{{"?project=web", http.StatusOK}, {"?project=Bad%20Name", http.StatusBadRequest}} {
		rec := httptest.NewRecorder()
		h.HandleDeployCompose(rec, httptest.NewRequest(http.MethodPost, "/docker/deploy-compose"+c.query, bytes.NewReader([]byte("services: {}\n"))))
		if rec.Code != c.code {
			t.Errorf("%s: %d, want %d: %s", c.query, rec.Code, c.code, rec.Body.String())
		}
	}
	got, _ := os.ReadFile(logFile)
	if !strings.Contains(string(got), " -p web up -d") {
		t.Errorf("docker invoked as %q", got)
	}
}

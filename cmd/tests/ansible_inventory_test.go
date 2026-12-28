package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// ansibleTestHub is a hub with: itself, two approved remotes (one sharing a
// name), a pending remote, labels and a node group.
func ansibleTestHub(t *testing.T) (*handlers.AnsibleHandler, *store.Store) {
	t.Helper()
	s := newTestStore(t)
	ctx := context.Background()
	cfg, _ := json.Marshal(utils.InterfaceConfig{Name: "wg0", Address: "10.100.5.1/24", Port: 51820})
	s.SetSecret(ctx, "wg0_config", cfg)
	mk := func(n store.NodeRecord, allowed string) {
		t.Helper()
		if err := s.CreateNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if allowed != "" {
			s.UpsertWGPeer(ctx, store.WGPeerRecord{NodeID: n.ID, Endpoint: "203.0.113.9:51820", AllowedIPs: allowed})
		}
	}
	mk(store.NodeRecord{ID: "hub", Name: "hub", Type: "hub", Address: "203.0.113.1:8080", PublicKey: "h", Status: "approved"}, "")
	mk(store.NodeRecord{ID: "n1aaaaaaaa", Name: "edge 1", Type: "remote", Address: "10.100.5.2:8081", PublicKey: "a", Status: "approved"}, "10.100.5.2/32")
	mk(store.NodeRecord{ID: "n2bbbbbbbb", Name: "edge 1", Type: "remote", Address: "198.51.100.7:8081", PublicKey: "b", Status: "approved"}, "10.100.5.3/32")
	mk(store.NodeRecord{ID: "n3cccccccc", Name: "waiting", Type: "remote", Address: "10.100.5.4:8081", PublicKey: "c", Status: "pending"}, "10.100.5.4/32")
	s.SetNodeLabels(ctx, "n1aaaaaaaa", map[string]string{"region": "eu", "ansible_user": "pi", "Role": "Web-Server"})
	s.CreateNodeGroup(ctx, "g1", "Edge Devices", "")
	s.AddNodeToGroup(ctx, "g1", "n1aaaaaaaa")
	s.AddNodeToGroup(ctx, "g1", "n3cccccccc")
	return handlers.NewAnsibleHandler(s), s
}

func getInventory(t *testing.T, h *handlers.AnsibleHandler) map[string]json.RawMessage {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleInventory(rec, httptest.NewRequest(http.MethodGet, "/ansible/inventory", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("inventory: %d %s", rec.Code, rec.Body.String())
	}
	var inv map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil {
		t.Fatal(err)
	}
	return inv
}

func groupHosts(t *testing.T, inv map[string]json.RawMessage, name string) []string {
	t.Helper()
	var g struct{ Hosts []string }
	json.Unmarshal(inv[name], &g)
	return g.Hosts
}

func TestAnsibleInventory(t *testing.T) {
	h, _ := ansibleTestHub(t)
	inv := getInventory(t, h)

	var meta struct {
		Hostvars map[string]map[string]any `json:"hostvars"`
	}
	json.Unmarshal(inv["_meta"], &meta)
	hosts := make([]string, 0, len(meta.Hostvars))
	for k := range meta.Hostvars {
		hosts = append(hosts, k)
	}
	sort.Strings(hosts)
	// Pending node left out; duplicate names made unique; spaces made safe.
	if want := []string{"edge-1", "edge-1-n2bbbbbb", "hub"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("hosts = %v, want %v", hosts, want)
	}

	// ansible_host is always the mesh IP, never the public address.
	for host, want := range map[string]string{"hub": "10.100.5.1", "edge-1": "10.100.5.2", "edge-1-n2bbbbbb": "10.100.5.3"} {
		if got := meta.Hostvars[host]["ansible_host"]; got != want {
			t.Errorf("%s ansible_host = %v, want %s", host, got, want)
		}
	}
	e1 := meta.Hostvars["edge-1"]
	if e1["ansible_user"] != "pi" || e1["region"] != "eu" || e1["role"] != "Web-Server" || e1["scutum_node_id"] != "n1aaaaaaaa" {
		t.Errorf("edge-1 vars = %v", e1)
	}

	for group, want := range map[string][]string{
		"scutum_hubs":     {"hub"},
		"scutum_remotes":  {"edge-1", "edge-1-n2bbbbbb"},
		"edge_devices":    {"edge-1"}, // pending member left out
		"region_eu":       {"edge-1"},
		"role_web_server": {"edge-1"},
	} {
		if got := groupHosts(t, inv, group); !reflect.DeepEqual(got, want) {
			t.Errorf("group %s = %v, want %v", group, got, want)
		}
	}
	var all struct{ Children []string }
	json.Unmarshal(inv["all"], &all)
	if !reflect.DeepEqual(all.Children, []string{"edge_devices", "region_eu", "role_web_server", "scutum_hubs", "scutum_remotes"}) {
		t.Errorf("all.children = %v", all.Children)
	}
}

// The downloadable script runs and prints the inventory it fetched with the
// API key, and handles --host.
func TestAnsibleInventoryScript(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	h, _ := ansibleTestHub(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.HandleInventory(w, r)
	}))
	defer srv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ansible/inventory.py", nil)
	req.Host = "hub.example.com:8443"
	h.HandleInventoryScript(rec, req)
	script := rec.Body.String()
	if !strings.Contains(script, `DEFAULT_URL = "https://hub.example.com:8443/api/ansible/inventory"`) {
		t.Fatalf("script doesn't carry the hub URL:\n%s", script[:300])
	}
	path := filepath.Join(t.TempDir(), "scutum_inventory.py")
	os.WriteFile(path, []byte(script), 0o755)

	cmd := exec.Command("python3", path, "--list")
	cmd.Env = append(os.Environ(), "SCUTUM_API_KEY=test-key", "SCUTUM_URL="+srv.URL+"/api/ansible/inventory", "SCUTUM_INSECURE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	var inv map[string]any
	if err := json.Unmarshal(out, &inv); err != nil || inv["_meta"] == nil {
		t.Fatalf("script output isn't an inventory: %v\n%s", err, out)
	}
	if out, _ := exec.Command("python3", path, "--host", "edge-1").Output(); strings.TrimSpace(string(out)) != "{}" {
		t.Errorf("--host = %q", out)
	}

	// A forged Host header doesn't end up in the script.
	req = httptest.NewRequest(http.MethodGet, "/ansible/inventory.py", nil)
	req.Host = `evil"; import os #`
	rec = httptest.NewRecorder()
	h.HandleInventoryScript(rec, req)
	if strings.Contains(rec.Body.String(), "import os #") {
		t.Error("Host header injected into the script")
	}
}

//go:build e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// A hub and two Remotes joined with one-time tokens: the mesh comes up,
// requests reach Remotes through the hub, network policies are enforced,
// and the healer rebuilds a lost WireGuard interface. Webhooks report it.
func TestMesh(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	recv := newReceiver(t)

	hub := env.Start("hub", NodeOpts{})
	hub.SetupHub()
	hub.Admin.MustDo(t, "POST", "/webhooks", map[string]any{
		"name": "e2e", "url": recv.URL + "/hook",
		"events": []string{"node.enrolled", "healer.service_restart", "webhook.test"},
	}, nil, 200, 201)

	r1 := env.Start("r1", NodeOpts{})
	r1.SetupRemote(hub)
	r2 := env.Start("r2", NodeOpts{})
	r2.SetupRemote(hub)

	t.Run("tunnels", func(t *testing.T) {
		for _, r := range []*Node{r1, r2} {
			r := r
			waitFor(t, 60*time.Second, r.Short+" reaches the hub over the mesh", func() (bool, string) {
				return r.Ping(hub.MeshIP()), ""
			})
		}
		waitFor(t, 180*time.Second, "r1 reaches r2 (direct or relayed)", func() (bool, string) {
			return r1.Ping(r2.MeshIP()), ""
		})
	})

	t.Run("enrolled webhook", func(t *testing.T) {
		waitFor(t, 30*time.Second, "two node.enrolled webhooks", func() (bool, string) {
			n := 0
			for _, e := range recv.Events("/hook") {
				if e == "node.enrolled" {
					n++
				}
			}
			return n >= 2, strings.Join(recv.Events("/hook"), ",")
		})
	})

	t.Run("requests through the hub", func(t *testing.T) {
		id := hub.NodeID(t, r1)
		var stats map[string]any
		hub.Admin.WithHeader("X-Target-Node", id).MustDo(t, "GET", "/system/stats", nil, &stats, 200)
		if _, ok := stats["cpu_percent"]; !ok {
			t.Fatalf("proxied stats: %v", stats)
		}
	})

	t.Run("network policy", func(t *testing.T) {
		r1ID, r2ID := hub.NodeID(t, r1), hub.NodeID(t, r2)
		var pol struct {
			ID string `json:"id"`
		}
		hub.Admin.MustDo(t, "POST", "/network/policies", map[string]any{
			"name": "deny r1 to r2 ping", "action": "deny", "protocol": "icmp", "priority": 10,
			"src_type": "node", "src_id": r1ID, "dst_type": "node", "dst_id": r2ID,
		}, &pol, 200, 201)
		waitFor(t, 90*time.Second, "r1 -> r2 ping blocked", func() (bool, string) {
			return !r1.Ping(r2.MeshIP()), ""
		})
		// One direction only: r2 can still ping r1 (replies pass).
		waitFor(t, 30*time.Second, "r2 -> r1 ping still allowed", func() (bool, string) {
			return r2.Ping(r1.MeshIP()), ""
		})
		hub.Admin.MustDo(t, "DELETE", "/network/policies/"+pol.ID, nil, nil, 200, 204)
		waitFor(t, 90*time.Second, "r1 -> r2 ping allowed after delete", func() (bool, string) {
			return r1.Ping(r2.MeshIP()), ""
		})
	})

	t.Run("healer rebuilds wg0", func(t *testing.T) {
		if out, err := hub.Exec("ip", "link", "del", "wg0"); err != nil {
			t.Fatalf("delete wg0: %v %s", err, out)
		}
		waitFor(t, 90*time.Second, "wg0 back on the hub", func() (bool, string) {
			_, err := hub.Exec("ip", "link", "show", "wg0")
			return err == nil, ""
		})
		waitFor(t, 30*time.Second, "healer.service_restart webhook", func() (bool, string) {
			return contains(recv.Events("/hook"), "healer.service_restart"), strings.Join(recv.Events("/hook"), ",")
		})
		waitFor(t, 90*time.Second, "r1 reaches the hub again", func() (bool, string) {
			return r1.Ping(hub.MeshIP()), ""
		})
	})
}

// With "require approval", a joining Remote gets no tunnel until approved.
func TestNodeApproval(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	hub := env.Start("hub", NodeOpts{})
	hub.SetupHub()

	var settings map[string]any
	hub.Admin.MustDo(t, "GET", "/settings", nil, &settings, 200)
	settings["NodeRequireApproval"] = true
	hub.Admin.MustDo(t, "PUT", "/settings", settings, nil, 200)

	r1 := env.Start("r1", NodeOpts{})
	r1.SetupRemote(hub)
	r2 := env.Start("r2", NodeOpts{})
	r2.SetupRemote(hub)

	type node struct {
		ID, Address, Status string
	}
	pending := func() map[string]node {
		var nodes []struct {
			ID      string `json:"id"`
			Address string `json:"address"`
			Status  string `json:"status"`
		}
		hub.Admin.MustDo(t, "GET", "/nodes", nil, &nodes, 200)
		out := map[string]node{}
		for _, n := range nodes {
			out[n.Address] = node{n.ID, n.Address, n.Status}
		}
		return out
	}
	id := func(n *Node) string {
		for addr, nd := range pending() {
			if strings.HasPrefix(addr, n.MeshIP()+":") {
				if nd.Status != "pending" {
					t.Fatalf("%s joined as %q, want pending", n.Short, nd.Status)
				}
				return nd.ID
			}
		}
		t.Fatalf("%s not listed", n.Short)
		return ""
	}
	r1ID, r2ID := id(r1), id(r2)

	time.Sleep(10 * time.Second)
	if r1.Ping(hub.MeshIP()) {
		t.Fatal("pending node has a working tunnel")
	}

	hub.Admin.MustDo(t, "POST", "/nodes/"+r1ID+"/approve", nil, nil, 200)
	hub.Admin.MustDo(t, "POST", "/nodes/"+r2ID+"/reject", nil, nil, 200)
	waitFor(t, 60*time.Second, "approved node reaches the hub", func() (bool, string) {
		return r1.Ping(hub.MeshIP()), ""
	})
	time.Sleep(5 * time.Second)
	if r2.Ping(hub.MeshIP()) {
		t.Error("rejected node reaches the hub")
	}
	if out, _ := hub.Exec("wg", "show", "wg0", "allowed-ips"); strings.Contains(out, r2.MeshIP()+"/32") {
		t.Errorf("rejected node is still a WireGuard peer: %s", out)
	}
}

// With CA_CERT_FILE every client, other nodes included, needs a certificate
// from the CA. Join tokens are unavailable, so the Remote is enrolled by
// hand, and the hub must still reach it.
func TestMTLS(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	hub := env.Start("hub", NodeOpts{MTLS: true})
	hub.SetupHub()

	// Without a client certificate the TLS handshake fails.
	plain := hub.Anon()
	plain.HTTP.Transport.(*http.Transport).TLSClientConfig.Certificates = nil
	if _, _, err := plain.Do("GET", "/setup/status", nil, nil); err == nil {
		t.Fatal("request without a client certificate was accepted")
	}

	hub.Admin.MustDo(t, "POST", "/nodes/join-tokens", map[string]any{"hub_url": "https://hub:8443"}, nil, 409)

	var hubKey struct {
		HMACKey string `json:"hmac_key"`
	}
	hub.Admin.MustDo(t, "GET", "/network/hub-key", nil, &hubKey, 200)
	hubWG, _ := hub.Setup["wireguard"].(map[string]any)

	r1 := env.Start("r1", NodeOpts{MTLS: true})
	r1.setup(map[string]any{"install_type": "remote", "wireguard": map[string]any{
		"listen_port": 51820, "address": "10.100.0.2/24",
		"hub_endpoint": "hub:51820", "hub_public_key": hubWG["public_key"], "hub_allowed_ips": "10.100.0.0/24",
		"hub_hmac_key": hubKey.HMACKey, "hub_api_address": "10.100.0.1:" + apiPort,
	}})
	r1WG, _ := r1.Setup["wireguard"].(map[string]any)

	var created struct {
		ID string `json:"id"`
	}
	hub.Admin.MustDo(t, "POST", "/nodes", map[string]any{"name": "r1", "type": "remote", "address": "10.100.0.2:" + apiPort, "public_key": r1WG["public_key"]}, &created, 200, 201)
	hub.Admin.MustDo(t, "POST", "/network/peer", map[string]any{"public_key": r1WG["public_key"], "endpoint": "r1:51820", "allowed_ips": "10.100.0.2/32", "node_id": created.ID}, nil, 200)

	waitFor(t, 60*time.Second, "tunnel to the manually enrolled Remote", func() (bool, string) {
		return hub.Ping("10.100.0.2"), ""
	})
	waitFor(t, 30*time.Second, "hub reaches the Remote's API under mTLS", func() (bool, string) {
		st, body, err := hub.Admin.WithHeader("X-Target-Node", created.ID).Do("GET", "/system/stats", nil, nil)
		if err != nil {
			return false, err.Error()
		}
		return st == 200, body
	})
}

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"text/template"

	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// Ansible dynamic inventory
//
// Scutum exposes its nodes as an Ansible dynamic inventory so operators can
// run their own playbooks against them over the mesh. Scutum never runs
// playbooks itself; it is only the source of truth for the inventory.

type ansibleStore interface {
	ListNodes(ctx context.Context) ([]store.NodeRecord, error)
	ListWGPeers(ctx context.Context) ([]store.WGPeerRecord, error)
	ListNodeGroups(ctx context.Context) ([]store.NodeGroup, error)
	ListNodesInGroup(ctx context.Context, groupID string) ([]store.NodeRecord, error)
	GetNodeLabels(ctx context.Context, nodeID string) (map[string]string, error)
	GetSecret(ctx context.Context, key string) ([]byte, error)
}

type AnsibleHandler struct {
	store ansibleStore
}

func NewAnsibleHandler(s ansibleStore) *AnsibleHandler {
	return &AnsibleHandler{store: s}
}

// AnsibleGroup is one group in the inventory.
type AnsibleGroup struct {
	Hosts    []string       `json:"hosts,omitempty"`
	Children []string       `json:"children,omitempty"`
	Vars     map[string]any `json:"vars,omitempty"`
}

// HandleInventory is GET /ansible/inventory: the standard Ansible
// dynamic-inventory JSON (`--list` output), with every host's vars in
// _meta.hostvars so Ansible never needs to call `--host`.
func (h *AnsibleHandler) HandleInventory(w http.ResponseWriter, r *http.Request) {
	inv, err := h.BuildInventory(r.Context())
	if err != nil {
		handlerInternalErr(w, r, "build ansible inventory", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(inv)
}

// BuildInventory assembles the inventory. Groups:
//
//   - scutum_hubs / scutum_remotes by node type;
//   - one group per node group, named after it;
//   - one group per label, "<key>_<value>" (e.g. region_eu).
//
// Hosts are approved nodes with a known mesh (WireGuard) address, which is
// their ansible_host. Labels become host vars; labels named ansible_* (e.g.
// ansible_user, ansible_port) are passed through as Ansible connection vars
// and don't form groups.
func (h *AnsibleHandler) BuildInventory(ctx context.Context) (map[string]any, error) {
	nodes, err := h.store.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	peers, err := h.store.ListWGPeers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list peers: %w", err)
	}
	peerIP := map[string]string{}
	for _, p := range peers {
		if ip := singleHostIP(p.AllowedIPs); ip != "" {
			peerIP[p.NodeID] = ip
		}
	}
	hubIP := h.ownMeshIP(ctx)

	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	hostvars := map[string]map[string]any{}
	hostOf := map[string]string{} // node ID -> inventory host name
	used := map[string]bool{}
	groups := map[string]*AnsibleGroup{}
	addTo := func(group, host string) {
		g := groups[group]
		if g == nil {
			g = &AnsibleGroup{}
			groups[group] = g
		}
		g.Hosts = append(g.Hosts, host)
	}

	for _, n := range nodes {
		if n.Status == "pending" {
			continue // no tunnel until approved
		}
		meshIP := peerIP[n.ID]
		if meshIP == "" && n.Type == "hub" {
			meshIP = hubIP
		}
		if meshIP == "" {
			meshIP = addressIP(n.Address)
		}
		if meshIP == "" {
			continue // not reachable over the mesh
		}

		host := inventoryHostName(n, used)
		used[host] = true
		hostOf[n.ID] = host

		labels, err := h.store.GetNodeLabels(ctx, n.ID)
		if err != nil {
			return nil, fmt.Errorf("labels of node %s: %w", n.ID, err)
		}
		vars := map[string]any{
			"ansible_host":     meshIP,
			"scutum_node_id":   n.ID,
			"scutum_node_name": n.Name,
			"scutum_node_type": n.Type,
			"scutum_mesh_ip":   meshIP,
			"scutum_labels":    labels,
		}
		for k, v := range labels {
			if name := ansibleIdentifier(k); name != "" && name != "ansible_host" {
				if _, taken := vars[name]; !taken {
					vars[name] = v
				}
			}
			// ansible_* labels are connection settings, not groupings.
			if strings.HasPrefix(ansibleIdentifier(k), "ansible_") {
				continue
			}
			if g := ansibleIdentifier(k + "_" + v); g != "" {
				addTo(g, host)
			}
		}
		hostvars[host] = vars

		switch n.Type {
		case "hub":
			addTo("scutum_hubs", host)
		case "remote":
			addTo("scutum_remotes", host)
		}
	}

	nodeGroups, err := h.store.ListNodeGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("list node groups: %w", err)
	}
	for _, ng := range nodeGroups {
		name := ansibleIdentifier(ng.Name)
		if name == "" {
			continue
		}
		members, err := h.store.ListNodesInGroup(ctx, ng.ID)
		if err != nil {
			return nil, fmt.Errorf("members of group %s: %w", ng.ID, err)
		}
		if groups[name] == nil {
			groups[name] = &AnsibleGroup{}
		}
		for _, m := range members {
			if host, ok := hostOf[m.ID]; ok {
				groups[name].Hosts = append(groups[name].Hosts, host)
			}
		}
	}

	inv := map[string]any{}
	var children []string
	for name, g := range groups {
		if name == "all" || name == "ungrouped" || name == "_meta" {
			continue // reserved by Ansible
		}
		g.Hosts = uniqueSorted(g.Hosts)
		inv[name] = g
		children = append(children, name)
	}
	sort.Strings(children)
	var allHosts []string
	for host := range hostvars {
		allHosts = append(allHosts, host)
	}
	sort.Strings(allHosts)
	inv["all"] = AnsibleGroup{Hosts: allHosts, Children: children}
	inv["_meta"] = map[string]any{"hostvars": hostvars}
	return inv, nil
}

// ownMeshIP is this node's own WireGuard address, from its saved interface
// config.
func (h *AnsibleHandler) ownMeshIP(ctx context.Context) string {
	raw, err := h.store.GetSecret(ctx, "wg0_config")
	if err != nil {
		return ""
	}
	var cfg utils.InterfaceConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return ""
	}
	if p, err := netip.ParsePrefix(strings.TrimSpace(cfg.Address)); err == nil {
		return p.Addr().String()
	}
	return addressIP(cfg.Address)
}

// singleHostIP returns the address of the first single-host prefix (/32 or
// /128) in a comma-separated AllowedIPs list: a node's own mesh address.
func singleHostIP(allowedIPs string) string {
	for _, part := range strings.Split(allowedIPs, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err == nil && p.IsSingleIP() {
			return p.Addr().String()
		}
	}
	return ""
}

// addressIP returns the IP of a host or host:port address, or "" when the
// host isn't an IP.
func addressIP(addr string) string {
	host := strings.TrimSpace(addr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if i := strings.IndexByte(host, '/'); i != -1 {
		host = host[:i]
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return ""
}

var nonHostChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// inventoryHostName is the node's name made safe for an inventory, made
// unique with a short node ID when two nodes share a name.
func inventoryHostName(n store.NodeRecord, used map[string]bool) string {
	name := strings.Trim(nonHostChars.ReplaceAllString(n.Name, "-"), "-.")
	if name == "" {
		name = "node"
	}
	if !used[name] {
		return name
	}
	id := n.ID
	if len(id) > 8 {
		id = id[:8]
	}
	return name + "-" + id
}

var nonIdentChars = regexp.MustCompile(`[^a-z0-9_]+`)

// ansibleIdentifier turns s into a valid Ansible group or variable name:
// lowercase letters, digits and underscores, not starting with a digit.
func ansibleIdentifier(s string) string {
	id := strings.Trim(nonIdentChars.ReplaceAllString(strings.ToLower(s), "_"), "_")
	if id == "" {
		return ""
	}
	if id[0] >= '0' && id[0] <= '9' {
		id = "_" + id
	}
	return id
}

func uniqueSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// HandleInventoryScript is GET /ansible/inventory.py: a dynamic-inventory
// script for `ansible -i`, preset with this hub's URL. It reads the API key
// from SCUTUM_API_KEY.
func (h *AnsibleHandler) HandleInventoryScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="scutum_inventory.py"`)
	host := r.Host
	if !validHostHeader.MatchString(host) {
		host = "your-hub:8080" // never put an odd Host header into a script
	}
	inventoryScript.Execute(w, map[string]string{"URL": "https://" + host + "/api/ansible/inventory"}) //nolint:errcheck
}

var validHostHeader = regexp.MustCompile(`^[A-Za-z0-9.\-]+(:[0-9]{1,5})?$|^\[[0-9A-Fa-f:.]+\](:[0-9]{1,5})?$`)

var inventoryScript = template.Must(template.New("inventory").Parse(`#!/usr/bin/env python3
"""Ansible dynamic inventory for Scutum.

Usage:
    export SCUTUM_API_KEY=<API key from the Scutum UI>
    ansible-inventory -i scutum_inventory.py --list
    ansible-playbook -i scutum_inventory.py site.yml

Environment:
    SCUTUM_API_KEY   API key (required)
    SCUTUM_URL       inventory URL (default: {{.URL}})
    SCUTUM_CA_FILE   CA certificate to verify the hub's TLS certificate
    SCUTUM_INSECURE  set to 1 to skip TLS verification (self-signed hubs)

Hosts are reached by their Scutum mesh (WireGuard) IP, so the machine running
Ansible must be on the mesh or route to it.
"""
import json
import os
import ssl
import sys
import urllib.request

DEFAULT_URL = "{{.URL}}"


def main():
    if len(sys.argv) > 1 and sys.argv[1] == "--host":
        # All host vars are in _meta.hostvars, so Ansible never needs this.
        print("{}")
        return
    key = os.environ.get("SCUTUM_API_KEY")
    if not key:
        sys.exit("SCUTUM_API_KEY is not set")
    url = os.environ.get("SCUTUM_URL", DEFAULT_URL)
    ctx = ssl.create_default_context(cafile=os.environ.get("SCUTUM_CA_FILE") or None)
    if os.environ.get("SCUTUM_INSECURE") == "1":
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
    req = urllib.request.Request(url, headers={"X-API-Key": key, "Accept": "application/json"})
    with urllib.request.urlopen(req, context=ctx, timeout=30) as resp:
        print(json.dumps(json.load(resp), indent=2))


if __name__ == "__main__":
    main()
`))

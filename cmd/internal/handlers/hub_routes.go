package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"

	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// hubRoutesSecret holds the routes last applied on an edge, so they can be
// removed when they go away and re-applied after a restart.
const hubRoutesSecret = "hub_federated_routes"

type hubRoutesStore interface {
	GetNode(ctx context.Context, id string) (store.NodeRecord, error)
	GetWGPeer(ctx context.Context, nodeID string) (store.WGPeerRecord, error)
	GetSecret(ctx context.Context, key string) ([]byte, error)
	SetSecret(ctx context.Context, key string, value []byte) error
}

// ApplyHubRoutes makes the networks in routes reachable through the hub on
// an edge: they're added to the hub peer's allowed-ips (on top of the mesh
// it was set up with) and routed through wg0. Routes from an earlier push
// that are no longer listed are removed. On a hub, which has no "hub" peer,
// it does nothing.
func ApplyHubRoutes(ctx context.Context, st hubRoutesStore, runner utils.CommandRunner, routes []string) error {
	hub, err := st.GetNode(ctx, "hub")
	if err != nil || hub.PublicKey == "" {
		return nil // not an edge
	}
	base, err := st.GetWGPeer(ctx, "hub")
	if err != nil {
		return fmt.Errorf("hub peer: %w", err)
	}

	// Never route the edge's own mesh, or anything overlapping it, away.
	own := localMeshNets(runner)
	if _, n, err := net.ParseCIDR(strings.TrimSpace(base.AllowedIPs)); err == nil {
		own = append(own, n)
	}
	var want []string
	for _, r := range routes {
		_, n, err := net.ParseCIDR(strings.TrimSpace(r))
		if err != nil {
			continue
		}
		overlaps := false
		for _, o := range own {
			if o.Contains(n.IP) || n.Contains(o.IP) {
				overlaps = true
			}
		}
		if !overlaps {
			want = append(want, n.String())
		}
	}
	sort.Strings(want)

	var prev []string
	if b, err := st.GetSecret(ctx, hubRoutesSecret); err == nil {
		json.Unmarshal(b, &prev) //nolint:errcheck
	}

	allowed := append(splitCIDRs(base.AllowedIPs), want...)
	if out, err := runner.CombinedOutput("wg", "set", "wg0", "peer", hub.PublicKey, "allowed-ips", strings.Join(allowed, ",")); err != nil {
		return fmt.Errorf("wg set hub allowed-ips: %s", strings.TrimSpace(string(out)))
	}
	keep := map[string]bool{}
	for _, c := range want {
		keep[c] = true
		if out, err := runner.CombinedOutput("ip", "route", "replace", c, "dev", "wg0"); err != nil {
			return fmt.Errorf("ip route %s: %s", c, strings.TrimSpace(string(out)))
		}
	}
	for _, c := range prev {
		if !keep[c] {
			runner.CombinedOutput("ip", "route", "del", c, "dev", "wg0") //nolint:errcheck
		}
	}
	b, _ := json.Marshal(want)
	return st.SetSecret(ctx, hubRoutesSecret, b)
}

// RestoreHubRoutes re-applies the last pushed routes after wg0 is recreated
// at startup, without waiting for the hub's next push.
func RestoreHubRoutes(ctx context.Context, st hubRoutesStore) error {
	b, err := st.GetSecret(ctx, hubRoutesSecret)
	if err != nil {
		return nil
	}
	var routes []string
	if json.Unmarshal(b, &routes) != nil || len(routes) == 0 {
		return nil
	}
	return ApplyHubRoutes(ctx, st, utils.DefaultCommandRunner, routes)
}

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sysinfo"
	"scutum/cmd/internal/utils"
)

// Workload placement
//
// A Compose deployment can carry a placement spec instead of a fixed target
// node. The hub evaluates it against every approved node and deploys the
// workload to the best `replicas` nodes. The workload's name is its Compose
// project name, which is also how affinity rules recognise it on a node.

// PlacementSpec says where a workload may run.
type PlacementSpec struct {
	// Replicas is how many nodes to deploy to (one copy per node). Default 1.
	Replicas int `json:"replicas,omitempty"`
	// NodeTypes limits placement to these node types ("hub", "remote").
	NodeTypes []string `json:"node_types,omitempty"`
	// Groups limits placement to members of any of these node groups (ID or name).
	Groups []string `json:"groups,omitempty"`
	// RequireLabels must all match exactly.
	RequireLabels map[string]string `json:"require_labels,omitempty"`
	// PreferLabels raise a node's score for each one that matches.
	PreferLabels map[string]string `json:"prefer_labels,omitempty"`
	// MinFreeCPUPercent and MinFreeMemoryPercent skip nodes with less free
	// capacity, measured at evaluation time.
	MinFreeCPUPercent    float64 `json:"min_free_cpu_percent,omitempty"`
	MinFreeMemoryPercent float64 `json:"min_free_memory_percent,omitempty"`
	// Affinity: the node must already run at least one of these workloads.
	Affinity []string `json:"affinity,omitempty"`
	// AntiAffinity: the node must not run any of these workloads.
	AntiAffinity []string `json:"anti_affinity,omitempty"`
}

// Placement statuses.
const (
	PlacementSelected = "selected" // the workload is (or would be) deployed here
	PlacementEligible = "eligible" // matches, but enough better nodes were selected
	PlacementSkipped  = "skipped"  // doesn't match the spec
)

// PlacementCandidate is one node's evaluation.
type PlacementCandidate struct {
	NodeID            string   `json:"node_id"`
	NodeName          string   `json:"node_name"`
	NodeType          string   `json:"node_type"`
	Status            string   `json:"status"`
	Score             float64  `json:"score"`
	Reasons           []string `json:"reasons,omitempty"`
	FreeCPUPercent    *float64 `json:"free_cpu_percent,omitempty"`
	FreeMemoryPercent *float64 `json:"free_memory_percent,omitempty"`
	Workloads         []string `json:"workloads,omitempty"`
}

// PlacementResult is the outcome of evaluating a spec.
type PlacementResult struct {
	Workload    string               `json:"workload"`
	Spec        PlacementSpec        `json:"spec"`
	DryRun      bool                 `json:"dry_run"`
	Candidates  []PlacementCandidate `json:"candidates"`
	Selected    int                  `json:"selected"`
	Replicas    int                  `json:"replicas"`
	EvaluatedAt time.Time            `json:"evaluated_at"`
}

type placementStore interface {
	ListNodes(ctx context.Context) ([]store.NodeRecord, error)
	GetNodeLabels(ctx context.Context, nodeID string) (map[string]string, error)
	ListNodeGroups(ctx context.Context) ([]store.NodeGroup, error)
	ListNodesInGroup(ctx context.Context, groupID string) ([]store.NodeRecord, error)
	RecordPlacement(ctx context.Context, workload string, dryRun bool, spec, result string) (store.PlacementRecord, error)
	ListPlacementHistory(ctx context.Context, workload string, limit int) ([]store.PlacementRecord, error)
	GetInstallType(ctx context.Context) (store.InstallType, error)
}

// NodeProbe reports a node's live state for placement.
type NodeProbe interface {
	// FreeCapacity returns the node's free CPU and memory, in percent.
	FreeCapacity(ctx context.Context, node store.NodeRecord) (cpu, mem float64, err error)
	// Workloads returns the Compose projects running on the node.
	Workloads(ctx context.Context, node store.NodeRecord) ([]string, error)
}

// probeTimeout bounds each node probe, so an unreachable node can't stall
// placement.
const probeTimeout = 10 * time.Second

// EvaluatePlacement scores every node against spec and selects up to
// spec.Replicas of them.
func EvaluatePlacement(ctx context.Context, ps placementStore, probe NodeProbe, workload string, spec PlacementSpec) (PlacementResult, error) {
	if spec.Replicas <= 0 {
		spec.Replicas = 1
	}
	nodes, err := ps.ListNodes(ctx)
	if err != nil {
		return PlacementResult{}, fmt.Errorf("list nodes: %w", err)
	}
	inGroups, err := groupMembers(ctx, ps, spec.Groups)
	if err != nil {
		return PlacementResult{}, err
	}
	needCapacity := spec.MinFreeCPUPercent > 0 || spec.MinFreeMemoryPercent > 0

	cands := make([]PlacementCandidate, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		cands[i] = PlacementCandidate{NodeID: n.ID, NodeName: n.Name, NodeType: n.Type}
		wg.Add(1)
		go func(i int, n store.NodeRecord) {
			defer wg.Done()
			evaluateNode(ctx, ps, probe, n, workload, spec, inGroups, needCapacity, &cands[i])
		}(i, n)
	}
	wg.Wait()

	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if (a.Status == PlacementSkipped) != (b.Status == PlacementSkipped) {
			return a.Status != PlacementSkipped
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.NodeName < b.NodeName
	})
	selected := 0
	for i := range cands {
		if cands[i].Status == PlacementSkipped {
			continue
		}
		if selected < spec.Replicas {
			cands[i].Status = PlacementSelected
			selected++
		} else {
			cands[i].Status = PlacementEligible
			cands[i].Reasons = append(cands[i].Reasons, fmt.Sprintf("matches, but %d better node(s) were selected", spec.Replicas))
		}
	}
	return PlacementResult{
		Workload: workload, Spec: spec, Candidates: cands,
		Selected: selected, Replicas: spec.Replicas, EvaluatedAt: time.Now().UTC(),
	}, nil
}

func evaluateNode(ctx context.Context, ps placementStore, probe NodeProbe, n store.NodeRecord, workload string,
	spec PlacementSpec, inGroups map[string]bool, needCapacity bool, c *PlacementCandidate) {
	skip := func(reason string) {
		c.Status = PlacementSkipped
		c.Reasons = append(c.Reasons, reason)
	}
	if n.Status == "pending" {
		skip("pending approval")
		return
	}
	if len(spec.NodeTypes) > 0 && !containsFold(spec.NodeTypes, n.Type) {
		skip(fmt.Sprintf("node type %q not in %v", n.Type, spec.NodeTypes))
		return
	}
	if inGroups != nil && !inGroups[n.ID] {
		skip(fmt.Sprintf("not in node groups %v", spec.Groups))
		return
	}

	labels, err := ps.GetNodeLabels(ctx, n.ID)
	if err != nil {
		skip("labels unavailable: " + err.Error())
		return
	}
	for _, k := range sortedKeys(spec.RequireLabels) {
		want := spec.RequireLabels[k]
		got, ok := labels[k]
		switch {
		case !ok:
			skip(fmt.Sprintf("missing label %s=%s", k, want))
		case got != want:
			skip(fmt.Sprintf("label %s=%s, required %s", k, got, want))
		}
	}
	if c.Status == PlacementSkipped {
		return
	}
	for _, k := range sortedKeys(spec.PreferLabels) {
		if labels[k] == spec.PreferLabels[k] {
			c.Score += 10
			c.Reasons = append(c.Reasons, fmt.Sprintf("has preferred label %s=%s", k, spec.PreferLabels[k]))
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	if needCapacity {
		cpu, mem, err := probe.FreeCapacity(probeCtx, n)
		if err != nil {
			skip("resource usage unavailable: " + err.Error())
			return
		}
		c.FreeCPUPercent, c.FreeMemoryPercent = &cpu, &mem
		if spec.MinFreeCPUPercent > 0 && cpu < spec.MinFreeCPUPercent {
			skip(fmt.Sprintf("free CPU %.0f%% < %.0f%%", cpu, spec.MinFreeCPUPercent))
		}
		if spec.MinFreeMemoryPercent > 0 && mem < spec.MinFreeMemoryPercent {
			skip(fmt.Sprintf("free memory %.0f%% < %.0f%%", mem, spec.MinFreeMemoryPercent))
		}
		if c.Status == PlacementSkipped {
			return
		}
		c.Score += (cpu + mem) / 20 // up to +10 for an idle node
	}

	// A node whose containers can't be listed can't be deployed to either.
	workloads, err := probe.Workloads(probeCtx, n)
	if err != nil {
		skip("container engine unreachable: " + err.Error())
		return
	}
	c.Workloads = workloads
	for _, w := range spec.AntiAffinity {
		if containsFold(workloads, w) {
			skip(fmt.Sprintf("runs workload %q (anti-affinity)", w))
		}
	}
	if c.Status == PlacementSkipped {
		return
	}
	if len(spec.Affinity) > 0 {
		matched := ""
		for _, w := range spec.Affinity {
			if containsFold(workloads, w) {
				matched = w
				break
			}
		}
		if matched == "" {
			skip(fmt.Sprintf("runs none of %v (affinity)", spec.Affinity))
			return
		}
		c.Reasons = append(c.Reasons, fmt.Sprintf("runs %q (affinity)", matched))
	}
	// Redeploying a workload prefers the nodes it already runs on, so an
	// update doesn't move it around.
	if containsFold(workloads, workload) {
		c.Score += 5
		c.Reasons = append(c.Reasons, "already runs this workload")
	}
	c.Status = PlacementEligible
}

// groupMembers returns the IDs of nodes in any of groups (IDs or names), or
// nil when groups is empty (no restriction).
func groupMembers(ctx context.Context, ps placementStore, groups []string) (map[string]bool, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	all, err := ps.ListNodeGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("list node groups: %w", err)
	}
	members := map[string]bool{}
	for _, want := range groups {
		found := false
		for _, g := range all {
			if g.ID != want && !strings.EqualFold(g.Name, want) {
				continue
			}
			found = true
			nodes, err := ps.ListNodesInGroup(ctx, g.ID)
			if err != nil {
				return nil, fmt.Errorf("members of group %s: %w", g.Name, err)
			}
			for _, n := range nodes {
				members[n.ID] = true
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown node group %q", want)
		}
	}
	return members, nil
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ── Probing real nodes ────────────────────────────────────────────────────

// dockerNodeProbe probes this node through the local engine and other nodes
// over the hub-to-node channel.
type dockerNodeProbe struct{ h *DockerHandler }

func (p dockerNodeProbe) local(n store.NodeRecord) bool { return n.Type == "hub" }

func (p dockerNodeProbe) FreeCapacity(ctx context.Context, n store.NodeRecord) (float64, float64, error) {
	var st sysinfo.Stats
	if p.local(n) {
		s, err := sysinfo.Collect()
		if err != nil {
			return 0, 0, err
		}
		st = s
	} else {
		body, err := relayDockerRequest(ctx, n, http.MethodGet, "/system/stats", nil)
		if err != nil {
			return 0, 0, err
		}
		if err := json.Unmarshal(body, &st); err != nil {
			return 0, 0, fmt.Errorf("decode stats: %w", err)
		}
	}
	mem := 100 - st.MemPercent
	if st.MemPercent == 0 && st.MemTotal > 0 {
		mem = 100 * float64(st.MemTotal-st.MemUsed) / float64(st.MemTotal)
	}
	return clampPercent(100 - st.CPUPercent), clampPercent(mem), nil
}

func (p dockerNodeProbe) Workloads(ctx context.Context, n store.NodeRecord) ([]string, error) {
	var containers []struct {
		State  string
		Labels map[string]string
	}
	if p.local(n) {
		if !utils.IsDockerAvailable() {
			return nil, errors.New("no container engine on this node")
		}
		if err := p.h.client.Do(http.MethodGet, "/containers/json?all=false", nil, &containers); err != nil {
			return nil, err
		}
	} else {
		body, err := relayDockerRequest(ctx, n, http.MethodGet, "/docker/containers", nil)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &containers); err != nil {
			return nil, fmt.Errorf("decode containers: %w", err)
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range containers {
		if c.State != "" && c.State != "running" {
			continue
		}
		if proj := c.Labels["com.docker.compose.project"]; proj != "" && !seen[proj] {
			seen[proj] = true
			out = append(out, proj)
		}
	}
	sort.Strings(out)
	return out, nil
}

func clampPercent(v float64) float64 {
	switch {
	case v < 0:
		return 0
	case v > 100:
		return 100
	}
	return v
}

// ── HTTP ──────────────────────────────────────────────────────────────────

// SetPlacementStore enables placement-based Compose deployments, dry runs
// and placement history.
func (h *DockerHandler) SetPlacementStore(ps placementStore) { h.placement = ps }

// SetNodeProbe overrides how nodes are probed during placement (tests).
func (h *DockerHandler) SetNodeProbe(p NodeProbe) { h.probe = p }

// placementAvailable reports whether this node is a hub with placement set up.
func (h *DockerHandler) placementAvailable(ctx context.Context) bool {
	if h.placement == nil {
		return false
	}
	t, err := h.placement.GetInstallType(ctx)
	return err == nil && t == store.InstallHub
}

func (h *DockerHandler) nodeProbe() NodeProbe {
	if h.probe != nil {
		return h.probe
	}
	return dockerNodeProbe{h}
}

// placedDeployRequest is the JSON form of POST /docker/deploy-compose.
type placedDeployRequest struct {
	// Name is the workload's name, used as the Compose project name.
	Name      string         `json:"name"`
	Compose   string         `json:"compose"`
	Placement *PlacementSpec `json:"placement"`
	DryRun    bool           `json:"dry_run"`
}

// placedDeployResponse reports the placement and each node's deployment.
type placedDeployResponse struct {
	Placement   PlacementResult    `json:"placement"`
	Deployments []nodeDeployResult `json:"deployments,omitempty"`
}

type nodeDeployResult struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	OK       bool   `json:"ok"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
}

var composeProjectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidWorkloadName reports whether name can be a workload / Compose project
// name: lowercase letters, digits, '-' and '_', starting with a letter or
// digit.
func ValidWorkloadName(name string) bool { return composeProjectName.MatchString(name) }

func isJSONRequest(r *http.Request) bool {
	return strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json")
}

// handlePlacedDeploy evaluates a placement spec and, unless it's a dry run,
// deploys the workload to the selected nodes.
func (h *DockerHandler) handlePlacedDeploy(w http.ResponseWriter, r *http.Request, body []byte, forceDryRun bool) {
	if !h.placementAvailable(r.Context()) {
		http.Error(w, "placement is only available on the hub", http.StatusNotImplemented)
		return
	}
	if r.Header.Get("X-Target-Node") != "" {
		http.Error(w, "use either a placement spec or X-Target-Node, not both", http.StatusBadRequest)
		return
	}
	var req placedDeployRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.DryRun = req.DryRun || forceDryRun
	if !ValidWorkloadName(req.Name) {
		http.Error(w, "name must be lowercase letters, digits, '-' or '_' (max 63), starting with a letter or digit", http.StatusBadRequest)
		return
	}
	if !req.DryRun && strings.TrimSpace(req.Compose) == "" {
		http.Error(w, "compose is required", http.StatusBadRequest)
		return
	}
	spec := PlacementSpec{}
	if req.Placement != nil {
		spec = *req.Placement
	}

	result, err := EvaluatePlacement(r.Context(), h.placement, h.nodeProbe(), req.Name, spec)
	if err != nil {
		if strings.HasPrefix(err.Error(), "unknown node group") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		handlerInternalErr(w, r, "evaluate placement", err)
		return
	}
	result.DryRun = req.DryRun

	resp := placedDeployResponse{Placement: result}
	status := http.StatusOK
	if !req.DryRun {
		if result.Selected == 0 {
			status = http.StatusConflict
		} else {
			resp.Deployments, err = h.deploySelected(r, req, result)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for _, d := range resp.Deployments {
				if !d.OK {
					status = http.StatusBadGateway
				}
			}
			audit("COMPOSE_DEPLOYED", r, "workload", req.Name, "nodes", fmt.Sprint(result.Selected))
		}
	}

	specJSON, _ := json.Marshal(result.Spec)
	resultJSON, _ := json.Marshal(resp)
	if _, err := h.placement.RecordPlacement(r.Context(), req.Name, req.DryRun, string(specJSON), string(resultJSON)); err != nil && handlerLogger != nil {
		handlerLogger.Warn("recording placement history failed", "workload", req.Name, "error", err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(resp)
}

// deploySelected deploys req.Compose to every node the placement selected:
// in-process on this node, over the hub-to-node channel elsewhere.
func (h *DockerHandler) deploySelected(r *http.Request, req placedDeployRequest, result PlacementResult) ([]nodeDeployResult, error) {
	compose, usedSecrets, err := ResolveSecretRefsText(r.Context(), h.secrets, []byte(req.Compose))
	if err != nil {
		return nil, err
	}
	if len(usedSecrets) > 0 {
		audit("SECRET_ACCESSED", r, "names", strings.Join(usedSecrets, ","), "context", "compose_deploy")
	}
	nodes, err := h.placement.ListNodes(r.Context())
	if err != nil {
		return nil, err
	}
	byID := map[string]store.NodeRecord{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	probe := dockerNodeProbe{h}
	var out []nodeDeployResult
	for _, c := range result.Candidates {
		if c.Status != PlacementSelected {
			continue
		}
		n := byID[c.NodeID]
		d := nodeDeployResult{NodeID: n.ID, NodeName: n.Name}
		var output string
		if probe.local(n) {
			output, err = h.applyComposeLocally(r.Context(), compose, req.Name)
		} else {
			output, err = relayApplyToNode(r.Context(), n, "/api/docker/deploy-compose?project="+req.Name, compose)
		}
		d.Output = output
		if err != nil {
			d.Error = err.Error()
		} else {
			d.OK = true
		}
		out = append(out, d)
	}
	return out, nil
}

// HandlePlacementDryRun is POST /docker/placement/dry-run: evaluates a
// placement spec and returns the matched and skipped nodes without
// deploying. It takes the same JSON as a placed deploy; compose is optional.
func (h *DockerHandler) HandlePlacementDryRun(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	h.handlePlacedDeploy(w, r, body, true)
}

// HandlePlacementHistory is GET /docker/placement/history?workload=&limit=.
func (h *DockerHandler) HandlePlacementHistory(w http.ResponseWriter, r *http.Request) {
	if !h.placementAvailable(r.Context()) {
		http.Error(w, "placement is only available on the hub", http.StatusNotImplemented)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	recs, err := h.placement.ListPlacementHistory(r.Context(), r.URL.Query().Get("workload"), limit)
	if err != nil {
		handlerInternalErr(w, r, "list placement history", err)
		return
	}
	type entry struct {
		store.PlacementRecord
		Spec   json.RawMessage `json:"spec"`
		Result json.RawMessage `json:"result"`
	}
	out := make([]entry, 0, len(recs))
	for _, rec := range recs {
		out = append(out, entry{PlacementRecord: rec, Spec: json.RawMessage(rec.Spec), Result: json.RawMessage(rec.Result)})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

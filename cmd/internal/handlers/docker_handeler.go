package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"scutum/cmd/internal/clients"
	"scutum/cmd/internal/models"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/utils"
)

// dockerGroupStore is the minimal group-membership lookup both the
// group-targeted image and volume endpoints need. Set via SetGroupStore
// rather than added to the constructor, so existing NewDockerHandler(ns,
// secrets) call sites (main.go and several tests) don't need to change.
type dockerGroupStore interface {
	ListNodesInGroup(ctx context.Context, groupID string) ([]store.NodeRecord, error)
}

type DockerHandler struct {
	client     *clients.DockerClient
	nodeStore  nodeProxyStore
	secrets    secretsValueStore
	groupStore dockerGroupStore
	placement  placementStore // nil except on a hub (SetPlacementStore)
	probe      NodeProbe      // nil: probe nodes for real
}

func NewDockerHandler(ns nodeProxyStore, secrets secretsValueStore) *DockerHandler {
	return &DockerHandler{
		client:    utils.GetPlatformClient(),
		nodeStore: ns,
		secrets:   secrets,
	}
}

// SetGroupStore enables the group-targeted image and volume endpoints (list
// across every node in a group). Those routes 500 with a clear message if
// this was never called.
func (h *DockerHandler) SetGroupStore(gs dockerGroupStore) {
	h.groupStore = gs
}

// SetClient overrides the Docker client NewDockerHandler otherwise builds
// via utils.GetPlatformClient(). Exported for tests, which need to point the
// handler at a fake Docker daemon (httptest.Server) instead of a real
// socket; production code never needs to call this.
func (h *DockerHandler) SetClient(c *clients.DockerClient) {
	h.client = c
}

// HandleEngine reports which container engine (Docker or Podman) this node
// uses, its version, and the API version Scutum negotiated with it.
func (h *DockerHandler) HandleEngine(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	info, err := h.client.Engine(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(info)
}

// PostDeploy handles the deployment of a new container based on the user's request.
func (h *DockerHandler) PostDeploy(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	var req models.DeployRequest
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Resolve "secret://name" env references before the body ever leaves the
	// hub — a target node has no access to the hub's KMS, so this has to
	// happen before proxying too, not just before the local deploy path below.
	resolvedEnv, usedSecrets, err := ResolveSecretEnvRefs(r.Context(), h.secrets, req.Env)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Env = resolvedEnv
	if len(usedSecrets) > 0 {
		if body, err = json.Marshal(req); err != nil {
			http.Error(w, "re-encode resolved request: "+err.Error(), http.StatusInternalServerError)
			return
		}
		audit("SECRET_ACCESSED", r, "names", strings.Join(usedSecrets, ","), "context", "docker_deploy")
	}

	if proxyRequest(w, r, body, h.nodeStore) {
		return
	}

	if req.Port < 0 || req.Port > 65535 {
		http.Error(w, "invalid container port", http.StatusBadRequest)
		return
	}
	if req.HostPort < 0 || req.HostPort > 65535 {
		http.Error(w, "invalid host port", http.StatusBadRequest)
		return
	}
	if req.HostPort > 0 && req.Port == 0 {
		http.Error(w, "host port specified without container port", http.StatusBadRequest)
		return
	}

	dockerConfig := models.ContainerCreateConfig{
		Image: req.Repo,
		Cmd:   req.Cmd,
		Env:   req.Env,
		HostConfig: models.HostConfig{
			Memory:   req.MemoryLimit,
			NanoCpus: int64(req.CPULimit * 1e9),
			Binds:    req.Volumes,
			RestartPolicy: models.RestartPolicy{
				Name: req.Restart,
			},
			NetworkMode: "bridge",
		},
	}
	if req.Port > 0 {
		portKey := fmt.Sprintf("%d/tcp", req.Port)
		dockerConfig.ExposedPorts = map[string]struct{}{portKey: {}}
		dockerConfig.HostConfig.PortBindings = map[string][]models.PortBinding{
			portKey: {{HostPort: fmt.Sprintf("%d", req.HostPort)}},
		}
	}

	var createResp struct {
		ID       string   `json:"Id"`
		Warnings []string `json:"Warnings"`
	}

	createPath := fmt.Sprintf("/containers/create?name=%s", req.Name)
	if err := h.client.Do("POST", createPath, dockerConfig, &createResp); err != nil {
		// Docker returns 404 when the image isn't cached locally. Pull then retry once.
		if strings.Contains(err.Error(), "404") {
			if stream, pullErr := h.client.DoStream("POST", "/images/create?fromImage="+req.Repo, nil); pullErr == nil {
				io.Copy(io.Discard, stream) //nolint
				stream.Close()
			}
			if err = h.client.Do("POST", createPath, dockerConfig, &createResp); err != nil {
				http.Error(w, "Create failed: "+err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			http.Error(w, "Create failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	startPath := fmt.Sprintf("/containers/%s/start", createResp.ID)
	if err := h.client.Do("POST", startPath, nil, nil); err != nil {
		http.Error(w, "Start failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	audit("CONTAINER_DEPLOYED", r, "container_id", createResp.ID, "image", req.Repo, "name", req.Name)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(models.DeployResponse{
		ID:      createResp.ID,
		Status:  "running",
		Message: "Deployment successful",
	})
}

// GetStats streams real-time stats for a container.
func (h *DockerHandler) GetStats(ctx context.Context, id string) (io.ReadCloser, error) {
	path := fmt.Sprintf("/containers/%s/stats?stream=true", id)
	return h.client.DoStream("GET", path, nil)
}

// listens to logs and writes them to the provided stdout writer.
func (h *DockerHandler) ListenToLogs(ctx context.Context, id string, stdout io.Writer) error {
	path := fmt.Sprintf("/containers/%s/logs?follow=true&stdout=true&stderr=true", id)
	stream, err := h.client.DoStream("GET", path, nil)
	if err != nil {
		return err
	}
	defer stream.Close()

	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(stream, header); err != nil {
			return err
		}
		size := uint32(header[4])<<24 | uint32(header[5])<<16 | uint32(header[6])<<8 | uint32(header[7])
		if _, err := io.CopyN(stdout, stream, int64(size)); err != nil {
			return err
		}
	}
}

// Start initiates a created container.
func (h *DockerHandler) Start(ctx context.Context, id string) error {
	path := fmt.Sprintf("/containers/%s/start", id)
	return h.client.Do("POST", path, nil, nil)
}

// Stop performs a graceful shutdown.
// The 't' query param specifies the number of seconds to wait before a SIGKILL.
func (h *DockerHandler) Stop(ctx context.Context, id string) error {
	path := fmt.Sprintf("/containers/%s/stop?t=10", id)
	return h.client.Do("POST", path, nil, nil)
}

// Restart stops and then starts a container.
func (h *DockerHandler) Restart(ctx context.Context, id string) error {
	path := fmt.Sprintf("/containers/%s/restart?t=10", id)
	err := h.client.Do("POST", path, nil, nil)
	var apiErr *clients.APIError
	if err == nil || !errors.As(err, &apiErr) || apiErr.StatusCode < 500 {
		return err
	}
	// Rootless Podman's restart can fail while tearing down the container's
	// network namespace (on Ubuntu, AppArmor's pasta profile denies the
	// signal), although stop followed by start works. A restart is exactly
	// that, so fall back to it on Podman.
	if info, engErr := h.client.Engine(ctx); engErr != nil || info.Name != "Podman" {
		return err
	}
	if stopErr := h.Stop(ctx, id); stopErr != nil {
		return err
	}
	return h.Start(ctx, id)
}

// Kill sends an immediate SIGKILL to the container.
func (h *DockerHandler) Kill(ctx context.Context, id string) error {
	path := fmt.Sprintf("/containers/%s/kill", id)
	return h.client.Do("POST", path, nil, nil)
}

// Delete removes the container.
// 'v=true' removes associated volumes; 'force=true' kills it if it's still running.
func (h *DockerHandler) Delete(ctx context.Context, id string) error {
	path := fmt.Sprintf("/containers/%s?v=true&force=true", id)
	return h.client.Do("DELETE", path, nil, nil)
}

func (h *DockerHandler) HandleStart(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	if err := h.Start(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	audit("CONTAINER_STARTED", r, "container_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (h *DockerHandler) HandleStop(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	if err := h.Stop(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	audit("CONTAINER_STOPPED", r, "container_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (h *DockerHandler) HandleRestart(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	if err := h.Restart(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	audit("CONTAINER_RESTARTED", r, "container_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (h *DockerHandler) HandleKill(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	if err := h.Kill(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	audit("CONTAINER_KILLED", r, "container_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (h *DockerHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	if err := h.Delete(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	audit("CONTAINER_DELETED", r, "container_id", id)
	w.WriteHeader(http.StatusNoContent)
}

// HandleStatsSnapshot returns a single stats snapshot with computed CPU %, memory, network, and I/O.
func (h *DockerHandler) HandleStatsSnapshot(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")

	// stream=false makes Docker return one object and close the connection.
	path := fmt.Sprintf("/containers/%s/stats?stream=false", id)
	stream, err := h.client.DoStream("GET", path, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	var ds struct {
		CPUStats struct {
			CPUUsage       struct{ TotalUsage int64 `json:"total_usage"` } `json:"cpu_usage"`
			SystemCPUUsage int64                                           `json:"system_cpu_usage"`
			OnlineCPUs     int                                             `json:"online_cpus"`
		} `json:"cpu_stats"`
		PreCPUStats struct {
			CPUUsage       struct{ TotalUsage int64 `json:"total_usage"` } `json:"cpu_usage"`
			SystemCPUUsage int64                                           `json:"system_cpu_usage"`
		} `json:"precpu_stats"`
		MemoryStats struct {
			Usage int64 `json:"usage"`
			Limit int64 `json:"limit"`
			Stats struct {
				Cache int64 `json:"cache"`
			} `json:"stats"`
		} `json:"memory_stats"`
		Networks map[string]struct {
			RxBytes int64 `json:"rx_bytes"`
			TxBytes int64 `json:"tx_bytes"`
		} `json:"networks"`
		BlkioStats struct {
			IoServiceBytesRecursive []struct {
				Op    string `json:"op"`
				Value int64  `json:"value"`
			} `json:"io_service_bytes_recursive"`
		} `json:"blkio_stats"`
	}

	if err := json.NewDecoder(stream).Decode(&ds); err != nil {
		http.Error(w, "decode stats: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// CPU %
	cpuDelta := float64(ds.CPUStats.CPUUsage.TotalUsage - ds.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(ds.CPUStats.SystemCPUUsage - ds.PreCPUStats.SystemCPUUsage)
	cpus := ds.CPUStats.OnlineCPUs
	if cpus == 0 {
		cpus = 1
	}
	var cpuPct float64
	if sysDelta > 0 {
		cpuPct = (cpuDelta / sysDelta) * float64(cpus) * 100.0
	}

	// Memory (subtract cache so it matches docker stats output)
	memUsage := ds.MemoryStats.Usage - ds.MemoryStats.Stats.Cache
	if memUsage < 0 {
		memUsage = ds.MemoryStats.Usage
	}

	// Network totals across all interfaces
	var netRx, netTx int64
	for _, n := range ds.Networks {
		netRx += n.RxBytes
		netTx += n.TxBytes
	}

	// Block I/O
	var blkRead, blkWrite int64
	for _, entry := range ds.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(entry.Op) {
		case "read":
			blkRead += entry.Value
		case "write":
			blkWrite += entry.Value
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"cpu_percent": cpuPct,
		"mem_usage":   memUsage,
		"mem_limit":   ds.MemoryStats.Limit,
		"net_rx":      netRx,
		"net_tx":      netTx,
		"blk_read":    blkRead,
		"blk_write":   blkWrite,
	})
}

// HandleStats streams container stats to the client in real-time.
func (h *DockerHandler) HandleStats(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	stream, err := h.GetStats(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Transfer-Encoding", "chunked")

	io.Copy(w, stream)
}

// HandleLogs streams multiplexed container logs to the client.
func (h *DockerHandler) HandleLogs(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")

	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Transfer-Encoding", "chunked")

	if err := h.ListenToLogs(r.Context(), id, w); err != nil {
		fmt.Printf("Log streaming error: %v\n", err)
	}
}

func (h *DockerHandler) HandleTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()

	if proxyWSToNode(w, r, h.nodeStore, "/api/docker/containers/"+id+"/terminal") {
		return
	}

	audit("TERMINAL_SESSION_STARTED", r, "container_id", id)

	// 1. Upgrade to WebSocket first so errors can be delivered over the channel.
	browserConn, err := utils.UpgradeToWebSocket(w, r)
	if err != nil {
		return
	}
	defer browserConn.Close()

	sendErr := func(msg string) {
		utils.WriteWSFrame(browserConn, []byte(msg))
	}

	// 2. Create the exec instance.
	execConfig := map[string]interface{}{
		"AttachStdin":  true,
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          true,
		"Cmd":          []string{"/bin/sh"},
	}
	var execCreateResp struct {
		ID string `json:"Id"`
	}
	if err := h.client.Do("POST", fmt.Sprintf("/containers/%s/exec", id), execConfig, &execCreateResp); err != nil {
		sendErr("Error: failed to create exec session: " + err.Error())
		return
	}
	if execCreateResp.ID == "" {
		sendErr("Error: Docker returned an empty exec ID")
		return
	}

	// 3. Hijack the Docker connection to start the exec session.
	startConfig := map[string]bool{"Detach": false, "Tty": true}
	dockerConn, dockerReader, err := h.client.Hijack(ctx, fmt.Sprintf("/exec/%s/start", execCreateResp.ID), startConfig)
	if err != nil {
		sendErr("Error: failed to start exec session: " + err.Error())
		return
	}
	defer dockerConn.Close()

	errChan := make(chan error, 2)

	// Docker → browser
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := dockerReader.Read(buf)
			if n > 0 {
				if werr := utils.WriteWSFrame(browserConn, buf[:n]); werr != nil {
					errChan <- werr
					return
				}
			}
			if err != nil {
				errChan <- err
				return
			}
		}
	}()

	// Browser → Docker
	go func() {
		for {
			payload, err := utils.ReadWSFrame(browserConn)
			if err != nil {
				errChan <- err
				return
			}
			if _, err := dockerConn.Write(payload); err != nil {
				errChan <- err
				return
			}
		}
	}()

	<-errChan
}

// HandleListContainers lists all containers from the Docker daemon.
func (h *DockerHandler) HandleListContainers(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	var result json.RawMessage
	if err := h.client.Do("GET", "/containers/json?all=true", nil, &result); err != nil {
		http.Error(w, "failed to list containers: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(result)
}

// HandleInspect returns the full Docker inspect JSON for a container.
func (h *DockerHandler) HandleInspect(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	var result json.RawMessage
	if err := h.client.Do("GET", fmt.Sprintf("/containers/%s/json", id), nil, &result); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(result)
}

// HandleLogsJSON returns the last N log lines as a JSON array with ts/stream/msg fields.
func (h *DockerHandler) HandleLogsJSON(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	tail := r.URL.Query().Get("tail")
	if tail == "" {
		tail = "100"
	}
	path := fmt.Sprintf("/containers/%s/logs?stdout=true&stderr=true&timestamps=true&tail=%s", id, tail)
	stream, err := h.client.DoStream("GET", path, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	type logLine struct {
		TS     string `json:"ts"`
		Stream string `json:"stream"`
		Msg    string `json:"msg"`
	}

	var lines []logLine
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(stream, hdr); err != nil {
			break
		}
		streamName := "stdout"
		if hdr[0] == 2 {
			streamName = "stderr"
		}
		size := int(uint32(hdr[4])<<24 | uint32(hdr[5])<<16 | uint32(hdr[6])<<8 | uint32(hdr[7]))
		buf := make([]byte, size)
		if _, err := io.ReadFull(stream, buf); err != nil {
			break
		}
		text := strings.TrimRight(string(buf), "\n")
		ts, msg := "", text
		if i := strings.IndexByte(text, ' '); i > 0 {
			ts, msg = text[:i], text[i+1:]
		}
		lines = append(lines, logLine{TS: ts, Stream: streamName, Msg: msg})
	}

	if lines == nil {
		lines = []logLine{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(lines)
}

// HandleDeployCompose runs docker compose up for the provided YAML body.
//
// A JSON body ({"name", "compose", "placement", "dry_run"}) instead lets the
// hub choose the nodes from a placement spec (see placement.go). A raw YAML
// body may name its Compose project with ?project=.
func (h *DockerHandler) HandleDeployCompose(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if isJSONRequest(r) {
		h.handlePlacedDeploy(w, r, body, false)
		return
	}
	project := r.URL.Query().Get("project")
	if project != "" && !ValidWorkloadName(project) {
		http.Error(w, "invalid project name", http.StatusBadRequest)
		return
	}

	resolvedBody, usedSecrets, err := ResolveSecretRefsText(r.Context(), h.secrets, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body = resolvedBody
	if len(usedSecrets) > 0 {
		audit("SECRET_ACCESSED", r, "names", strings.Join(usedSecrets, ","), "context", "compose_deploy")
	}

	if proxyRequest(w, r, body, h.nodeStore) {
		return
	}

	// Checked here rather than with requireDocker on the route, so a hub
	// without a local engine can still place workloads on other nodes.
	if !utils.IsDockerAvailable() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{
			"error": "No container engine (Docker or Podman) is available on this node: mount its socket or set DOCKER_HOST",
		})
		return
	}
	if _, err := composeCommand(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	out, err := h.applyComposeLocally(r.Context(), body, project)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": out})
		return
	}

	audit("COMPOSE_DEPLOYED", r)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"output": out})
}

// applyComposeLocally runs `docker compose up -d` against body on this node.
// Pure exec logic, no HTTP concerns — shared by HandleDeployCompose (after
// its proxy/secret-resolution/availability checks) and the GitOps
// reconciler, which applies manifests in-process without an HTTP round trip.
// Callers are responsible for checking docker availability first; on
// failure the returned string is the command's combined output, suitable
// to surface directly to a user or sync-history record.
//
// project, when set, is the Compose project name (-p); otherwise Compose
// derives one itself.
func (h *DockerHandler) applyComposeLocally(ctx context.Context, body []byte, project string) (string, error) {
	tmp, err := os.CreateTemp("", "compose-*.yml")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	defer os.Remove(tmp.Name())

	if _, err = tmp.Write(body); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write temp file: %w", err)
	}
	tmp.Close()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	compose, err := composeCommand()
	if err != nil {
		return err.Error(), err
	}
	args := append(compose[1:], "-f", tmp.Name())
	if project != "" {
		args = append(args, "-p", project)
	}
	args = append(args, "up", "-d")
	cmd := exec.CommandContext(ctx, compose[0], args...)
	// Point the CLI at the same engine Scutum uses (e.g. an auto-detected
	// Podman socket), not its own default.
	cmd.Env = os.Environ()
	if ep, found, epErr := utils.ResolveDockerEndpoint(); epErr == nil && found {
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+ep.String())
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s up -d failed", strings.Join(compose, " "))
	}
	return string(out), nil
}

// composeCommand returns the Compose CLI to run, without its arguments:
// `docker compose`, the standalone `docker-compose`, or `podman compose`,
// whichever is installed first. All of them talk to the engine in DOCKER_HOST.
func composeCommand() ([]string, error) {
	for _, c := range [][]string{{"docker", "compose"}, {"docker-compose"}, {"podman", "compose"}} {
		if _, err := exec.LookPath(c[0]); err == nil {
			return c, nil
		}
	}
	return nil, errors.New("no Compose CLI found in PATH; install docker compose, docker-compose or podman compose on this node to use Compose deployments")
}

// HandleContainerTraces scrapes the last N log lines of a container, extracts
// OTEL-compatible spans from structured JSON lines, and returns them.
// GET /docker/containers/{id}/traces?tail=200
func (h *DockerHandler) HandleContainerTraces(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	tail := r.URL.Query().Get("tail")
	if tail == "" {
		tail = "200"
	}

	// Resolve a friendly service name from the container name.
	serviceName := id[:min(12, len(id))]
	var inspect struct {
		Name string `json:"Name"`
	}
	if err := h.client.Do("GET", fmt.Sprintf("/containers/%s/json", id), nil, &inspect); err == nil {
		serviceName = strings.TrimPrefix(inspect.Name, "/")
	}

	path := fmt.Sprintf("/containers/%s/logs?stdout=true&stderr=true&tail=%s", id, tail)
	stream, err := h.client.DoStream("GET", path, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	var spans []utils.TraceEntry
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(stream, hdr); err != nil {
			break
		}
		size := int(uint32(hdr[4])<<24 | uint32(hdr[5])<<16 | uint32(hdr[6])<<8 | uint32(hdr[7]))
		buf := make([]byte, size)
		if _, err := io.ReadFull(stream, buf); err != nil {
			break
		}
		line := strings.TrimRight(string(buf), "\n")
		// Strip Docker timestamps if present (RFC3339 prefix before first space)
		if len(line) > 30 && line[4] == '-' {
			if idx := strings.Index(line, " "); idx > 0 {
				line = line[idx+1:]
			}
		}
		if s := utils.ParseSpanFromLogLine(line, serviceName, "docker"); s != nil {
			spans = append(spans, *s)
		}
	}
	if spans == nil {
		spans = []utils.TraceEntry{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(spans)
}

// HandleContainerMetricsScrape scrapes a Prometheus /metrics endpoint exposed
// by a container and returns the parsed data points.
// GET /docker/containers/{id}/metrics-scrape?port=9090&path=/metrics
func (h *DockerHandler) HandleContainerMetricsScrape(w http.ResponseWriter, r *http.Request) {
	if proxyRequest(w, r, nil, h.nodeStore) {
		return
	}
	id := r.PathValue("id")
	port := r.URL.Query().Get("port")
	if port == "" {
		port = "9090"
	}
	metricsPath := r.URL.Query().Get("path")
	if metricsPath == "" {
		metricsPath = "/metrics"
	}

	// Get container IP from Docker inspect.
	var inspect struct {
		Name            string `json:"Name"`
		NetworkSettings struct {
			IPAddress string `json:"IPAddress"`
		} `json:"NetworkSettings"`
	}
	if err := h.client.Do("GET", fmt.Sprintf("/containers/%s/json", id), nil, &inspect); err != nil {
		http.Error(w, "failed to inspect container: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ip := inspect.NetworkSettings.IPAddress
	if ip == "" {
		http.Error(w, "container has no IP address (not running?)", http.StatusBadRequest)
		return
	}
	serviceName := strings.TrimPrefix(inspect.Name, "/")

	target := fmt.Sprintf("http://%s:%s%s", ip, port, metricsPath)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "scrape failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	var points []utils.MetricPoint
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if p := utils.ParsePrometheusLine(sc.Text(), serviceName, "docker"); p != nil {
			utils.AppendMetric(*p)
			points = append(points, *p)
		}
	}
	if points == nil {
		points = []utils.MetricPoint{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(points)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"scutum/cmd/internal/clients"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/utils"
)

func TestNegotiateAPIVersion(t *testing.T) {
	cases := []struct {
		max, min, want string
		wantErr        bool
	}{
		{"1.54", "1.40", "1.45", false}, // newer Docker: use ours
		{"1.43", "1.12", "1.43", false}, // Docker 24: use theirs
		{"1.41", "1.24", "1.41", false}, // Podman's compat API
		{"1.40", "1.12", "", true},      // Docker 19.03: too old
		{"1.60", "1.50", "1.50", false}, // engine dropped 1.45: its oldest
		{"", "", "1.45", false},         // not reported
		{"banana", "", "", true},
	}
	for _, c := range cases {
		got, err := clients.NegotiateAPIVersion(c.max, c.min)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("NegotiateAPIVersion(%q, %q) = %q, %v; want %q (err %v)", c.max, c.min, got, err, c.want, c.wantErr)
		}
	}
}

// fakeEngine serves /version unversioned and records the paths of other calls.
func fakeEngine(t *testing.T, version map[string]any) (*httptest.Server, *[]string, *int32) {
	t.Helper()
	var paths []string
	var versionCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			atomic.AddInt32(&versionCalls, 1)
			json.NewEncoder(w).Encode(version)
			return
		}
		paths = append(paths, r.URL.Path)
		w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	return srv, &paths, &versionCalls
}

func TestNegotiatingClientDocker(t *testing.T) {
	srv, paths, calls := fakeEngine(t, map[string]any{
		"Version": "24.0.7", "ApiVersion": "1.43", "MinAPIVersion": "1.12", "Os": "linux", "Arch": "amd64",
		"Components": []map[string]any{{"Name": "Engine"}},
	})
	c := clients.NewNegotiatingDockerClient(srv.Client(), srv.URL, nil)
	var out []any
	for i := 0; i < 2; i++ {
		if err := c.Do(http.MethodGet, "/containers/json?all=true", nil, &out); err != nil {
			t.Fatal(err)
		}
	}
	if len(*paths) != 2 || (*paths)[0] != "/v1.43/containers/json" {
		t.Errorf("paths = %v, want /v1.43/containers/json", *paths)
	}
	if *calls != 1 {
		t.Errorf("negotiated %d times, want once", *calls)
	}
	info, _ := c.Engine(context.Background())
	if info.Name != "Docker" || info.Version != "24.0.7" || info.NegotiatedAPIVersion != "1.43" {
		t.Errorf("engine = %+v", info)
	}
}

func TestNegotiatingClientPodman(t *testing.T) {
	srv, paths, _ := fakeEngine(t, map[string]any{
		"Version": "5.2.2", "ApiVersion": "1.41", "MinAPIVersion": "1.24", "Os": "linux", "Arch": "amd64",
		"Components": []map[string]any{{"Name": "Podman Engine"}, {"Name": "Conmon"}},
	})
	c := clients.NewNegotiatingDockerClient(srv.Client(), srv.URL, nil)
	if _, err := c.DoStream(http.MethodGet, "/containers/abc/logs?stdout=true", nil); err != nil {
		t.Fatal(err)
	}
	if len(*paths) != 1 || (*paths)[0] != "/v1.41/containers/abc/logs" {
		t.Errorf("paths = %v", *paths)
	}
	if info, _ := c.Engine(context.Background()); info.Name != "Podman" {
		t.Errorf("engine name = %q, want Podman", info.Name)
	}
}

func TestNegotiatingClientRefusesTooOldEngine(t *testing.T) {
	srv, paths, calls := fakeEngine(t, map[string]any{"Version": "19.03.15", "ApiVersion": "1.40", "MinAPIVersion": "1.12"})
	c := clients.NewNegotiatingDockerClient(srv.Client(), srv.URL, nil)
	err := c.Do(http.MethodGet, "/containers/json", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "older than the minimum 1.41") {
		t.Fatalf("err = %v", err)
	}
	if len(*paths) != 0 {
		t.Errorf("made API calls to a too-old engine: %v", *paths)
	}
	// Failures aren't cached: the next call asks again.
	c.Do(http.MethodGet, "/containers/json", nil, nil)
	if *calls != 2 {
		t.Errorf("version queried %d times, want 2", *calls)
	}
}

func TestResolveDockerEndpoint(t *testing.T) {
	orig := utils.DockerSocketPath
	utils.DockerSocketPath = ""
	t.Cleanup(func() { utils.DockerSocketPath = orig })
	dir := t.TempDir()

	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	if ep, found, err := utils.ResolveDockerEndpoint(); err != nil || !found || ep.String() != "tcp://10.0.0.5:2375" {
		t.Errorf("tcp: %v %v %v", ep, found, err)
	}

	sock := filepath.Join(dir, "podman.sock")
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	if _, found, _ := utils.ResolveDockerEndpoint(); found {
		t.Error("missing unix socket reported as found")
	}
	os.WriteFile(sock, nil, 0o600)
	if ep, found, err := utils.ResolveDockerEndpoint(); err != nil || !found || ep.Address != sock {
		t.Errorf("unix: %v %v %v", ep, found, err)
	}
	if !utils.IsDockerAvailable() {
		t.Error("IsDockerAvailable = false with DOCKER_HOST socket present")
	}

	for _, bad := range []string{"ssh://user@host", "npipe:////./pipe/docker_engine", "unix://"} {
		t.Setenv("DOCKER_HOST", bad)
		if _, _, err := utils.ResolveDockerEndpoint(); err == nil {
			t.Errorf("DOCKER_HOST=%q accepted", bad)
		}
	}
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2376")
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	if _, _, err := utils.ResolveDockerEndpoint(); err == nil {
		t.Error("TLS DOCKER_HOST accepted")
	}

	// Auto-detection finds rootless Podman's socket.
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	os.MkdirAll(filepath.Join(dir, "podman"), 0o700)
	rootless := filepath.Join(dir, "podman", "podman.sock")
	os.WriteFile(rootless, nil, 0o600)
	ep, found, err := utils.ResolveDockerEndpoint()
	if err != nil || !found {
		t.Fatalf("auto-detect: %v %v", found, err)
	}
	// A system Docker or Podman socket on the test machine takes precedence.
	if !fileExistsT("/var/run/docker.sock") && !fileExistsT("/run/podman/podman.sock") && ep.Address != rootless {
		t.Errorf("auto-detect = %v, want %s", ep, rootless)
	}
}

func fileExistsT(p string) bool { _, err := os.Stat(p); return err == nil }

// fakeRestartEngine reports itself as name and fails restarts with a 500,
// recording which container API calls were made.
func fakeRestartEngine(t *testing.T, name string) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			json.NewEncoder(w).Encode(map[string]any{
				"Version": "5.7.0", "ApiVersion": "1.41", "MinAPIVersion": "1.24",
				"Components": []map[string]any{{"Name": name}},
			})
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/restart") {
			http.Error(w, `{"message":"rootless netns: kill network process: permission denied"}`, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func restartVia(t *testing.T, srv *httptest.Server) *httptest.ResponseRecorder {
	t.Helper()
	s := newTestStore(t)
	h := handlers.NewDockerHandler(s, s)
	h.SetClient(clients.NewNegotiatingDockerClient(srv.Client(), srv.URL, nil))
	req := httptest.NewRequest(http.MethodPost, "/docker/containers/web/restart", nil)
	req.SetPathValue("id", "web")
	rec := httptest.NewRecorder()
	h.HandleRestart(rec, req)
	return rec
}

func TestRestartFallsBackToStopStartOnPodman(t *testing.T) {
	srv, calls := fakeRestartEngine(t, "Podman Engine")
	if rec := restartVia(t, srv); rec.Code != http.StatusNoContent {
		t.Fatalf("restart on Podman = %d %s", rec.Code, rec.Body.String())
	}
	want := "POST /v1.41/containers/web/restart,POST /v1.41/containers/web/stop,POST /v1.41/containers/web/start"
	if got := strings.Join(*calls, ","); got != want {
		t.Errorf("calls = %s\nwant    %s", got, want)
	}
}

func TestRestartFailureIsReportedOnDocker(t *testing.T) {
	srv, calls := fakeRestartEngine(t, "Engine")
	if rec := restartVia(t, srv); rec.Code != http.StatusInternalServerError {
		t.Fatalf("restart on Docker = %d, want 500", rec.Code)
	}
	if len(*calls) != 1 {
		t.Errorf("Docker restart failure must not fall back, calls = %v", *calls)
	}
}

func TestHandleEngine(t *testing.T) {
	srv, _, _ := fakeEngine(t, map[string]any{
		"Version": "5.7.0", "ApiVersion": "1.41", "MinAPIVersion": "1.24", "Os": "linux", "Arch": "amd64",
		"Components": []map[string]any{{"Name": "Podman Engine"}},
	})
	s := newTestStore(t)
	h := handlers.NewDockerHandler(s, s)
	h.SetClient(clients.NewNegotiatingDockerClient(srv.Client(), srv.URL, nil))
	rec := httptest.NewRecorder()
	h.HandleEngine(rec, httptest.NewRequest(http.MethodGet, "/docker/engine", nil))
	var info clients.EngineInfo
	json.NewDecoder(rec.Body).Decode(&info)
	if rec.Code != http.StatusOK || info.Name != "Podman" || info.NegotiatedAPIVersion != "1.41" {
		t.Fatalf("engine = %d %+v", rec.Code, info)
	}
}

// With only podman installed, Compose deployments run `podman compose`
// against the engine Scutum resolved.
func TestComposeUsesPodmanAndEngineEndpoint(t *testing.T) {
	bin := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "calls")
	script := "#!/bin/sh\necho \"$0 $* DOCKER_HOST=$DOCKER_HOST\" >> " + logFile + "\necho started\n"
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	sock := filepath.Join(t.TempDir(), "podman.sock")
	os.WriteFile(sock, nil, 0o600)
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	orig := utils.DockerSocketPath
	utils.DockerSocketPath = ""
	t.Cleanup(func() { utils.DockerSocketPath = orig })

	s := newTestStore(t)
	h := handlers.NewDockerHandler(s, s)
	rec := httptest.NewRecorder()
	h.HandleDeployCompose(rec, httptest.NewRequest(http.MethodPost, "/docker/deploy-compose", strings.NewReader("services: {}\n")))
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy-compose = %d %s", rec.Code, rec.Body.String())
	}
	got, _ := os.ReadFile(logFile)
	line := strings.TrimSpace(string(got))
	if !strings.Contains(line, "/podman compose -f ") || !strings.Contains(line, " up -d ") || !strings.HasSuffix(line, "DOCKER_HOST=unix://"+sock) {
		t.Errorf("podman invoked as %q", line)
	}

	// No Compose CLI at all: a clear 503.
	t.Setenv("PATH", t.TempDir())
	rec = httptest.NewRecorder()
	h.HandleDeployCompose(rec, httptest.NewRequest(http.MethodPost, "/docker/deploy-compose", strings.NewReader("services: {}\n")))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "no Compose CLI") {
		t.Errorf("without a Compose CLI = %d %s", rec.Code, rec.Body.String())
	}
}

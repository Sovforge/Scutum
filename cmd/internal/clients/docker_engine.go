package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// API versions. Scutum is written against MaxAPIVersion and talks to older
// engines at their own version, down to MinAPIVersion: Docker 20.10, and the
// level Podman's Docker-compatible API reports.
const (
	MaxAPIVersion = "1.45"
	MinAPIVersion = "1.41"
)

// EngineInfo describes the container engine behind a DockerClient.
type EngineInfo struct {
	// Name is "Docker" or "Podman".
	Name    string `json:"name"`
	Version string `json:"version"`
	// APIVersion and MinAPIVersion are the range the engine supports.
	APIVersion    string `json:"api_version"`
	MinAPIVersion string `json:"min_api_version"`
	// NegotiatedAPIVersion is the version Scutum uses with this engine.
	NegotiatedAPIVersion string `json:"negotiated_api_version"`
	OS                   string `json:"os"`
	Arch                 string `json:"arch"`
}

// NewNegotiatingDockerClient creates a client for the engine at hostURL (no
// version in the path, e.g. "http://localhost"). On first use it asks the
// engine which API versions it supports and uses the newest one both sides
// understand, so it works with older Docker releases and with Podman.
func NewNegotiatingDockerClient(httpClient *http.Client, hostURL string, dial DialFunc) *DockerClient {
	c := NewDockerClient(httpClient, strings.TrimRight(hostURL, "/"), dial)
	c.negotiate = true
	return c
}

// Engine returns information about the engine, querying it on first use.
// A failed query isn't cached, so the next call tries again (e.g. once the
// socket is mounted or the daemon is up).
func (c *DockerClient) Engine(ctx context.Context) (EngineInfo, error) {
	c.engineMu.Lock()
	defer c.engineMu.Unlock()
	if c.engine != nil {
		return *c.engine, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseurl+"/version", nil)
	if err != nil {
		return EngineInfo{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return EngineInfo{}, fmt.Errorf("container engine unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return EngineInfo{}, &APIError{StatusCode: resp.StatusCode, Body: "GET /version"}
	}
	var v struct {
		Version       string
		APIVersion    string `json:"ApiVersion"`
		MinAPIVersion string
		Os            string
		Arch          string
		Components    []struct{ Name string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return EngineInfo{}, fmt.Errorf("decode engine version: %w", err)
	}

	info := EngineInfo{
		Name:          "Docker",
		Version:       v.Version,
		APIVersion:    v.APIVersion,
		MinAPIVersion: v.MinAPIVersion,
		OS:            v.Os,
		Arch:          v.Arch,
	}
	for _, comp := range v.Components {
		if strings.Contains(strings.ToLower(comp.Name), "podman") {
			info.Name = "Podman"
		}
	}
	if !c.negotiate {
		info.NegotiatedAPIVersion = MaxAPIVersion
	} else {
		neg, err := NegotiateAPIVersion(v.APIVersion, v.MinAPIVersion)
		if err != nil {
			return EngineInfo{}, fmt.Errorf("%s %s: %w", info.Name, info.Version, err)
		}
		info.NegotiatedAPIVersion = neg
	}
	c.engine = &info
	return info, nil
}

// NegotiateAPIVersion picks the API version to use with an engine that
// supports serverMin..serverMax: the newest version both sides understand.
func NegotiateAPIVersion(serverMax, serverMin string) (string, error) {
	if serverMax == "" {
		return MaxAPIVersion, nil // very old engines don't report it; try ours
	}
	if !validAPIVersion(serverMax) {
		return "", fmt.Errorf("engine reported an invalid API version %q", serverMax)
	}
	if compareAPIVersions(serverMax, MinAPIVersion) < 0 {
		return "", fmt.Errorf("engine API version %s is older than the minimum %s (Docker 20.10)", serverMax, MinAPIVersion)
	}
	v := MaxAPIVersion
	if compareAPIVersions(serverMax, v) < 0 {
		v = serverMax
	}
	// An engine that dropped our version: use its oldest, which is newer
	// than anything we rely on.
	if validAPIVersion(serverMin) && compareAPIVersions(serverMin, v) > 0 {
		v = serverMin
	}
	return v, nil
}

// url returns the full URL for an API path, negotiating the version first
// when needed.
func (c *DockerClient) url(ctx context.Context, path string) (string, error) {
	if !c.negotiate {
		return c.baseurl + path, nil
	}
	info, err := c.Engine(ctx)
	if err != nil {
		return "", err
	}
	return c.baseurl + "/v" + info.NegotiatedAPIVersion + path, nil
}

func validAPIVersion(v string) bool {
	_, _, ok := parseAPIVersion(v)
	return ok
}

func parseAPIVersion(v string) (major, minor int, ok bool) {
	a, b, found := strings.Cut(v, ".")
	if !found {
		return 0, 0, false
	}
	ma, err1 := strconv.Atoi(a)
	mi, err2 := strconv.Atoi(b)
	return ma, mi, err1 == nil && err2 == nil
}

// compareAPIVersions compares "major.minor" versions; invalid ones sort first.
func compareAPIVersions(a, b string) int {
	amaj, amin, _ := parseAPIVersion(a)
	bmaj, bmin, _ := parseAPIVersion(b)
	switch {
	case amaj != bmaj:
		return amaj - bmaj
	default:
		return amin - bmin
	}
}

// dialHost returns the host to dial for Hijack when no dial function is set.
func dialHost(rawURL string) string {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return ""
	}
	if _, _, err := net.SplitHostPort(req.URL.Host); err != nil {
		return req.URL.Host + ":80"
	}
	return req.URL.Host
}

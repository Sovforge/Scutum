package utils

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"scutum/cmd/internal/clients"
)

// Container engine endpoint
//
// Scutum talks to Docker or Podman (through Podman's Docker-compatible API)
// at, in order:
//
//  1. DockerSocketPath, if set (tests);
//  2. DOCKER_HOST: unix:///path/to.sock or tcp://host:port;
//  3. the first socket that exists among dockerSocketCandidates(): Docker's,
//     then rootful and rootless Podman's, then rootless Docker's.
//
// The endpoint is resolved on every connection, so an engine that starts (or
// a socket that is mounted) after Scutum is picked up without a restart.

// DockerSocketPath, when set, is the only socket used for the container
// engine. Empty means DOCKER_HOST or auto-detection.
var DockerSocketPath = ""

// DockerEndpoint is where the container engine's API is served.
type DockerEndpoint struct {
	Network string // "unix" or "tcp"
	Address string // socket path or host:port
}

func (e DockerEndpoint) String() string { return e.Network + "://" + e.Address }

// ErrUnsupportedDockerHost is returned for DOCKER_HOST values Scutum can't use.
var ErrUnsupportedDockerHost = errors.New("unsupported DOCKER_HOST")

// ResolveDockerEndpoint returns the engine endpoint and whether it was found
// (a socket that exists, or an explicit DOCKER_HOST). When nothing is found it
// returns the platform default, so errors name a sensible path.
func ResolveDockerEndpoint() (DockerEndpoint, bool, error) {
	if DockerSocketPath != "" {
		return DockerEndpoint{"unix", DockerSocketPath}, fileExists(DockerSocketPath), nil
	}
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		ep, err := parseDockerHost(h)
		if err != nil {
			return DockerEndpoint{}, false, err
		}
		if ep.Network == "unix" {
			return ep, fileExists(ep.Address), nil
		}
		return ep, true, nil
	}
	candidates := dockerSocketCandidates()
	for _, p := range candidates {
		if fileExists(p) {
			return DockerEndpoint{"unix", p}, true, nil
		}
	}
	return defaultDockerEndpoint(candidates), false, nil
}

func parseDockerHost(h string) (DockerEndpoint, error) {
	u, err := url.Parse(h)
	if err != nil {
		return DockerEndpoint{}, fmt.Errorf("%w %q: %v", ErrUnsupportedDockerHost, h, err)
	}
	switch u.Scheme {
	case "unix":
		if u.Path == "" {
			return DockerEndpoint{}, fmt.Errorf("%w %q: missing socket path", ErrUnsupportedDockerHost, h)
		}
		return DockerEndpoint{"unix", u.Path}, nil
	case "tcp":
		if os.Getenv("DOCKER_TLS_VERIFY") != "" {
			return DockerEndpoint{}, fmt.Errorf("%w %q: TLS (DOCKER_TLS_VERIFY) is not supported; use a Unix socket", ErrUnsupportedDockerHost, h)
		}
		host := u.Host
		if _, _, err := net.SplitHostPort(host); err != nil {
			host = net.JoinHostPort(host, "2375")
		}
		return DockerEndpoint{"tcp", host}, nil
	default:
		return DockerEndpoint{}, fmt.Errorf("%w %q: use unix:// or tcp://", ErrUnsupportedDockerHost, h)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// IsDockerAvailable reports whether a container engine endpoint is configured
// or present. Use it to return a clean 503 instead of a raw dial error when no
// socket is mounted (e.g. in a Kubernetes pod without docker.enabled).
func IsDockerAvailable() bool {
	_, found, err := ResolveDockerEndpoint()
	return err == nil && found
}

// GetPlatformClient returns a client for the container engine. The API
// version is negotiated with the engine on first use.
func GetPlatformClient() *clients.DockerClient {
	dial := func(ctx context.Context) (net.Conn, error) {
		ep, _, err := ResolveDockerEndpoint()
		if err != nil {
			return nil, err
		}
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, ep.Network, ep.Address)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
	}
	// The host in the URL is never dialled; the transport picks the endpoint.
	return clients.NewNegotiatingDockerClient(&http.Client{Transport: transport}, "http://docker", dial)
}

// ReportContainerEngine logs which container engine Scutum is using, or that
// none was found. It never fails: the engine is optional.
func ReportContainerEngine(ctx context.Context, logger *Logger) {
	ep, found, err := ResolveDockerEndpoint()
	if err != nil {
		logger.Warn("container engine: invalid configuration", "error", err)
		return
	}
	if !found {
		logger.Info("container engine: none found; Docker/Podman features are unavailable", "looked_at", ep.String())
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := GetPlatformClient().Engine(ctx)
	if err != nil {
		logger.Warn("container engine: not usable", "endpoint", ep.String(), "error", err)
		return
	}
	logger.Info("container engine connected", "engine", info.Name, "version", info.Version,
		"api_version", info.NegotiatedAPIVersion, "endpoint", ep.String())
}

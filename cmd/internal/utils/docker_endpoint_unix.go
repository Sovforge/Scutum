//go:build !windows

package utils

import (
	"os"
	"path/filepath"
)

// dockerSocketCandidates lists engine sockets in the order they are tried:
// Docker, rootful Podman, then the rootless Podman and Docker sockets of the
// user running Scutum.
func dockerSocketCandidates() []string {
	c := []string{"/var/run/docker.sock", "/run/podman/podman.sock"}
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		c = append(c, filepath.Join(rt, "podman", "podman.sock"), filepath.Join(rt, "docker.sock"))
	}
	return c
}

func defaultDockerEndpoint(candidates []string) DockerEndpoint {
	return DockerEndpoint{"unix", candidates[0]}
}

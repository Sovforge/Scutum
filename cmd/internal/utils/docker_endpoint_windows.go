//go:build windows

package utils

// Docker Desktop on Windows exposes the daemon on TCP when "Expose daemon on
// tcp://localhost:2375" is enabled; DOCKER_HOST overrides it.
func dockerSocketCandidates() []string { return nil }

func defaultDockerEndpoint([]string) DockerEndpoint {
	return DockerEndpoint{"tcp", "localhost:2375"}
}

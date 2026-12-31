package tests

import (
	"os"
	"path/filepath"
	"testing"

	"scutum/cmd/internal/utils"
)

// TestMain keeps the tests away from the machine's real container engine.
// Handlers auto-detect the Docker or Podman socket, so tests that call
// deploy handlers used to create real containers on whoever ran
// `go test` (and never removed them). The engine socket now points at a
// path that doesn't exist; tests that need an engine set their own fake.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "scutum-tests-")
	if err != nil {
		panic(err)
	}
	utils.DockerSocketPath = filepath.Join(dir, "no-engine.sock")
	os.Unsetenv("DOCKER_HOST")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

package tests

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"scutum/cmd/internal/utils"
)

// Credentials go to the server as an Authorization header, never into the
// URL, error messages or the clone's .git/config.
func TestGitCredentialsSentAsHeaderNotStored(t *testing.T) {
	const user, pass = "deploy", "s3cr3t-t0ken"
	var mu sync.Mutex
	var gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if a := r.Header.Get("Authorization"); a != "" {
			gotAuth = a
		}
		mu.Unlock()
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("GIT_SSL_NO_VERIFY", "1")

	dir := filepath.Join(t.TempDir(), "clone")
	repo := utils.GitRepo{URL: srv.URL + "/org/repo.git", AuthUser: user, AuthPass: pass, LocalDir: dir}
	err := repo.Clone()
	if err == nil {
		t.Fatal("clone against a 403 server succeeded")
	}
	if strings.Contains(err.Error(), pass) {
		t.Fatalf("error leaks the password: %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	mu.Lock()
	defer mu.Unlock()
	if gotAuth != want {
		t.Fatalf("Authorization = %q, want %q", gotAuth, want)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("failed clone left a directory behind")
	}
}

// Clones made by older versions stored the credentials in the remote URL;
// the next sync must remove them.
func TestGitSyncScrubsStoredCredentials(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.MkdirAll(origin, 0o755)
	run(origin, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(origin, "f"), []byte("x"), 0o644)
	run(origin, "add", "f")
	run(origin, "commit", "-qm", "c")

	work := filepath.Join(tmp, "work")
	repo := &utils.GitRepo{URL: origin, Branch: "main", LocalDir: work, AuthUser: "u", AuthPass: "old-secret"}
	if err := repo.Clone(); err != nil {
		t.Fatal(err)
	}
	// Simulate a clone from an older version.
	run(work, "remote", "set-url", "origin", "https://u:old-secret@example.invalid/repo.git")

	if err := repo.Sync(); err != nil {
		t.Fatal(err)
	}
	cfg, _ := os.ReadFile(filepath.Join(work, ".git", "config"))
	if strings.Contains(string(cfg), "old-secret") {
		t.Fatalf(".git/config still holds the password:\n%s", cfg)
	}
}

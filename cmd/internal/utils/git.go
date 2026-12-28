package utils

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// gitTimeout bounds every git command, so an unreachable host can't block
// the GitOps reconciler forever.
const gitTimeout = 2 * time.Minute

type GitRepo struct {
	URL      string
	AuthUser string
	AuthPass string
	LocalDir string
	// Branch is only consulted by Clone/Sync (the GitOps reconciler path).
	// Empty means the repo's default branch.
	Branch string
}

// run executes git with the credentials passed through git's environment
// config (GIT_CONFIG_COUNT/KEY/VALUE) as an Authorization header. They never
// appear in the URL, the command line (visible to every process), the
// clone's .git/config, or error messages. Prompts are disabled, so missing
// or wrong credentials fail instead of hanging.
func (g *GitRepo) run(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
	// Only over HTTPS: never send credentials in cleartext.
	if g.AuthUser != "" && g.AuthPass != "" && strings.HasPrefix(g.URL, "https://") {
		basic := base64.StdEncoding.EncodeToString([]byte(g.AuthUser + ":" + g.AuthPass))
		cmd.Env = append(cmd.Env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+basic,
		)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("git is not installed")
	}
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("git %s timed out after %s", args[0], gitTimeout)
	}
	return fmt.Errorf("git %s failed: %s", args[0], g.redact(lastLines(out.String(), 5)))
}

// redact removes the password from git output in case a URL with
// credentials from an older version is still in .git/config.
func (g *GitRepo) redact(s string) string {
	if g.AuthPass != "" {
		s = strings.ReplaceAll(s, g.AuthPass, "***")
	}
	return s
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

func (g *GitRepo) Clone() error {
	args := []string{"clone"}
	if g.Branch != "" {
		args = append(args, "-b", g.Branch, "--single-branch")
	}
	args = append(args, "--", g.URL, g.LocalDir)
	if err := g.run(args...); err != nil {
		os.RemoveAll(g.LocalDir) // a half-finished clone would be "synced" forever
		return err
	}
	return nil
}

// scrubRemote points origin at the plain URL. Clones made by older versions
// stored the URL with the credentials embedded.
func (g *GitRepo) scrubRemote() error {
	return g.run("-C", g.LocalDir, "remote", "set-url", "origin", g.URL)
}

// Pull updates an existing repository
func (g *GitRepo) Pull() error {
	if err := g.scrubRemote(); err != nil {
		return err
	}
	return g.run("-C", g.LocalDir, "pull", "--ff-only")
}

// Sync brings LocalDir to exactly match the remote branch tip — fetch then
// hard-reset, rather than a merge-style Pull, so an automated reconciler
// never has to deal with local merge conflicts. Nothing is ever committed
// locally; this directory is a read-only mirror.
func (g *GitRepo) Sync() error {
	ref := g.Branch
	if ref == "" {
		ref = "HEAD"
	}
	if err := g.scrubRemote(); err != nil {
		return err
	}
	if err := g.run("-C", g.LocalDir, "fetch", "--depth", "1", "origin", ref); err != nil {
		return err
	}
	return g.run("-C", g.LocalDir, "reset", "--hard", "FETCH_HEAD")
}

// HeadSHA returns the current commit hash checked out at LocalDir.
func (g *GitRepo) HeadSHA() (string, error) {
	out, err := exec.Command("git", "-C", g.LocalDir, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse failed: %s", strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

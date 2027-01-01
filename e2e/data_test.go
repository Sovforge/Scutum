//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"
)

// secret://<name> in a Compose file resolves to the stored value at deploy
// time, an unknown name fails the deploy, and the access is audited.
func TestComposeSecretReference(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	hub := env.Start("hub", NodeOpts{DockerSock: true})
	hub.SetupHub()

	hub.Admin.MustDo(t, "POST", "/secrets", map[string]string{"name": "db-pass", "value": "e2e-Secret-Value-42"}, nil, 200, 201)

	project := env.prefix + "-app"
	t.Cleanup(func() {
		if ids, _ := docker("ps", "-aq", "--filter", "label=com.docker.compose.project="+project); ids != "" {
			docker(append([]string{"rm", "-f"}, strings.Fields(ids)...)...) //nolint:errcheck
		}
		docker("network", "rm", project+"_default") //nolint:errcheck
	})
	compose := "services:\n  app:\n    image: alpine:3.21\n    command: [\"sleep\", \"600\"]\n    environment:\n      DB_PASS: secret://db-pass\n"
	hub.Admin.MustDo(t, "POST", "/docker/deploy-compose?project="+project, compose, nil, 200)

	var env1 string
	waitFor(t, 60*time.Second, "compose container running", func() (bool, string) {
		id, _ := docker("ps", "-q", "--filter", "label=com.docker.compose.project="+project)
		if id == "" {
			return false, "no container"
		}
		env1, _ = docker("inspect", strings.Fields(id)[0], "--format", "{{range .Config.Env}}{{println .}}{{end}}")
		return true, ""
	})
	if !strings.Contains(env1, "DB_PASS=e2e-Secret-Value-42") {
		t.Fatalf("secret not resolved in the container env:\n%s", env1)
	}

	hub.Admin.MustDo(t, "POST", "/docker/deploy-compose?project="+project+"x",
		"services:\n  app:\n    image: alpine:3.21\n    environment:\n      X: secret://does-not-exist\n", nil, 400)

	var logs []struct {
		Action string `json:"action"`
	}
	hub.Admin.MustDo(t, "GET", "/audit/logs", nil, &logs, 200)
	found := false
	for _, l := range logs {
		found = found || l.Action == "SECRET_ACCESSED"
	}
	if !found {
		t.Error("no SECRET_ACCESSED audit entry")
	}
}

// Turning on DB_ENCRYPTION converts the existing database: the data stays,
// and no unencrypted copy is left on disk.
func TestEncryptedSQLiteConversion(t *testing.T) {
	t.Parallel()
	env := newEnv(t)
	hub := env.Start("hub", NodeOpts{})
	hub.SetupHub()
	const marker = "marker-user-e2e"
	hub.Admin.MustDo(t, "POST", "/users", map[string]any{"username": marker, "password": "Marker-Pass-2026-xyz!", "roles": []string{"viewer"}}, nil, 200, 201)

	hub.Recreate("DB_ENCRYPTION=true")

	if raw := hub.Admin.MustDo(t, "GET", "/users", nil, nil, 200); !strings.Contains(raw, marker) {
		t.Fatal("data lost in the conversion")
	}
	ls, _ := hub.Exec("ls", "/data")
	if strings.Contains(ls, "pre-encryption") {
		t.Errorf("plaintext copy left behind: %s", ls)
	}
	if out, err := hub.Exec("grep", "-rl", marker, "/data"); err == nil && out != "" {
		t.Errorf("the marker is readable in plaintext in: %s", out)
	}
}

// Scutum on PostgreSQL and MySQL: setup, data and the login lockout state
// survive a restart.
func TestDatabases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, image, dsn string
		args             []string
		ready            []string
	}{
		{"postgres", "postgres:17-alpine", "postgres://postgres:pw@db:5432/scutum?sslmode=disable",
			[]string{"-e", "POSTGRES_PASSWORD=pw", "-e", "POSTGRES_DB=scutum"},
			[]string{"pg_isready", "-U", "postgres", "-d", "scutum"}},
		{"mysql", "mysql:8.4", "mysql://root:pw@tcp(db:3306)/scutum",
			[]string{"-e", "MYSQL_ROOT_PASSWORD=pw", "-e", "MYSQL_DATABASE=scutum"},
			[]string{"mysql", "-uroot", "-ppw", "-e", "SELECT 1", "scutum"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newEnv(t)
			db := env.runAux("db", append(tc.args, tc.image)...)
			waitFor(t, 180*time.Second, tc.name+" ready", func() (bool, string) {
				out, err := docker(append([]string{"exec", db}, tc.ready...)...)
				return err == nil, out
			})

			hub := env.Start("hub", NodeOpts{Env: []string{"DATABASE_URL=" + tc.dsn}})
			hub.SetupHub()
			hub.Admin.MustDo(t, "POST", "/users", map[string]any{"username": "dana", "password": "Dana-Db-Pass-2026-xyz!", "roles": []string{"viewer"}}, nil, 200, 201)
			for i := 0; i < 5; i++ {
				hub.Anon().Do("POST", "/auth/login", map[string]string{"username": "dana", "password": "wrong"}, nil) //nolint:errcheck
				time.Sleep(600 * time.Millisecond)
			}

			hub.Restart()
			hub.Admin = hub.Login(adminUser, adminPassword)
			if raw := hub.Admin.MustDo(t, "GET", "/users", nil, nil, 200); !strings.Contains(raw, "dana") {
				t.Fatal("user lost across restart")
			}
			_, body, _ := hub.Anon().Do("POST", "/auth/login", map[string]string{"username": "dana", "password": "Dana-Db-Pass-2026-xyz!"}, nil)
			if !strings.Contains(body, "too_many_attempts") {
				t.Errorf("backoff not kept across restart: %s", body)
			}
		})
	}
}

//go:build e2e

// Package e2e runs Scutum end to end: real containers from the built image,
// a real WireGuard mesh between them, driven through the HTTP API the way a
// user or the UI would. It catches what unit tests can't: missing binaries
// in the image, TLS between nodes, the mesh, the database drivers.
//
// Run it with the image built first:
//
//	docker build -t scutum:e2e .
//	go test -tags e2e ./e2e/ -v -timeout 30m
//
// SCUTUM_E2E_IMAGE picks another image. The tests need Docker, and
// containers get NET_ADMIN and /dev/net/tun for WireGuard.
package e2e

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	apiPort       = "8443"
	setupCode     = "e2e-setup-code-0123456789"
	adminUser     = "admin"
	adminPassword = "E2e-Admin-Pass-2026!"
)

func image() string {
	if v := os.Getenv("SCUTUM_E2E_IMAGE"); v != "" {
		return v
	}
	return "scutum:e2e"
}

func TestMain(m *testing.M) {
	if err := exec.Command("docker", "image", "inspect", image()).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: image %s not found; build it first (docker build -t %s .)\n", image(), image())
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// ── docker ────────────────────────────────────────────────────────────────

func docker(args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := docker(args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// ── environment ───────────────────────────────────────────────────────────

// Env is one isolated test environment: a Docker network plus the
// containers and volumes started on it, all removed when the test ends.
type Env struct {
	t       *testing.T
	prefix  string
	network string
	certs   *certAuthority

	mu         sync.Mutex
	containers []string
	volumes    []string
}

func newEnv(t *testing.T) *Env {
	t.Helper()
	b := make([]byte, 3)
	rand.Read(b) //nolint:errcheck
	e := &Env{t: t, prefix: "e2e" + hex.EncodeToString(b), certs: newCA(t)}
	e.network = e.prefix
	mustDocker(t, "network", "create", e.network)
	t.Cleanup(e.cleanup)
	return e
}

func (e *Env) cleanup() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.t.Failed() {
		for _, c := range e.containers {
			if logs, err := docker("logs", "--tail", "60", c); err == nil {
				e.t.Logf("── last log lines of %s ──\n%s", c, logs)
			}
		}
	}
	for _, c := range e.containers {
		docker("rm", "-f", "-v", c) //nolint:errcheck
	}
	for _, v := range e.volumes {
		docker("volume", "rm", "-f", v) //nolint:errcheck
	}
	docker("network", "rm", e.network) //nolint:errcheck
}

func (e *Env) name(short string) string { return e.prefix + "-" + short }

func (e *Env) track(container string, volumes ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers = append(e.containers, container)
	e.volumes = append(e.volumes, volumes...)
}

// runAux starts a helper container (database, ...) on the network.
func (e *Env) runAux(short string, args ...string) string {
	name := e.name(short)
	e.track(name)
	mustDocker(e.t, append([]string{"run", "-d", "--name", name, "--network", e.network, "--network-alias", short}, args...)...)
	return name
}

// ── nodes ─────────────────────────────────────────────────────────────────

// NodeOpts configures a Scutum container.
type NodeOpts struct {
	Env        []string // extra KEY=VALUE
	MTLS       bool     // require client certificates (CA_CERT_FILE)
	DockerSock bool     // mount the host's Docker socket
}

// Node is a running Scutum container.
type Node struct {
	env       *Env
	Short     string // network alias, e.g. "hub"
	Container string
	URL       string // https://127.0.0.1:<port>/api
	opts      NodeOpts
	Admin     *Client
	Setup     map[string]any
}

// MeshIP is the node's WireGuard address without the prefix length.
func (n *Node) MeshIP() string {
	wg, _ := n.Setup["wireguard"].(map[string]any)
	addr, _ := wg["address"].(string)
	ip, _, _ := strings.Cut(addr, "/")
	return ip
}

// Start creates and starts a Scutum container (not yet set up).
func (e *Env) Start(short string, opts NodeOpts) *Node {
	e.t.Helper()
	n := &Node{env: e, Short: short, Container: e.name(short), opts: opts}
	n.create(true)
	return n
}

func (n *Node) create(copyCerts bool) {
	e, t := n.env, n.env.t
	t.Helper()
	data, secrets := n.Container+"-data", n.Container+"-secrets"
	args := []string{"create", "--name", n.Container, "--network", e.network, "--network-alias", n.Short,
		"--cap-add", "NET_ADMIN", "--device", "/dev/net/tun",
		"--add-host", "host.docker.internal:host-gateway",
		"-p", "127.0.0.1::" + apiPort,
		"-e", "PORT=" + apiPort, "-e", "DATA_DIR=/data", "-e", "SECRETS_DIR=/secrets",
		"-e", "CERT_FILE=/secrets/server.crt", "-e", "KEY_FILE=/secrets/server.key",
		"-e", "SETUP_CODE=" + setupCode, "-e", "AUDIT_ENABLED=true",
		"-v", data + ":/data", "-v", secrets + ":/secrets"}
	if n.opts.MTLS {
		args = append(args, "-e", "CA_CERT_FILE=/secrets/ca.crt")
	}
	if n.opts.DockerSock {
		args = append(args, "-v", "/var/run/docker.sock:/var/run/docker.sock")
	}
	for _, kv := range n.opts.Env {
		args = append(args, "-e", kv)
	}
	args = append(args, image())
	e.track(n.Container, data, secrets)
	mustDocker(t, args...)
	if copyCerts {
		dir := e.certs.issue(t, n.Short)
		mustDocker(t, "cp", dir+"/.", n.Container+":/secrets/")
	}
	mustDocker(t, "start", n.Container)
	n.readPort()
	n.waitReady()
}

// readPort looks up the host port Docker published the API on; it changes
// whenever the container restarts.
func (n *Node) readPort() {
	port := mustDocker(n.env.t, "port", n.Container, apiPort+"/tcp")
	_, p, _ := strings.Cut(strings.Split(port, "\n")[0], ":")
	n.URL = "https://127.0.0.1:" + p + "/api"
	if n.Admin != nil {
		n.Admin.Base = n.URL
	}
}

// Recreate replaces the container, keeping its data and secrets volumes,
// with extra environment variables (e.g. to turn on DB encryption).
func (n *Node) Recreate(extraEnv ...string) {
	n.env.t.Helper()
	mustDocker(n.env.t, "rm", "-f", n.Container)
	n.opts.Env = append(n.opts.Env, extraEnv...)
	n.create(false)
	if n.Admin != nil {
		n.Admin = n.Login(adminUser, adminPassword)
	}
}

// Restart restarts the container in place.
func (n *Node) Restart() {
	n.env.t.Helper()
	mustDocker(n.env.t, "restart", n.Container)
	n.readPort()
	n.waitReady()
}

func (n *Node) waitReady() {
	t := n.env.t
	t.Helper()
	c := n.Anon()
	waitFor(t, 90*time.Second, n.Short+" API up", func() (bool, string) {
		st, body, err := c.Do("GET", "/setup/status", nil, nil)
		if err != nil {
			return false, err.Error()
		}
		return st == 200, fmt.Sprintf("%d %s", st, body)
	})
}

// Exec runs a command inside the node's container.
func (n *Node) Exec(cmd ...string) (string, error) {
	return docker(append([]string{"exec", n.Container}, cmd...)...)
}

// Ping reports whether ip answers one ICMP echo from inside the node.
func (n *Node) Ping(ip string) bool {
	_, err := n.Exec("ping", "-c", "1", "-W", "2", ip)
	return err == nil
}

// SetupHub runs first-run setup as a hub and logs in as admin.
func (n *Node) SetupHub() {
	t := n.env.t
	t.Helper()
	n.setup(map[string]any{
		"install_type": "hub",
		"wireguard":    map[string]any{"listen_port": 51820, "address": "10.100.0.1/24"},
	})
}

// SetupRemote joins this node to hub with a one-time join token.
func (n *Node) SetupRemote(hub *Node) {
	t := n.env.t
	t.Helper()
	var tok struct {
		Token string `json:"token"`
	}
	hub.Admin.MustDo(t, "POST", "/nodes/join-tokens", map[string]any{"hub_url": "https://" + hub.Short + ":" + apiPort}, &tok, 200, 201)
	n.setup(map[string]any{"install_type": "remote", "join_token": tok.Token, "wireguard": map[string]any{}})
}

func (n *Node) setup(extra map[string]any) {
	t := n.env.t
	t.Helper()
	body := map[string]any{
		"setup_code": setupCode,
		"kms":        map[string]any{"provider": "local", "local": map[string]any{"key_file": "/secrets/kms.key"}},
		"admin":      map[string]any{"username": adminUser, "password": adminPassword},
		"recovery":   map[string]any{"n_shares": 3, "threshold": 2},
	}
	for k, v := range extra {
		body[k] = v
	}
	n.Setup = map[string]any{}
	n.Anon().MustDo(t, "POST", "/setup", body, &n.Setup, 200, 201)
	// Remotes have no local accounts: they are managed from the hub.
	if extra["install_type"] == "hub" {
		n.Admin = n.Login(adminUser, adminPassword)
	}
}

// Login returns a client with a session for user.
func (n *Node) Login(user, password string) *Client {
	t := n.env.t
	t.Helper()
	var out struct {
		Token string `json:"token"`
	}
	n.Anon().MustDo(t, "POST", "/auth/login", map[string]string{"username": user, "password": password}, &out, 200)
	c := n.Anon()
	c.Token = out.Token
	return c
}

// Anon returns a client without credentials.
func (n *Node) Anon() *Client {
	c := &Client{Base: n.URL, Header: http.Header{}}
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test certs
	if n.opts.MTLS {
		cert := n.env.certs.clientCert(n.env.t)
		tr.TLSClientConfig.Certificates = []tls.Certificate{cert}
	}
	c.HTTP = &http.Client{Timeout: 60 * time.Second, Transport: tr}
	return c
}

// NodeID looks up a node's ID on the hub by its mesh IP.
func (hub *Node) NodeID(t *testing.T, member *Node) string {
	t.Helper()
	var nodes []struct {
		ID      string `json:"id"`
		Address string `json:"address"`
	}
	hub.Admin.MustDo(t, "GET", "/nodes", nil, &nodes, 200)
	for _, nd := range nodes {
		if strings.HasPrefix(nd.Address, member.MeshIP()+":") || nd.Address == member.MeshIP() {
			return nd.ID
		}
	}
	t.Fatalf("node %s (%s) not on the hub: %+v", member.Short, member.MeshIP(), nodes)
	return ""
}

// ── API client ────────────────────────────────────────────────────────────

type Client struct {
	Base   string
	Token  string
	Header http.Header
	HTTP   *http.Client
}

// Do sends a JSON request and decodes a JSON answer into out (if non-nil).
func (c *Client) Do(method, path string, body, out any) (int, string, error) {
	var rd io.Reader
	ctype := "application/json"
	switch b := body.(type) {
	case nil:
	case string:
		rd, ctype = strings.NewReader(b), "application/yaml"
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.Base+path, rd)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", ctype)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	for k, v := range c.Header {
		req.Header[k] = v
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, string(raw), fmt.Errorf("decode: %w", err)
		}
	}
	return resp.StatusCode, string(raw), nil
}

// MustDo is Do that fails the test unless the status is one of want.
func (c *Client) MustDo(t *testing.T, method, path string, body, out any, want ...int) string {
	t.Helper()
	st, raw, err := c.Do(method, path, body, out)
	if err != nil {
		t.Fatalf("%s %s: %v (%d %s)", method, path, err, st, short(raw))
	}
	for _, w := range want {
		if st == w {
			return raw
		}
	}
	t.Fatalf("%s %s: status %d, want %v: %s", method, path, st, want, short(raw))
	return raw
}

// secretFields are redacted from bodies printed in failures (CI logs can be
// public, and setup answers carry recovery shares and codes).
var secretFields = regexp.MustCompile(`"(recovery_shares|admin_recovery_codes|token|key|hmac_key|secret)":\s*("[^"]*"|\[[^\]]*\])`)

func short(body string) string {
	body = secretFields.ReplaceAllString(body, `"$1":"<redacted>"`)
	if len(body) > 400 {
		body = body[:400] + "…"
	}
	return body
}

// WithHeader returns a copy of c that sends an extra header.
func (c *Client) WithHeader(k, v string) *Client {
	cp := *c
	cp.Header = c.Header.Clone()
	cp.Header.Set(k, v)
	return &cp
}

// ── helpers ───────────────────────────────────────────────────────────────

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		ok, info := cond()
		if ok {
			return
		}
		last = info
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s (last: %s)", timeout, what, last)
		}
		time.Sleep(time.Second)
	}
}

// Receiver collects HTTP POSTs (webhooks, audit forwarding) sent by the
// containers to http://host.docker.internal:<port>/<path>.
type Receiver struct {
	URL string // as the containers reach it
	mu  sync.Mutex
	got []Received
}

type Received struct {
	Path   string
	Header http.Header
	Body   []byte
}

func newReceiver(t *testing.T) *Receiver {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &Receiver{URL: fmt.Sprintf("http://host.docker.internal:%d", ln.Addr().(*net.TCPAddr).Port)}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, Received{Path: req.URL.Path, Header: req.Header.Clone(), Body: body})
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })
	return r
}

// All returns what was received on path.
func (r *Receiver) All(path string) []Received {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Received
	for _, g := range r.got {
		if g.Path == path {
			out = append(out, g)
		}
	}
	return out
}

// Events returns the X-Scutum-Event values received on path.
func (r *Receiver) Events(path string) []string {
	var out []string
	for _, g := range r.All(path) {
		out = append(out, g.Header.Get("X-Scutum-Event"))
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ── certificates ──────────────────────────────────────────────────────────

type certAuthority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	dir     string
}

func newCA(t *testing.T) *certAuthority {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Scutum e2e CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &certAuthority{cert: cert, key: key, certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), dir: t.TempDir()}
}

// issue writes server.crt/server.key (for host, valid as server and client)
// and ca.crt into a new directory and returns it.
func (ca *certAuthority) issue(t *testing.T, host string) string {
	t.Helper()
	certPEM, keyPEM := ca.sign(t, host, []string{host, "localhost"})
	dir := filepath.Join(ca.dir, host)
	os.MkdirAll(dir, 0o755) //nolint:errcheck
	for f, b := range map[string][]byte{"server.crt": certPEM, "server.key": keyPEM, "ca.crt": ca.certPEM} {
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// clientCert is a certificate the test process presents under mTLS.
func (ca *certAuthority) clientCert(t *testing.T) tls.Certificate {
	t.Helper()
	certPEM, keyPEM := ca.sign(t, "e2e-client", nil)
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (ca *certAuthority) sign(t *testing.T, cn string, dns []string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: cn}, DNSNames: dns,
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

//go:build !embed_wireguard
// +build !embed_wireguard

package utils

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

type CommandRunner interface {
	Run(name string, args ...string) error
	Output(name string, args ...string) ([]byte, error)
	CombinedOutput(name string, args ...string) ([]byte, error)
	StdinPipe(name string, args ...string) (PipeWriter, error)
}

type PipeWriter interface {
	Write([]byte) error
	Close() error
}

type realCommandRunner struct{}

func (r *realCommandRunner) Run(name string, args ...string) error {
	return exec.Command(name, args...).Run()
}

func (r *realCommandRunner) Output(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}

func (r *realCommandRunner) CombinedOutput(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func (r *realCommandRunner) StdinPipe(name string, args ...string) (PipeWriter, error) {
	cmd := exec.Command(name, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	cmd.Start()
	return &pipeWriter{stdin: stdin, cmd: cmd}, nil
}

type pipeWriter struct {
	stdin io.WriteCloser
	cmd   *exec.Cmd
}

func (p *pipeWriter) Write(data []byte) error {
	_, err := p.stdin.Write(data)
	return err
}

func (p *pipeWriter) Close() error {
	p.stdin.Close()
	return p.cmd.Wait()
}

var DefaultCommandRunner CommandRunner = &realCommandRunner{}

func SetCommandRunner(runner CommandRunner) {
	DefaultCommandRunner = runner
}

func GenerateKey() (string, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", fmt.Errorf("cryptographic failure: %v", err)
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

type InterfaceConfig struct {
	Name       string
	PrivateKey string
	Address    string
	Port       int
	MTU        int
}

type SetupResult struct {
	PublicKey  string
	Address    string
	ListenPort int
}

func SetupInterface(cfg InterfaceConfig) (*SetupResult, error) {
	runner := DefaultCommandRunner
	name := cfg.Name

	runner.Run("ip", "link", "delete", name)

	if err := ensureWireGuardInterface(runner, name); err != nil {
		return nil, err
	}

	if _, err := runner.Output("ip", "addr", "add", cfg.Address, "dev", name); err != nil {
		runner.Run("ip", "link", "delete", name)
		return nil, fmt.Errorf("assign address: %w", err)
	}

	pipe, err := runner.StdinPipe("wg", "set", name, "listen-port", fmt.Sprint(cfg.Port), "private-key", "/dev/stdin")
	if err != nil {
		runner.Run("ip", "link", "delete", name)
		return nil, fmt.Errorf("config wg: %w", err)
	}

	pipe.Write([]byte(cfg.PrivateKey))
	pipe.Close()

	if cfg.MTU > 0 {
		if _, err := runner.Output("ip", "link", "set", "dev", name, "mtu", fmt.Sprint(cfg.MTU)); err != nil {
		}
	}

	if _, err := runner.Output("ip", "link", "set", name, "up"); err != nil {
		runner.Run("ip", "link", "delete", name)
		return nil, fmt.Errorf("set up: %w", err)
	}

	publicKey, _ := runner.Output("wg", "show", name, "public-key")

	return &SetupResult{
		// `wg show` ends its output with a newline; keys are stored and
		// passed to `wg set` as-is, so it must not be part of the key.
		PublicKey:  strings.TrimSpace(string(publicKey)),
		Address:    cfg.Address,
		ListenPort: cfg.Port,
	}, nil
}

// SetInterfaceMTU applies an MTU change to an already-up WireGuard interface
// live — unlike the listen port or address, MTU can be changed without
// tearing down the tunnel, so Settings → Mesh can apply it immediately
// instead of just persisting it for the next restart.
func SetInterfaceMTU(ifaceName string, mtu int) error {
	runner := DefaultCommandRunner
	_, err := runner.Output("ip", "link", "set", "dev", ifaceName, "mtu", fmt.Sprint(mtu))
	return err
}

func UpdatePeerEndpoint(ifaceName, publicKey, endpoint string) error {
	runner := DefaultCommandRunner
	out, err := runner.CombinedOutput("wg", "set", ifaceName, "peer", publicKey, "endpoint", endpoint)
	if err != nil {
		return fmt.Errorf("%w: %s", err, string(out))
	}
	return nil
}

// AddPeer adds or updates a peer. endpoint may be empty for a peer that dials
// in, such as a Remote behind NAT; WireGuard learns it from the first handshake.
func AddPeer(ifaceName string, publicKey string, endpoint string, allowedIPs string, keepalive int) error {
	runner := DefaultCommandRunner
	publicKey = strings.TrimSpace(publicKey)
	args := []string{"set", ifaceName, "peer", publicKey}
	if endpoint != "" {
		args = append(args, "endpoint", endpoint)
	}
	args = append(args, "allowed-ips", allowedIPs)
	if keepalive > 0 {
		args = append(args, "persistent-keepalive", fmt.Sprint(keepalive))
	}
	out, err := runner.CombinedOutput("wg", args...)
	if err != nil {
		return fmt.Errorf("%w: %s", err, string(out))
	}
	return nil
}

func GetStatus(ifaceName string) (string, error) {
	runner := DefaultCommandRunner
	out, err := runner.Output("wg", "show", ifaceName)
	return string(out), err
}

func GetDump(ifaceName string) (string, error) {
	runner := DefaultCommandRunner
	out, err := runner.Output("wg", "show", ifaceName, "dump")
	return string(out), err
}

// GetPeerEndpoint returns the current endpoint recorded by WireGuard's kernel
// state for the given peer. WireGuard updates this automatically whenever it
// receives an authenticated packet from a new source address (e.g. after a
// NAT roam), so this reflects the peer's real current address more accurately
// than anything stored in the application database.
//
// Returns ("", nil) when the peer is known but has no endpoint yet (has never
// connected). Returns an error when the peer is not found in the interface.
func GetPeerEndpoint(ifaceName, publicKey string) (string, error) {
	out, err := DefaultCommandRunner.Output("wg", "show", ifaceName, "endpoints")
	if err != nil {
		return "", fmt.Errorf("wg show endpoints: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != publicKey {
			continue
		}
		if fields[1] == "(none)" {
			return "", nil
		}
		return fields[1], nil
	}
	return "", fmt.Errorf("peer not found in wg show endpoints")
}

// GetPeerEndpoints returns the current endpoint of every peer on the interface
// that has one, keyed by public key.
func GetPeerEndpoints(ifaceName string) (map[string]string, error) {
	out, err := DefaultCommandRunner.Output("wg", "show", ifaceName, "endpoints")
	if err != nil {
		return nil, fmt.Errorf("wg show endpoints: %w", err)
	}
	endpoints := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[1] == "(none)" {
			continue
		}
		endpoints[fields[0]] = fields[1]
	}
	return endpoints, nil
}

func DeleteInterface(name string) error {
	runner := DefaultCommandRunner
	return runner.Run("ip", "link", "delete", name)
}

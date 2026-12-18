// Package jointoken implements one-time join tokens. An admin creates one on
// the hub and pastes it into a Remote's setup wizard. It carries everything
// the Remote needs to configure its tunnel and enroll itself with the hub.
package jointoken

import (
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Prefix starts every encoded token, so a pasted value is easy to recognise.
const Prefix = "scutum-join-v1."

// TTL is how long a join token stays valid.
const TTL = 24 * time.Hour

// Token is the decoded content of a join token.
type Token struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
	// Expires is a Unix timestamp.
	Expires int64 `json:"exp"`

	// HubAPI is the hub's public API base URL, e.g. https://203.0.113.10:8080.
	HubAPI string `json:"api"`
	// HubCertSHA256 pins the hub's TLS certificate (hex SHA-256 of the leaf
	// certificate). Empty means normal certificate verification (ACME).
	HubCertSHA256 string `json:"fp,omitempty"`

	HubEndpoint   string `json:"wg_endpoint"`
	HubPublicKey  string `json:"wg_public_key"`
	HubAllowedIPs string `json:"allowed_ips"`
	// HubAPIAddress is the hub's API address inside the mesh (mesh IP:port).
	HubAPIAddress string `json:"hub_api_address"`
	// HubHMACKey is the hub proxy key, base64.
	HubHMACKey string `json:"hub_hmac_key"`
	// Address is the mesh address reserved for the Remote, in CIDR form.
	Address string `json:"address"`
}

// Encode returns the token as a single pasteable string.
func (t Token) Encode() (string, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return Prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// Decode parses a token string. It does not check expiry.
func Decode(s string) (Token, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, Prefix) {
		return Token{}, errors.New("not a Scutum join token")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, Prefix))
	if err != nil {
		return Token{}, fmt.Errorf("join token is damaged: %w", err)
	}
	var t Token
	if err := json.Unmarshal(b, &t); err != nil {
		return Token{}, fmt.Errorf("join token is damaged: %w", err)
	}
	if t.ID == "" || t.Secret == "" || t.HubAPI == "" || t.HubPublicKey == "" || t.HubEndpoint == "" || t.Address == "" {
		return Token{}, errors.New("join token is incomplete")
	}
	return t, nil
}

// HashSecret returns the value the hub stores instead of the token secret.
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// SecretMatches compares a presented secret with a stored hash in constant time.
func SecretMatches(secret, storedHash string) bool {
	return subtle.ConstantTimeCompare([]byte(HashSecret(secret)), []byte(storedHash)) == 1
}

// CertFingerprint returns the hex SHA-256 of the first certificate in PEM data.
func CertFingerprint(pemData []byte) (string, error) {
	block, _ := pem.Decode(pemData)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", errors.New("no certificate found")
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:]), nil
}

// HTTPClient returns a client for calling the hub's public API. With a pinned
// fingerprint it accepts only that exact certificate (the hub usually has a
// self-signed one); without one it verifies normally.
func HTTPClient(pinnedSHA256 string) *http.Client {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if pinnedSHA256 != "" {
		want := strings.ToLower(pinnedSHA256)
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // replaced by the pin check below
		tlsCfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("hub presented no certificate")
			}
			sum := sha256.Sum256(rawCerts[0])
			if hex.EncodeToString(sum[:]) != want {
				return errors.New("hub certificate does not match the join token; it may have been rotated, or the connection is being intercepted")
			}
			return nil
		}
	}
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsCfg}}
}

// NextFreeAddress returns the first host address in subnet that is not in
// used, in CIDR form with the subnet's prefix length (e.g. "10.100.5.7/24").
// subnet may be given as an interface address such as "10.100.5.1/24".
func NextFreeAddress(subnet string, used map[netip.Addr]bool) (string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(subnet))
	if err != nil {
		return "", fmt.Errorf("invalid mesh subnet %q: %w", subnet, err)
	}
	if !prefix.Addr().Is4() {
		return "", errors.New("automatic address allocation supports IPv4 mesh subnets only")
	}
	prefix = prefix.Masked()
	if prefix.Bits() > 30 {
		return "", fmt.Errorf("mesh subnet %s is too small", prefix)
	}
	broadcast := lastAddr(prefix)
	for a := prefix.Addr().Next(); a.IsValid() && a.Less(broadcast); a = a.Next() {
		if !used[a] {
			return fmt.Sprintf("%s/%d", a, prefix.Bits()), nil
		}
	}
	return "", fmt.Errorf("no free addresses left in %s", prefix)
}

// SubnetOf returns the network of an interface address, e.g. "10.100.5.1/24" -> "10.100.5.0/24".
func SubnetOf(ifaceAddr string) (string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(ifaceAddr))
	if err != nil {
		return "", err
	}
	return prefix.Masked().String(), nil
}

// HostOf returns the address in a CIDR, host:port or bare IP string, or the
// zero Addr if there is none.
func HostOf(s string) netip.Addr {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr()
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	a, _ := netip.ParseAddr(s)
	return a
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v |= (1 << (32 - p.Bits())) - 1
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

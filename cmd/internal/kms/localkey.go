package kms

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const erkDigestLabel = "scutum-erk-digest-v1"

type LocalKeyProvider struct {
	mu        sync.RWMutex
	masterKey []byte
	path      string // key file; SaveMasterKey writes the active key here
}

// ErrLocalKeyMissing is returned by LoadLocalKeyProvider when the key file
// doesn't exist.
var ErrLocalKeyMissing = errors.New("local KMS key file is missing")

// LoadLocalKeyProvider is NewLocalKeyProvider for a key that must already
// exist: once Scutum is set up, everything in the database is sealed with
// that key, and generating a new one would leave it all unreadable.
func LoadLocalKeyProvider(keyFilePath string) (*LocalKeyProvider, error) {
	if _, err := os.Stat(keyFilePath); os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: %s", ErrLocalKeyMissing, keyFilePath)
	}
	return NewLocalKeyProvider(keyFilePath)
}

// NewLocalKeyProviderFromKey returns a provider for an existing 32-byte key
// that SaveMasterKey writes to path.
func NewLocalKeyProviderFromKey(key []byte, path string) (*LocalKeyProvider, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("master key must be 32 bytes, got %d", len(key))
	}
	k := make([]byte, 32)
	copy(k, key)
	return &LocalKeyProvider{masterKey: k, path: path}, nil
}

// SaveMasterKey writes the active key to the provider's key file,
// atomically (temp file + rename), so a crash never leaves a half-written
// key behind.
func (p *LocalKeyProvider) SaveMasterKey() error {
	p.mu.RLock()
	key := append([]byte(nil), p.masterKey...)
	path := p.path
	p.mu.RUnlock()
	if len(key) != 32 {
		return fmt.Errorf("localkey: no active key to save")
	}
	if path == "" {
		return fmt.Errorf("localkey: key file path unknown")
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".master-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := fmt.Fprintf(tmp, "%s\n", hex.EncodeToString(key)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// NewLocalKeyProvider loads a 32-byte hex-encoded master key from a file.
// If the file does not exist, a new key is generated and saved.
func NewLocalKeyProvider(keyFilePath string) (*LocalKeyProvider, error) {
	data, err := os.ReadFile(keyFilePath)
	if os.IsNotExist(err) {
		return generateLocalKey(keyFilePath)
	}
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, fmt.Errorf("decode master key: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("master key must be 32 bytes, got %d", len(key))
	}
	return &LocalKeyProvider{masterKey: key, path: keyFilePath}, nil
}

func generateLocalKey(path string) (*LocalKeyProvider, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate master key: %w", err)
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("create key directory: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("create key file: %w", err)
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%s\n", hex.EncodeToString(key)); err != nil {
		return nil, fmt.Errorf("write master key: %w", err)
	}
	return &LocalKeyProvider{masterKey: key, path: path}, nil
}

// Encrypt wraps plaintext (a DEK) using AES-256-GCM with the master key.
func (p *LocalKeyProvider) Encrypt(_ context.Context, plaintext []byte) ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.masterKey == nil {
		return nil, fmt.Errorf("localkey: provider has been wiped")
	}
	return aesGCMEncrypt(p.masterKey, plaintext)
}

// Decrypt unwraps ciphertext (a wrapped DEK) using the master key.
func (p *LocalKeyProvider) Decrypt(_ context.Context, ciphertext []byte) ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.masterKey == nil {
		return nil, fmt.Errorf("localkey: provider has been wiped")
	}
	return aesGCMDecrypt(p.masterKey, ciphertext)
}

func (p *LocalKeyProvider) Name() string { return "localkey" }

// Wipe zeros and clears the in-memory master key immediately.
// After this call, Encrypt and Decrypt will return errors until
// LoadMasterKey is called with a new key.
func (p *LocalKeyProvider) Wipe() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.masterKey {
		p.masterKey[i] = 0
	}
	p.masterKey = nil
}

// LoadMasterKey installs key as the active master key.
// key must be exactly 32 bytes. The previous key is zeroed before replacement.
func (p *LocalKeyProvider) LoadMasterKey(key []byte) error {
	if len(key) != 32 {
		return fmt.Errorf("localkey: master key must be 32 bytes, got %d", len(key))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Zero the old key before replacing it.
	for i := range p.masterKey {
		p.masterKey[i] = 0
	}
	p.masterKey = make([]byte, 32)
	copy(p.masterKey, key)
	return nil
}

// ExportMasterKey returns a copy of the raw master key for share-generation purposes.
// The caller must zero the returned slice after use.
func (p *LocalKeyProvider) ExportMasterKey() ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.masterKey == nil {
		return nil, fmt.Errorf("localkey: provider has been wiped")
	}
	out := make([]byte, len(p.masterKey))
	copy(out, p.masterKey)
	return out, nil
}

// MasterKeyDigest returns a 16-byte HMAC-SHA256 digest of the master key.
// This is used by recovery to verify a reconstructed key without ever
// exposing the key itself. The digest is deterministic for a given key.
func (p *LocalKeyProvider) MasterKeyDigest() ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.masterKey == nil {
		return nil, fmt.Errorf("localkey: provider has been wiped")
	}
	mac := hmac.New(sha256.New, p.masterKey)
	mac.Write([]byte(erkDigestLabel))
	return mac.Sum(nil)[:16], nil
}

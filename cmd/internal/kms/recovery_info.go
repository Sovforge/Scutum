package kms

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// RecoveryInfoFile records how many recovery shares exist and how many are
// needed (not the shares themselves), next to the local key, so recovery
// can ask for the right number even when the key and the database are
// unreadable.
const RecoveryInfoFile = "recovery.json"

// RecoveryInfo is the content of RecoveryInfoFile.
type RecoveryInfo struct {
	Shares    int `json:"shares"`
	Threshold int `json:"threshold"`
}

// WriteRecoveryInfo stores n and t in dir/RecoveryInfoFile.
func WriteRecoveryInfo(dir string, n, t int) error {
	b, _ := json.Marshal(RecoveryInfo{Shares: n, Threshold: t})
	return os.WriteFile(filepath.Join(dir, RecoveryInfoFile), b, 0600)
}

// ReadRecoveryInfo returns the recorded share count and threshold; ok is
// false when none was recorded (installs set up before it existed).
func ReadRecoveryInfo(dir string) (RecoveryInfo, bool) {
	b, err := os.ReadFile(filepath.Join(dir, RecoveryInfoFile))
	if err != nil {
		return RecoveryInfo{}, false
	}
	var ri RecoveryInfo
	if json.Unmarshal(b, &ri) != nil || ri.Threshold < 2 {
		return RecoveryInfo{}, false
	}
	return ri, true
}

// KeyFilePath is where the provider's key file lives.
func (p *LocalKeyProvider) KeyFilePath() string { return p.path }

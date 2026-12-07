package jointoken

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// DecodeHMACKey accepts the hub proxy key as hex, which is how the hub's
// Nodes page shows it, or as base64, which is what the Kubernetes operator
// and join tokens use. A 32-byte key is 64 hex characters, which is also
// valid base64, so hex has to be tried first.
func DecodeHMACKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if len(s)%2 == 0 {
		if b, err := hex.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return base64.StdEncoding.DecodeString(s)
}

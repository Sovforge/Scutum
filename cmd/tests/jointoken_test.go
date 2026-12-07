package tests

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"scutum/cmd/internal/jointoken"
)

func TestDecodeHMACKeyAcceptsHexAndBase64(t *testing.T) {
	key := bytes.Repeat([]byte{0xab, 0x01}, 16)
	for name, encoded := range map[string]string{
		"hex (hub Nodes page)": hex.EncodeToString(key),
		"base64 (operator)":    base64.StdEncoding.EncodeToString(key),
		"hex with whitespace":  " " + hex.EncodeToString(key) + "\n",
	} {
		got, err := jointoken.DecodeHMACKey(encoded)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, key) {
			t.Errorf("%s: decoded to the wrong key", name)
		}
	}
}

// Package ids generates random identifiers and secrets.
package ids

import (
	"crypto/rand"
	"encoding/hex"
)

// New returns a random 128-bit identifier, hex-encoded (32 chars).
func New() string { return randomHex(16) }

// Token returns a random 256-bit secret, hex-encoded (64 chars).
func Token() string { return randomHex(32) }

func randomHex(n int) string {
	b := make([]byte, n)
	// crypto/rand.Read never returns an error on supported platforms (Go 1.24+).
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

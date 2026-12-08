// Package tokenid is a bearer token's at-rest identity: its hash.
// Stores keep only the hash, and the CLI names a token by it when it
// asks for the token's revocation.
package tokenid

import (
	"crypto/sha256"
	"encoding/hex"
)

// Hash is the at-rest form of a token plaintext (sha256 hex).
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

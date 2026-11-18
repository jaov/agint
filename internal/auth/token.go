// Package auth generates and hashes API tokens.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

const tokenPrefix = "forge_"

// NewToken returns a fresh random API token and the hash that is stored in the
// database. The plaintext token is shown to the user exactly once.
func NewToken() (token, hash string, err error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", fmt.Errorf("generate api token: %w", err)
	}
	token = tokenPrefix + hex.EncodeToString(buf[:])
	return token, HashToken(token), nil
}

// HashToken returns the hex SHA-256 digest of a token, which is what the users
// table stores in api_token_hash.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

package auth

import (
	"strings"
	"testing"
)

func TestNewToken(t *testing.T) {
	token, hash, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	if !strings.HasPrefix(token, tokenPrefix) {
		t.Fatalf("token %q lacks prefix %q", token, tokenPrefix)
	}
	if len(hash) != 64 {
		t.Fatalf("hash length = %d, want 64", len(hash))
	}
	if HashToken(token) != hash {
		t.Fatal("returned hash does not match HashToken")
	}

	other, otherHash, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	if token == other || hash == otherHash {
		t.Fatal("tokens are not unique")
	}
}

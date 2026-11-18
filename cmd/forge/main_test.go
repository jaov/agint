package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"agint/internal/db"
)

func TestUserAndKeyCommands(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	if err := run([]string{"user", "create", "-data-dir", dataDir, "-username", "alice"}, stdout, stderr); err != nil {
		t.Fatalf("user create: %v", err)
	}
	token := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(token, "forge_") {
		t.Fatalf("token = %q", token)
	}

	database, err := db.Open(context.Background(), filepath.Join(dataDir, "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	user, err := database.UserByUsername(context.Background(), "alice")
	if err != nil {
		t.Fatalf("user not created: %v", err)
	}

	// The same username is rejected.
	if err := run([]string{"user", "create", "-data-dir", dataDir, "-username", "alice"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("duplicate user create succeeded")
	}

	// Rotation invalidates nothing else but produces a new token.
	stdout.Reset()
	if err := run([]string{"user", "token", "-data-dir", dataDir, "-username", "alice"}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("user token: %v", err)
	}
	if rotated := strings.TrimSpace(stdout.String()); rotated == token || !strings.HasPrefix(rotated, "forge_") {
		t.Fatalf("rotated token = %q", rotated)
	}

	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	pubPath := keyPath + ".pub"
	writeTestKey(t, keyPath, pubPath)
	stdout.Reset()
	if err := run([]string{"key", "add", "-data-dir", dataDir, "-username", "alice", "-key", pubPath}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("key add: %v", err)
	}
	fingerprint := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(fingerprint, "SHA256:") {
		t.Fatalf("fingerprint = %q", fingerprint)
	}
	if _, err := database.UserByPublicKey(context.Background(), readAuthorizedKey(t, pubPath)); err != nil {
		t.Fatalf("key not stored: %v", err)
	}

	// Unknown users and duplicate keys are errors.
	if err := run([]string{"key", "add", "-data-dir", dataDir, "-username", "nobody", "-key", pubPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("key add for unknown user succeeded")
	}
	if err := run([]string{"key", "add", "-data-dir", dataDir, "-username", "alice", "-key", pubPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("duplicate key add succeeded")
	}
	_ = user
}

func TestRepoListAndUnknownCommand(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	database, err := db.Open(context.Background(), filepath.Join(dataDir, "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	user, err := database.CreateUser(context.Background(), "alice", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateRepo(context.Background(), user.ID, "demo", "main"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	stdout := &bytes.Buffer{}
	if err := run([]string{"repo", "list", "-data-dir", dataDir}, stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("repo list: %v", err)
	}
	if !strings.Contains(stdout.String(), "alice/demo") {
		t.Fatalf("repo list = %q", stdout.String())
	}

	if err := run([]string{"nonsense"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("unknown command succeeded")
	}
}

func writeTestKey(t *testing.T, privatePath, publicPath string) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privatePath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	if err := os.WriteFile(publicPath, []byte(authorized+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readAuthorizedKey(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed)))
}

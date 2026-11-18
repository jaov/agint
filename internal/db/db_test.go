package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestOpenMigratesAndPersists(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "nested", "forge.db")

	first, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	user, err := first.CreateUser(ctx, "alice", "hash-a")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := first.CreateRepo(ctx, user.ID, "demo", "main"); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	got, err := second.UserByUsername(ctx, "alice")
	if err != nil {
		t.Fatalf("lookup user: %v", err)
	}
	if got.ID != user.ID {
		t.Fatalf("user id = %d, want %d", got.ID, user.ID)
	}
	if _, err := second.RepoByOwnerName(ctx, "alice", "demo"); err != nil {
		t.Fatalf("lookup repo after reopen: %v", err)
	}
}

func TestOwnerNamespaceAndQueries(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	alice, err := d.CreateUser(ctx, "alice", "hash-alice")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := d.CreateUser(ctx, "bob", "hash-bob")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	// The same repo name is legal under different owners.
	if _, err := d.CreateRepo(ctx, alice.ID, "demo", "main"); err != nil {
		t.Fatalf("alice repo: %v", err)
	}
	if _, err := d.CreateRepo(ctx, bob.ID, "demo", "main"); err != nil {
		t.Fatalf("bob repo: %v", err)
	}
	repo, err := d.RepoByOwnerName(ctx, "bob", "demo")
	if err != nil {
		t.Fatalf("lookup bob repo: %v", err)
	}
	if repo.Owner != "bob" || repo.OwnerID != bob.ID {
		t.Fatalf("repo = %+v", repo)
	}

	// The same name under the same owner is a conflict.
	_, err = d.CreateRepo(ctx, alice.ID, "demo", "main")
	if err == nil || !IsConflict(err) {
		t.Fatalf("duplicate repo error = %v, want conflict", err)
	}

	if _, err := d.UserByTokenHash(ctx, "hash-bob"); err != nil {
		t.Fatalf("lookup by token hash: %v", err)
	}
	if _, err := d.UserByTokenHash(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing token error = %v, want ErrNotFound", err)
	}
	if _, err := d.RepoByOwnerName(ctx, "alice", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing repo error = %v, want ErrNotFound", err)
	}

	repos, err := d.Repos(ctx, "")
	if err != nil {
		t.Fatalf("list repos: %v", err)
	}
	if len(repos) != 2 {
		t.Fatalf("listed %d repos, want 2", len(repos))
	}
	repos, err = d.Repos(ctx, "alice")
	if err != nil {
		t.Fatalf("list alice repos: %v", err)
	}
	if len(repos) != 1 || repos[0].Owner != "alice" {
		t.Fatalf("alice repos = %+v", repos)
	}
}

func TestSSHKeysAndWebhooks(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	user, err := d.CreateUser(ctx, "alice", "hash")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	key, err := d.AddSSHKey(ctx, user.ID, "ssh-ed25519 AAAA test", "SHA256:abc")
	if err != nil {
		t.Fatalf("add key: %v", err)
	}
	owner, err := d.UserByPublicKey(ctx, key.PublicKey)
	if err != nil {
		t.Fatalf("lookup key owner: %v", err)
	}
	if owner.Username != "alice" {
		t.Fatalf("owner = %q", owner.Username)
	}
	if _, err := d.AddSSHKey(ctx, user.ID, key.PublicKey, "SHA256:def"); !IsConflict(err) {
		t.Fatalf("duplicate key error = %v, want conflict", err)
	}

	repo, err := d.CreateRepo(ctx, user.ID, "demo", "main")
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	hook, err := d.CreateWebhook(ctx, repo.ID, "https://example.test/hook", "secret")
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	hooks, err := d.WebhooksByRepo(ctx, repo.ID)
	if err != nil {
		t.Fatalf("list webhooks: %v", err)
	}
	if len(hooks) != 1 || hooks[0].ID != hook.ID || hooks[0].Secret != "secret" {
		t.Fatalf("hooks = %+v", hooks)
	}
}

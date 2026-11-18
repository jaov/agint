package git

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffStatsBranchesAndRefs(t *testing.T) {
	store := newTestStore(t)
	bare, work, base, head := seedBare(t, store, "alice", "demo")
	ctx := context.Background()

	stats, err := store.DiffStats(ctx, bare, base, head)
	if err != nil {
		t.Fatalf("diff stats: %v", err)
	}
	if stats.Additions != 1 || stats.Deletions != 0 || stats.Files != 1 {
		t.Fatalf("stats = %+v", stats)
	}

	mainSHA, err := store.BranchCommit(ctx, bare, "main")
	if err != nil {
		t.Fatalf("branch commit: %v", err)
	}
	if mainSHA != head {
		t.Fatalf("main = %s, want %s", mainSHA, head)
	}
	if _, err := store.BranchCommit(ctx, bare, "missing"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("missing branch error = %v", err)
	}

	ancestor, err := store.IsAncestor(ctx, bare, base, head)
	if err != nil || !ancestor {
		t.Fatalf("IsAncestor(base, head) = %v, %v", ancestor, err)
	}
	ancestor, err = store.IsAncestor(ctx, bare, head, base)
	if err != nil || ancestor {
		t.Fatalf("IsAncestor(head, base) = %v, %v", ancestor, err)
	}

	exists, err := store.CommitExists(ctx, bare, head)
	if err != nil || !exists {
		t.Fatalf("CommitExists(head) = %v, %v", exists, err)
	}
	exists, err = store.CommitExists(ctx, bare, strings.Repeat("1", 40))
	if err != nil || exists {
		t.Fatalf("CommitExists(missing) = %v, %v", exists, err)
	}

	if err := store.WriteRef(ctx, bare, "refs/pulls/1/head", head); err != nil {
		t.Fatalf("write pull ref: %v", err)
	}
	if got := strings.TrimSpace(string(runRaw(t, bare, "rev-parse", "refs/pulls/1/head"))); got != head {
		t.Fatalf("pull ref = %s, want %s", got, head)
	}
	if err := store.WriteRef(ctx, bare, "refs/heads/other", head); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("write heads ref error = %v", err)
	}

	patch, err := store.FormatPatch(ctx, bare, base, head)
	if err != nil {
		t.Fatalf("format patch: %v", err)
	}
	if !bytes.Contains(patch, []byte("Subject: [PATCH] second")) || !bytes.HasPrefix(patch, []byte("From ")) {
		t.Fatalf("unexpected patch:\n%s", patch)
	}

	// Advance a side branch and fast-forward with the expected old tip.
	writeFileForGit(t, filepath.Join(work, "file.txt"), "one\ntwo\nthree\nfour\n")
	runIn(t, work, "commit", "-qam", "third")
	newHead := runIn(t, work, "rev-parse", "HEAD")
	runIn(t, work, "push", "-q", bare, "main")
	runIn(t, bare, "branch", "feature", head)
	if err := store.FastForward(ctx, bare, "feature", newHead, head); err != nil {
		t.Fatalf("fast-forward: %v", err)
	}
	if got := strings.TrimSpace(string(runRaw(t, bare, "rev-parse", "refs/heads/feature"))); got != newHead {
		t.Fatalf("feature = %s, want %s", got, newHead)
	}
	if err := store.FastForward(ctx, bare, "feature", head, base); !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("stale fast-forward error = %v", err)
	}
}

func TestDiffStatsCountsBinaryAsFile(t *testing.T) {
	store := newTestStore(t)
	bare, work, _, head := seedBare(t, store, "alice", "demo")
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(work, "blob.bin"), []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, work, "add", "blob.bin")
	runIn(t, work, "commit", "-qm", "binary")
	binaryHead := runIn(t, work, "rev-parse", "HEAD")
	runIn(t, work, "push", "-q", bare, "main")

	stats, err := store.DiffStats(ctx, bare, head, binaryHead)
	if err != nil {
		t.Fatalf("diff stats: %v", err)
	}
	if stats.Additions != 0 || stats.Deletions != 0 || stats.Files != 1 {
		t.Fatalf("binary stats = %+v", stats)
	}
}

func writeFileForGit(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

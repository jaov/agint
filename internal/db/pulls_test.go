package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestPullNumberingRevisionsAndMerge(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "agint.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	alice, err := d.CreateUser(ctx, "alice", "hash-alice")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := d.CreateRepo(ctx, alice.ID, "demo", "main")
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.CreateRepo(ctx, alice.ID, "other", "main")
	if err != nil {
		t.Fatal(err)
	}

	first, err := d.CreatePull(ctx, repo.ID, alice.ID, "first", "body", "main", "a", "agent/one", "b", 10, 2, 2)
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	if first.Number != 1 || first.State != PullOpen || first.CreatedAt == "" {
		t.Fatalf("first = %+v", first)
	}
	second, err := d.CreatePull(ctx, repo.ID, alice.ID, "second", "", "main", "a", "agent/two", "c", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if second.Number != 2 {
		t.Fatalf("second number = %d", second.Number)
	}
	third, err := d.CreatePull(ctx, other.ID, alice.ID, "other", "", "main", "a", "agent/one", "b", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if third.Number != 1 {
		t.Fatalf("other repo number = %d", third.Number)
	}

	got, err := d.PullByNumber(ctx, repo.ID, 1)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got.Author != "alice" || got.HeadBranch != "agent/one" || got.Additions != 10 {
		t.Fatalf("pull = %+v", got)
	}

	open, err := d.PullsByRepo(ctx, repo.ID, PullOpen)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 2 || open[0].Number != 2 {
		t.Fatalf("open pulls = %+v", open)
	}

	revisions, err := d.PullRevisions(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 1 || revisions[0].HeadSHA != "b" {
		t.Fatalf("revisions = %+v", revisions)
	}
	refreshed, err := d.RefreshPull(ctx, repo.ID, 1, "d", "e", 5, 1, 1)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if refreshed.BaseSHA != "d" || refreshed.HeadSHA != "e" || refreshed.Additions != 5 {
		t.Fatalf("refreshed = %+v", refreshed)
	}
	// Refreshing to the same head does not duplicate the revision.
	if _, err := d.RefreshPull(ctx, repo.ID, 1, "d", "e", 5, 1, 1); err != nil {
		t.Fatal(err)
	}
	revisions, err = d.PullRevisions(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 || revisions[1].HeadSHA != "e" {
		t.Fatalf("revisions after refresh = %+v", revisions)
	}

	merged, err := d.MergePull(ctx, repo.ID, 1, "d", "e", 5, 1, 1)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if merged.State != PullMerged || merged.MergedSHA != "e" || merged.MergedAt == "" {
		t.Fatalf("merged = %+v", merged)
	}
	if _, err := d.MergePull(ctx, repo.ID, 1, "d", "e", 5, 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second merge error = %v", err)
	}
	if _, err := d.SetPullState(ctx, repo.ID, 1, PullClosed); !errors.Is(err, ErrNotFound) {
		t.Fatalf("merged state change error = %v", err)
	}

	closed, err := d.SetPullState(ctx, repo.ID, 2, PullClosed)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if closed.State != PullClosed {
		t.Fatalf("closed = %+v", closed)
	}
	reopened, err := d.SetPullState(ctx, repo.ID, 2, PullOpen)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.State != PullOpen {
		t.Fatalf("reopened = %+v", reopened)
	}
}

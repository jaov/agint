package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestIssuesNumberingStatesAndLookup(t *testing.T) {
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
	bob, err := d.CreateUser(ctx, "bob", "hash-bob")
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

	first, err := d.CreateIssue(ctx, repo.ID, bob.ID, "first", "first body")
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	if first.Number != 1 || first.State != IssueOpen || first.CreatedAt == "" {
		t.Fatalf("first = %+v", first)
	}

	second, err := d.CreateIssue(ctx, repo.ID, alice.ID, "second", "second body")
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if second.Number != 2 {
		t.Fatalf("second number = %d, want 2", second.Number)
	}

	// Numbering is per repository.
	third, err := d.CreateIssue(ctx, other.ID, alice.ID, "other", "")
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	if third.Number != 1 {
		t.Fatalf("other repo number = %d, want 1", third.Number)
	}

	got, err := d.IssueByNumber(ctx, repo.ID, 1)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got.Author != "bob" || got.Body != "first body" || got.Title != "first" {
		t.Fatalf("issue = %+v", got)
	}

	open, err := d.IssuesByRepo(ctx, repo.ID, IssueOpen)
	if err != nil {
		t.Fatalf("list open: %v", err)
	}
	if len(open) != 2 || open[0].Number != 2 || open[1].Number != 1 {
		t.Fatalf("open issues = %+v", open)
	}

	closed, err := d.SetIssueState(ctx, repo.ID, 1, IssueClosed)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if closed.State != IssueClosed || closed.ClosedAt == "" {
		t.Fatalf("closed issue = %+v", closed)
	}
	open, err = d.IssuesByRepo(ctx, repo.ID, IssueOpen)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Number != 2 {
		t.Fatalf("open after close = %+v", open)
	}
	closedList, err := d.IssuesByRepo(ctx, repo.ID, IssueClosed)
	if err != nil {
		t.Fatal(err)
	}
	if len(closedList) != 1 || closedList[0].Number != 1 {
		t.Fatalf("closed list = %+v", closedList)
	}
	all, err := d.IssuesByRepo(ctx, repo.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("all = %+v", all)
	}

	reopened, err := d.SetIssueState(ctx, repo.ID, 1, IssueOpen)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.State != IssueOpen || reopened.ClosedAt != "" {
		t.Fatalf("reopened = %+v", reopened)
	}

	if _, err := d.IssueByNumber(ctx, repo.ID, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing issue error = %v", err)
	}
	if _, err := d.SetIssueState(ctx, repo.ID, 99, IssueClosed); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing update error = %v", err)
	}
}

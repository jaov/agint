package git

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return store
}

func runRaw(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
	)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr = string(exitErr.Stderr)
		}
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, stderr)
	}
	return out
}

func runIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(string(runRaw(t, dir, args...)))
}

// seedBare creates a bare repo with two commits on main and returns the bare
// path, the working clone path, and the two commit ids.
func seedBare(t *testing.T, store *Store, owner, name string) (bare, work, base, head string) {
	t.Helper()
	var err error
	bare, err = store.InitBare(context.Background(), owner, name, "main")
	if err != nil {
		t.Fatalf("init bare: %v", err)
	}
	work = t.TempDir()
	runIn(t, work, "init", "-q", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(work, "file.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, work, "add", "file.txt")
	runIn(t, work, "commit", "-qm", "base")
	base = runIn(t, work, "rev-parse", "HEAD")
	runIn(t, work, "push", "-q", bare, "main")

	if err := os.WriteFile(filepath.Join(work, "file.txt"), []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, work, "commit", "-qam", "second")
	head = runIn(t, work, "rev-parse", "HEAD")
	runIn(t, work, "push", "-q", bare, "main")
	return bare, work, base, head
}

func makePatch(t *testing.T, work, content string) []byte {
	t.Helper()
	path := filepath.Join(work, "file.txt")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := runRaw(t, work, "diff")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if len(patch) == 0 {
		t.Fatalf("empty patch generated")
	}
	return patch
}

func TestValidation(t *testing.T) {
	for _, name := range []string{"alice", "a", "agent-1", "x_y", "R2D2"} {
		if !ValidName(name) {
			t.Errorf("ValidName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "../x", "a/b", "-bad", "bad space", "x.lock", strings.Repeat("a", 101)} {
		if ValidName(name) {
			t.Errorf("ValidName(%q) = true", name)
		}
	}
	for _, ref := range []string{"main", "feature/x", "HEAD~1", "v1.0.0", "refs/heads/main"} {
		if !ValidRef(ref) {
			t.Errorf("ValidRef(%q) = false", ref)
		}
	}
	for _, ref := range []string{"", "-main", "a..b", "foo@{1}", "x/", "a b", "x.lock"} {
		if ValidRef(ref) {
			t.Errorf("ValidRef(%q) = true", ref)
		}
	}
}

func TestInitBareInstallHook(t *testing.T) {
	store := newTestStore(t)
	if err := store.WriteInternalURL("http://127.0.0.1:9999/"); err != nil {
		t.Fatalf("write internal url: %v", err)
	}
	bare, err := store.InitBare(context.Background(), "alice", "demo", "main")
	if err != nil {
		t.Fatalf("init bare: %v", err)
	}
	if got, want := bare, store.RepoDir("alice", "demo"); got != want {
		t.Fatalf("bare path = %q, want %q", got, want)
	}
	hookPath := filepath.Join(bare, "hooks", "post-receive")
	info, err := os.Stat(hookPath)
	if err != nil {
		t.Fatalf("stat hook: %v", err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("hook mode = %v, want executable", info.Mode())
	}
	hook, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(hook, []byte("'alice/demo'")) {
		t.Fatalf("hook does not name the repo:\n%s", hook)
	}
	if !bytes.Contains(hook, []byte("internal/hooks/post-receive")) {
		t.Fatalf("hook does not post to the internal endpoint:\n%s", hook)
	}

	// A second init at the same path is rejected.
	if _, err := store.InitBare(context.Background(), "alice", "demo", "main"); !errors.Is(err, ErrExists) {
		t.Fatalf("second init error = %v, want ErrExists", err)
	}
	for _, bad := range [][2]string{{"../evil", "demo"}, {"alice", "demo.git/x"}} {
		if _, err := store.InitBare(context.Background(), bad[0], bad[1], "main"); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("InitBare(%q,%q) error = %v, want ErrInvalidName", bad[0], bad[1], err)
		}
	}
}

func TestPostReceiveHookRelaysPush(t *testing.T) {
	store := newTestStore(t)
	got := make(chan map[string]string, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode hook payload: %v", err)
		}
		got <- payload
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()

	if err := store.WriteInternalURL(receiver.URL); err != nil {
		t.Fatalf("write internal url: %v", err)
	}
	bare, err := store.InitBare(context.Background(), "alice", "demo", "main")
	if err != nil {
		t.Fatalf("init bare: %v", err)
	}

	hook := exec.Command("sh", filepath.Join(bare, "hooks", "post-receive"))
	hook.Stdin = strings.NewReader(
		"0000000000000000000000000000000000000000 1111111111111111111111111111111111111111 refs/heads/main\n")
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("run hook: %v\n%s", err, out)
	}

	select {
	case payload := <-got:
		want := map[string]string{
			"repo":    "alice/demo",
			"oldrev":  "0000000000000000000000000000000000000000",
			"newrev":  "1111111111111111111111111111111111111111",
			"refname": "refs/heads/main",
		}
		for key, value := range want {
			if payload[key] != value {
				t.Fatalf("hook payload[%q] = %q, want %q (%v)", key, payload[key], value, payload)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hook did not deliver the event")
	}
}

func TestStatAndDiffMatchGit(t *testing.T) {
	store := newTestStore(t)
	bare, work, base, head := seedBare(t, store, "alice", "demo")
	ctx := context.Background()

	stat, err := store.Stat(ctx, bare, base, head)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !strings.Contains(string(stat), "file.txt") {
		t.Fatalf("stat = %q", stat)
	}

	diff, err := store.UnifiedDiff(ctx, bare, base, head, 3)
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	local := runRaw(t, work, "diff", "-U3", head+"~1.."+head)
	if !bytes.Equal(diff, local) {
		t.Fatalf("diff mismatch:\nserver:\n%s\nlocal:\n%s", diff, local)
	}

	if _, err := store.Stat(ctx, bare, "missing", head); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("stat missing error = %v, want ErrInvalidRef", err)
	}
	if _, err := store.UnifiedDiff(ctx, bare, "-bad", head, 3); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("bad ref error = %v, want ErrInvalidRef", err)
	}
}

func TestApplyPatchCreatesAndAdvancesBranches(t *testing.T) {
	store := newTestStore(t)
	bare, work, _, head := seedBare(t, store, "alice", "demo")
	ctx := context.Background()

	first := makePatch(t, work, "one\ntwo\nthree\nfour\n")
	result, err := store.ApplyPatch(ctx, bare, "main", "feature", "add four", "alice", "alice@forge", first)
	if err != nil {
		t.Fatalf("apply first patch: %v", err)
	}
	if result.OldRev != zeroOID {
		t.Fatalf("old rev = %s, want zero", result.OldRev)
	}
	if got := strings.TrimSpace(string(runRaw(t, bare, "rev-parse", "refs/heads/feature"))); got != result.NewRev {
		t.Fatalf("feature = %s, want %s", got, result.NewRev)
	}
	if got := string(runRaw(t, bare, "show", "feature:file.txt")); got != "one\ntwo\nthree\nfour\n" {
		t.Fatalf("feature content = %q", got)
	}
	if len(result.Files) != 1 || result.Files[0] != "file.txt" {
		t.Fatalf("files = %v", result.Files)
	}

	// Advance the existing branch from its own tip.
	runIn(t, work, "fetch", "-q", bare, "feature")
	runIn(t, work, "reset", "-q", "--hard", "FETCH_HEAD")
	second := makePatch(t, work, "one\ntwo\nthree\nfour\nfive\n")
	result2, err := store.ApplyPatch(ctx, bare, "feature", "feature", "add five", "alice", "alice@forge", second)
	if err != nil {
		t.Fatalf("apply second patch: %v", err)
	}
	if result2.OldRev != result.NewRev {
		t.Fatalf("old rev = %s, want %s", result2.OldRev, result.NewRev)
	}
	if got := string(runRaw(t, bare, "show", "feature:file.txt")); got != "one\ntwo\nthree\nfour\nfive\n" {
		t.Fatalf("feature content = %q", got)
	}

	// Applying to the checked-out base ref works too.
	runIn(t, work, "fetch", "-q", bare, "main")
	runIn(t, work, "reset", "-q", "--hard", "FETCH_HEAD")
	third := makePatch(t, work, "zero\none\ntwo\nthree\n")
	if _, err := store.ApplyPatch(ctx, bare, "main", "main", "prepend", "alice", "alice@forge", third); err != nil {
		t.Fatalf("apply to main: %v", err)
	}
	if got := string(runRaw(t, bare, "show", "main:file.txt")); got != "zero\none\ntwo\nthree\n" {
		t.Fatalf("main content = %q", got)
	}
	_ = head

	assertTmpClean(t, store)
}

func TestApplyPatchConflicts(t *testing.T) {
	store := newTestStore(t)
	bare, work, _, head := seedBare(t, store, "alice", "demo")
	ctx := context.Background()

	patchA := makePatch(t, work, "ONE\ntwo\nthree\n")
	patchB := makePatch(t, work, "UNO\ntwo\nthree\n")

	applied, err := store.ApplyPatch(ctx, bare, "main", "feature", "a", "alice", "alice@forge", patchA)
	if err != nil {
		t.Fatalf("apply patch A: %v", err)
	}
	_, err = store.ApplyPatch(ctx, bare, "main", "feature", "b", "alice", "alice@forge", patchB)
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("conflict error = %v, want *ConflictError", err)
	}
	if len(conflict.Files) != 1 || conflict.Files[0] != "file.txt" {
		t.Fatalf("conflict files = %v", conflict.Files)
	}
	if conflict.Detail == "" {
		t.Fatalf("conflict detail is empty")
	}

	// The failed patch must not move the branch.
	if got := strings.TrimSpace(string(runRaw(t, bare, "rev-parse", "refs/heads/feature"))); got != applied.NewRev {
		t.Fatalf("feature moved to %s after conflict, want %s", got, applied.NewRev)
	}
	conflict = nil
	if err := store.ApplyPatchDryRun(ctx, bare, "feature", patchB); err == nil {
		t.Fatalf("dry run against feature unexpectedly succeeded")
	} else if !errors.As(err, &conflict) {
		t.Fatalf("dry run error = %v, want *ConflictError", err)
	}
	_ = head

	assertTmpClean(t, store)
}

func TestApplyPatchValidation(t *testing.T) {
	store := newTestStore(t)
	bare, _, _, head := seedBare(t, store, "alice", "demo")
	ctx := context.Background()
	patch := []byte("diff --git a/file.txt b/file.txt\n")

	if _, err := store.ApplyPatch(ctx, bare, "missing", "feature", "m", "alice", "alice@forge", patch); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("missing base error = %v", err)
	}
	if _, err := store.ApplyPatch(ctx, bare, "main", "-bad", "m", "alice", "alice@forge", patch); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("bad branch error = %v", err)
	}
	if _, err := store.ApplyPatch(ctx, bare, "main", "feature", "m", "alice", "alice@forge", []byte(" \n")); !errors.Is(err, ErrNoChanges) {
		t.Fatalf("empty patch error = %v", err)
	}
	if err := store.ApplyPatchDryRun(ctx, bare, head, []byte("")); !errors.Is(err, ErrNoChanges) {
		t.Fatalf("empty dry run error = %v", err)
	}
	if _, err := store.ApplyPatch(ctx, bare, "main", "main", "m", "alice", "alice@forge", []byte("not a patch\n")); err == nil {
		t.Fatalf("garbage patch unexpectedly applied")
	}

	assertTmpClean(t, store)
}

func assertTmpClean(t *testing.T, store *Store) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(store.Root(), "tmp"))
	if err != nil {
		t.Fatalf("read tmp dir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("tmp dir not clean: %v", names)
	}
}

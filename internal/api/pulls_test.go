package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agint/internal/db"
)

type pullBody struct {
	Repo      string `json:"repo"`
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Author    string `json:"author"`
	Base      string `json:"base"`
	Head      string `json:"head"`
	BaseSHA   string `json:"base_sha"`
	HeadSHA   string `json:"head_sha"`
	HeadRef   string `json:"head_ref"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Files     int    `json:"files"`
	CreatedAt string `json:"created_at"`
	MergedAt  string `json:"merged_at"`
	MergedSHA string `json:"merged_sha"`
}

func (e *env) gitBranch(work, base, branch string) {
	e.t.Helper()
	gitRun(e.t, work, "switch", base)
	gitRun(e.t, work, "switch", "-c", branch)
}

func (e *env) gitCommit(work, branch string, files map[string]string, message string) string {
	e.t.Helper()
	gitRun(e.t, work, "switch", branch)
	for path, content := range files {
		full := filepath.Join(work, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			e.t.Fatal(err)
		}
		writeFile(e.t, full, content)
	}
	gitRun(e.t, work, "add", "-A")
	gitRun(e.t, work, "commit", "-qm", message)
	sha := strings.TrimSpace(string(gitRun(e.t, work, "rev-parse", "HEAD")))
	gitRun(e.t, work, "push", "-q", e.store.RepoDir("alice", "demo"), branch)
	return sha
}

func (e *env) createPull(token, base, head, title string) *http.Response {
	e.t.Helper()
	return e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls", token, map[string]string{
		"title": title,
		"body":  "review context",
		"base":  base,
		"head":  head,
	})
}

func TestPullLifecycleAndInterop(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")
	work, baseSHA, mainSHA := e.seedRepo("alice", "demo")
	bare := e.store.RepoDir("alice", "demo")
	_ = baseSHA

	e.gitBranch(work, "main", "agent/one")
	writeFile(t, filepath.Join(work, "feature.txt"), "one\ntwo\n")
	gitRun(t, work, "add", "feature.txt")
	gitRun(t, work, "commit", "-qm", "add feature")
	featureSHA := strings.TrimSpace(string(gitRun(t, work, "rev-parse", "HEAD")))
	gitRun(t, work, "push", "-q", bare, "agent/one")

	_, bobToken := e.addUser("bob")
	resp := e.createPull(bobToken, "main", "agent/one", "Add feature")
	pull := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d (%+v)", resp.StatusCode, pull)
	}
	if pull.Number != 1 || pull.Author != "bob" || pull.State != db.PullOpen {
		t.Fatalf("pull = %+v", pull)
	}
	if pull.BaseSHA != mainSHA || pull.HeadSHA != featureSHA || pull.HeadRef != "refs/pulls/1/head" {
		t.Fatalf("pull shas = %+v", pull)
	}
	if pull.Additions != 2 || pull.Deletions != 0 || pull.Files != 1 {
		t.Fatalf("pull stats = %+v", pull)
	}
	if got := strings.TrimSpace(string(gitRun(t, bare, "rev-parse", "refs/pulls/1/head"))); got != featureSHA {
		t.Fatalf("pull ref = %s, want %s", got, featureSHA)
	}

	// The head is frozen: a later push does not change the PR.
	secondSHA := e.gitCommit(work, "agent/one", map[string]string{"feature.txt": "one\ntwo\nthree\n"}, "more feature")
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/pulls/1", e.token, nil)
	frozen := decode[pullBody](t, resp)
	if frozen.HeadSHA != featureSHA {
		t.Fatalf("head changed to %s, want %s", frozen.HeadSHA, featureSHA)
	}

	// Raw diff matches git for the frozen SHAs.
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/pulls/1/diff?u=3", e.token, nil)
	diff := readAll(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diff status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/x-diff") {
		t.Fatalf("diff content type = %q", got)
	}
	localDiff := string(gitRun(t, work, "diff", "-U3", mainSHA+".."+featureSHA))
	if diff != localDiff {
		t.Fatalf("diff mismatch:\nserver:\n%s\nlocal:\n%s", diff, localDiff)
	}

	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/pulls/1/patch", e.token, nil)
	patch := readAll(t, resp.Body)
	resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/mbox") {
		t.Fatalf("patch content type = %q", got)
	}
	if !strings.HasPrefix(patch, "From ") || !strings.Contains(patch, "Subject: [PATCH] add feature") {
		t.Fatalf("unexpected patch:\n%s", patch)
	}

	// Refresh re-pins the head and records a revision.
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/refresh", bobToken, nil)
	refreshed := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK || refreshed.HeadSHA != secondSHA || refreshed.Additions != 3 {
		t.Fatalf("refresh = %+v (status %d)", refreshed, resp.StatusCode)
	}
	if got := strings.TrimSpace(string(gitRun(t, bare, "rev-parse", "refs/pulls/1/head"))); got != secondSHA {
		t.Fatalf("pull ref after refresh = %s, want %s", got, secondSHA)
	}
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/pulls/1/revisions", e.token, nil)
	revisions := decode[[]struct {
		HeadSHA string `json:"head_sha"`
		Ref     string `json:"ref"`
	}](t, resp)
	if len(revisions) != 2 || revisions[0].HeadSHA != featureSHA || revisions[1].HeadSHA != secondSHA {
		t.Fatalf("revisions = %+v", revisions)
	}
	if revisions[0].Ref != "refs/pulls/1/revisions/"+featureSHA || revisions[1].Ref != "refs/pulls/1/revisions/"+secondSHA {
		t.Fatalf("revision refs = %+v", revisions)
	}
	if got := strings.TrimSpace(string(gitRun(t, bare, "rev-parse", revisions[1].Ref))); got != secondSHA {
		t.Fatalf("revision ref = %s, want %s", got, secondSHA)
	}

	// Author cannot merge; owner can.
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/merge", bobToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("author merge status = %d, want 403", resp.StatusCode)
	}
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/merge", e.token, nil)
	merged := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK || merged.State != db.PullMerged || merged.MergedSHA != secondSHA {
		t.Fatalf("merge = %+v (status %d)", merged, resp.StatusCode)
	}
	if got := strings.TrimSpace(string(gitRun(t, bare, "rev-parse", "refs/heads/main"))); got != secondSHA {
		t.Fatalf("main = %s, want %s", got, secondSHA)
	}
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/merge", e.token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second merge status = %d, want 409", resp.StatusCode)
	}
}

func TestPullCapsEmptyAndBinary(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")
	work, _, _ := e.seedRepo("alice", "demo")
	bare := e.store.RepoDir("alice", "demo")

	e.gitBranch(work, "main", "too-big")
	writeFile(t, filepath.Join(work, "big.txt"), strings.Repeat("x\n", 201))
	gitRun(t, work, "add", "-A")
	gitRun(t, work, "commit", "-qm", "big")
	gitRun(t, work, "push", "-q", bare, "too-big")
	resp := e.createPull(e.token, "main", "too-big", "Too big")
	body := decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity || body["error"] != "pull_too_large" {
		t.Fatalf("over-line status = %d (%v)", resp.StatusCode, body)
	}
	if body["additions"] != float64(201) || body["max_lines"] != float64(200) {
		t.Fatalf("over-line body = %v", body)
	}

	e.gitBranch(work, "main", "too-many")
	files := map[string]string{}
	for i := 0; i < 11; i++ {
		files[filepath.Join("many", string(rune('a'+i))+".txt")] = "x\n"
	}
	e.gitCommit(work, "too-many", files, "many files")
	resp = e.createPull(e.token, "main", "too-many", "Too many files")
	body = decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity || body["files"] != float64(11) || body["max_files"] != float64(10) {
		t.Fatalf("over-file status = %d (%v)", resp.StatusCode, body)
	}

	e.gitBranch(work, "main", "at-limit")
	writeFile(t, filepath.Join(work, "limit.txt"), strings.Repeat("x\n", 200))
	gitRun(t, work, "add", "-A")
	gitRun(t, work, "commit", "-qm", "at limit")
	gitRun(t, work, "push", "-q", bare, "at-limit")
	resp = e.createPull(e.token, "main", "at-limit", "At the limit")
	atLimit := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusCreated || atLimit.Additions != 200 {
		t.Fatalf("at-limit = %+v (status %d)", atLimit, resp.StatusCode)
	}

	e.gitBranch(work, "main", "binary")
	if err := os.WriteFile(filepath.Join(work, "blob.bin"), []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, "add", "blob.bin")
	gitRun(t, work, "commit", "-qm", "binary")
	gitRun(t, work, "push", "-q", bare, "binary")
	resp = e.createPull(e.token, "main", "binary", "Binary")
	binaryPull := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusCreated || binaryPull.Additions != 0 || binaryPull.Files != 1 {
		t.Fatalf("binary pull = %+v (status %d)", binaryPull, resp.StatusCode)
	}

	e.gitBranch(work, "main", "empty")
	gitRun(t, work, "commit", "--allow-empty", "-qm", "empty")
	gitRun(t, work, "push", "-q", bare, "empty")
	resp = e.createPull(e.token, "main", "empty", "Empty")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("empty status = %d, want 422", resp.StatusCode)
	}
}

func TestPullPermissionsValidationAndRebase(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")
	work, _, _ := e.seedRepo("alice", "demo")
	bare := e.store.RepoDir("alice", "demo")

	e.gitBranch(work, "main", "feature")
	writeFile(t, filepath.Join(work, "feature.txt"), "one\n")
	gitRun(t, work, "add", "feature.txt")
	gitRun(t, work, "commit", "-qm", "feature")
	featureSHA := strings.TrimSpace(string(gitRun(t, work, "rev-parse", "HEAD")))
	gitRun(t, work, "push", "-q", bare, "feature")

	resp := e.createPull(e.token, "main", "feature", "Feature")
	pull := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}

	_, bobToken := e.addUser("bob")

	// Any authenticated user may open, but only author/owner may mutate.
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/pulls/1", bobToken, map[string]string{"state": db.PullClosed})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob close status = %d, want 403", resp.StatusCode)
	}
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/pulls/1", e.token, map[string]string{"state": db.PullClosed})
	closed := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK || closed.State != db.PullClosed {
		t.Fatalf("close = %+v (status %d)", closed, resp.StatusCode)
	}
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/pulls/1", e.token, map[string]string{"state": db.PullOpen})
	reopened := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK || reopened.State != db.PullOpen {
		t.Fatalf("reopen = %+v (status %d)", reopened, resp.StatusCode)
	}

	// Base moves; merge must require a rebase.
	e.gitCommit(work, "main", map[string]string{"main.txt": "main\n"}, "advance main")
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/merge", e.token, nil)
	body := decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body["error"].(string), "rebase_required") {
		t.Fatalf("stale merge = %d (%v)", resp.StatusCode, body)
	}

	// Refresh picks up the new base, then the agent merges main into the branch.
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/refresh", e.token, nil)
	refreshed := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh after base move status = %d", resp.StatusCode)
	}
	if refreshed.BaseSHA == pull.BaseSHA {
		t.Fatalf("base sha did not change")
	}
	gitRun(t, work, "switch", "feature")
	gitRun(t, work, "merge", "-q", "--no-edit", "main")
	gitRun(t, work, "push", "-q", bare, "feature")
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/refresh", e.token, nil)
	refreshed = decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK || refreshed.HeadSHA == featureSHA {
		t.Fatalf("post-merge refresh = %+v (status %d)", refreshed, resp.StatusCode)
	}

	// Validation and unknown resources.
	for _, test := range []struct {
		name   string
		method string
		path   string
		token  string
		body   any
		want   int
	}{
		{"no auth", http.MethodGet, "/api/v1/repos/alice/demo/pulls", "", nil, http.StatusUnauthorized},
		{"empty title", http.MethodPost, "/api/v1/repos/alice/demo/pulls", e.token, map[string]string{"title": " ", "head": "feature"}, http.StatusBadRequest},
		{"same ref", http.MethodPost, "/api/v1/repos/alice/demo/pulls", e.token, map[string]string{"title": "x", "base": "main", "head": "main"}, http.StatusBadRequest},
		{"missing head", http.MethodPost, "/api/v1/repos/alice/demo/pulls", e.token, map[string]string{"title": "x", "head": "nope"}, http.StatusBadRequest},
		{"missing base", http.MethodPost, "/api/v1/repos/alice/demo/pulls", e.token, map[string]string{"title": "x", "base": "nope", "head": "feature"}, http.StatusBadRequest},
		{"bad state", http.MethodPatch, "/api/v1/repos/alice/demo/pulls/1", e.token, map[string]string{"state": "merged"}, http.StatusBadRequest},
		{"bad number", http.MethodGet, "/api/v1/repos/alice/demo/pulls/nope", e.token, nil, http.StatusBadRequest},
		{"missing pull", http.MethodGet, "/api/v1/repos/alice/demo/pulls/99", e.token, nil, http.StatusNotFound},
		{"missing repo", http.MethodGet, "/api/v1/repos/alice/missing/pulls", e.token, nil, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			resp := e.do(test.method, test.path, test.token, test.body)
			resp.Body.Close()
			if resp.StatusCode != test.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, test.want)
			}
		})
	}

	// Merge succeeds once the branch contains the new base, then is immutable.
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/pulls/1/merge", e.token, nil)
	merged := decode[pullBody](t, resp)
	if resp.StatusCode != http.StatusOK || merged.State != db.PullMerged {
		t.Fatalf("merge = %+v (status %d)", merged, resp.StatusCode)
	}
	resp = e.do(http.MethodPatch, "/api/v1/repos/alice/demo/pulls/1", e.token, map[string]string{"state": db.PullClosed})
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("merged close status = %d, want 409", resp.StatusCode)
	}
}

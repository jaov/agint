package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"agint/internal/auth"
	"agint/internal/db"
	"agint/internal/git"
	"agint/internal/webhook"
)

type fakeHooks struct {
	mu     sync.Mutex
	events []webhook.Event
	accept bool
}

func (f *fakeHooks) Enqueue(ev webhook.Event) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	return f.accept
}

func (f *fakeHooks) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

func (f *fakeHooks) last() webhook.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) == 0 {
		return webhook.Event{}
	}
	return f.events[len(f.events)-1]
}

type env struct {
	t       *testing.T
	db      *db.DB
	store   *git.Store
	hooks   *fakeHooks
	handler http.Handler
	server  *httptest.Server
	token   string
	user    db.User
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "agint.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	store, err := git.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	hooks := &fakeHooks{accept: true}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := New(database, store, hooks, logger).Handler()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = database.Close() })

	token, hash, err := auth.NewToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	user, err := database.CreateUser(ctx, "alice", hash)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return &env{t: t, db: database, store: store, hooks: hooks, handler: handler, server: server, token: token, user: user}
}

func (e *env) do(method, path, token string, body any) *http.Response {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.server.URL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func (e *env) postPatch(path string, patch []byte, token string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.server.URL+path, bytes.NewReader(patch))
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func (e *env) createRepo(name string) {
	e.t.Helper()
	resp := e.do(http.MethodPost, "/api/v1/repos", e.token, map[string]string{"name": name})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("create repo status = %d: %s", resp.StatusCode, readAll(e.t, resp.Body))
	}
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var value T
	if err := json.NewDecoder(resp.Body).Decode(&value); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return value
}

func readAll(t *testing.T, body io.Reader) string {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(raw)
}

func gitRun(t *testing.T, dir string, args ...string) []byte {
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
		t.Fatalf("git %v: %v\n%s", args, err, stderr)
	}
	return out
}

// seedRepo pushes two commits to the bare repo and returns the worktree plus
// both commit ids.
func (e *env) seedRepo(owner, name string) (work, base, head string) {
	e.t.Helper()
	bare := e.store.RepoDir(owner, name)
	work = e.t.TempDir()
	gitRun(e.t, work, "init", "-q", "-b", "main", ".")
	writeFile(e.t, filepath.Join(work, "file.txt"), "one\ntwo\n")
	gitRun(e.t, work, "add", "file.txt")
	gitRun(e.t, work, "commit", "-qm", "base")
	base = strings.TrimSpace(string(gitRun(e.t, work, "rev-parse", "HEAD")))
	gitRun(e.t, work, "push", "-q", bare, "main")

	writeFile(e.t, filepath.Join(work, "file.txt"), "one\ntwo\nthree\n")
	gitRun(e.t, work, "commit", "-qam", "second")
	head = strings.TrimSpace(string(gitRun(e.t, work, "rev-parse", "HEAD")))
	gitRun(e.t, work, "push", "-q", bare, "main")
	return work, base, head
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestAuthRequired(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")

	for _, path := range []string{
		"/api/v1/repos/alice/demo/diff/main/main",
		"/api/v1/repos/alice/demo/stat/main/main",
	} {
		resp := e.do(http.MethodGet, path, "", nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want 401", path, resp.StatusCode)
		}
	}
	resp := e.do(http.MethodPost, "/api/v1/repos", "bogus", map[string]string{"name": "x"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bogus token status = %d, want 401", resp.StatusCode)
	}
}

func TestRepoAndKeyEndpoints(t *testing.T) {
	e := newEnv(t)

	resp := e.do(http.MethodPost, "/api/v1/repos", e.token, map[string]string{"name": "demo", "default_branch": "trunk"})
	created := decode[map[string]string](t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d (%v)", resp.StatusCode, created)
	}
	if created["owner"] != "alice" || created["default_branch"] != "trunk" {
		t.Fatalf("create response = %v", created)
	}
	if info, err := os.Stat(e.store.RepoDir("alice", "demo")); err != nil || !info.IsDir() {
		t.Fatalf("bare repo missing: %v", err)
	}

	resp = e.do(http.MethodPost, "/api/v1/repos", e.token, map[string]string{"name": "demo"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409", resp.StatusCode)
	}
	resp = e.do(http.MethodPost, "/api/v1/repos", e.token, map[string]string{"name": "../evil"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad name status = %d, want 400", resp.StatusCode)
	}

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	wantFingerprint := ssh.FingerprintSHA256(signer.PublicKey())

	resp = e.do(http.MethodPost, "/api/v1/keys", e.token, map[string]string{"public_key": authorized + " agent@test"})
	key := decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add key status = %d (%v)", resp.StatusCode, key)
	}
	if key["fingerprint"] != wantFingerprint {
		t.Fatalf("fingerprint = %v, want %s", key["fingerprint"], wantFingerprint)
	}
	resp = e.do(http.MethodPost, "/api/v1/keys", e.token, map[string]string{"public_key": authorized})
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate key status = %d, want 409", resp.StatusCode)
	}
	resp = e.do(http.MethodPost, "/api/v1/keys", e.token, map[string]string{"public_key": "not a key"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid key status = %d, want 400", resp.StatusCode)
	}
}

func TestStatAndDiffEndpoints(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")
	work, base, head := e.seedRepo("alice", "demo")

	resp := e.do(http.MethodGet, "/api/v1/repos/alice/demo/stat/"+base+"/"+head, e.token, nil)
	stat := readAll(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stat status = %d (%s)", resp.StatusCode, stat)
	}
	if !strings.Contains(stat, "file.txt") {
		t.Fatalf("stat = %q", stat)
	}

	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/diff/"+base+"/"+head+"?u=1", e.token, nil)
	diff := readAll(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diff status = %d (%s)", resp.StatusCode, diff)
	}
	want := string(gitRun(t, work, "diff", "-U1", base+".."+head))
	if diff != want {
		t.Fatalf("diff mismatch:\nserver:\n%s\nlocal:\n%s", diff, want)
	}

	// Slash-containing refs can be supplied as query parameters.
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/diff/x/y?u=1&base="+base+"&head="+head, e.token, nil)
	diff = readAll(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("query diff status = %d (%s)", resp.StatusCode, diff)
	}
	if diff != want {
		t.Fatalf("query diff mismatch:\nserver:\n%s\nlocal:\n%s", diff, want)
	}

	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/diff/nope/"+head, e.token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad ref status = %d, want 400", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/missing/diff/main/main", e.token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing repo status = %d, want 404", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/diff/"+base+"/"+head+"?u=99", e.token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad u status = %d, want 400", resp.StatusCode)
	}
}

func TestPatchEndpoint(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")
	work, _, head := e.seedRepo("alice", "demo")

	original, err := os.ReadFile(filepath.Join(work, "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(work, "file.txt"), "one\ntwo\nthree\nfour\n")
	patch := gitRun(t, work, "diff")
	writeFile(t, filepath.Join(work, "file.txt"), string(original))

	path := "/api/v1/repos/alice/demo/patch?base=" + head + "&branch=feature&message=add+four"
	resp := e.postPatch(path, patch, e.token)
	result := decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status = %d (%v)", resp.StatusCode, result)
	}
	commit, _ := result["commit"].(string)
	if commit == "" || result["branch"] != "feature" {
		t.Fatalf("patch result = %v", result)
	}
	if got := strings.TrimSpace(string(gitRun(t, e.store.RepoDir("alice", "demo"), "rev-parse", "refs/heads/feature"))); got != commit {
		t.Fatalf("feature = %s, want %s", got, commit)
	}
	if e.hooks.count() != 1 {
		t.Fatalf("hook events = %d, want 1", e.hooks.count())
	}
	event := e.hooks.last()
	if event.Repo != "alice/demo" || event.RefName != "refs/heads/feature" || event.NewRev != commit {
		t.Fatalf("hook event = %+v", event)
	}
	if event.OldRev != strings.Repeat("0", 40) {
		t.Fatalf("old rev = %s, want zero", event.OldRev)
	}

	// A second, conflicting patch against the same base must not move the branch.
	writeFile(t, filepath.Join(work, "file.txt"), "one\ntwo\nthree\nFOUR\n")
	conflicting := gitRun(t, work, "diff")
	writeFile(t, filepath.Join(work, "file.txt"), string(original))
	resp = e.postPatch("/api/v1/repos/alice/demo/patch?base="+head+"&branch=feature", conflicting, e.token)
	body := decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("conflict status = %d (%v)", resp.StatusCode, body)
	}
	if body["error"] != "patch_conflict" {
		t.Fatalf("conflict body = %v", body)
	}
	if files, _ := body["files"].([]any); len(files) != 1 || files[0] != "file.txt" {
		t.Fatalf("conflict files = %v", body["files"])
	}
	if got := strings.TrimSpace(string(gitRun(t, e.store.RepoDir("alice", "demo"), "rev-parse", "refs/heads/feature"))); got != commit {
		t.Fatalf("feature moved after conflict: %s", got)
	}

	// A different user may read but not write.
	otherToken, otherHash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.CreateUser(context.Background(), "bob", otherHash); err != nil {
		t.Fatal(err)
	}
	resp = e.postPatch(path, patch, otherToken)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner patch status = %d, want 403", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, "/api/v1/repos/alice/demo/diff/"+head+"/"+commit, otherToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("non-owner read status = %d, want 200", resp.StatusCode)
	}
}

func TestWebhookCreation(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")

	resp := e.do(http.MethodPost, "/api/v1/repos/alice/demo/webhooks", e.token, map[string]string{
		"target_url": "https://example.test/hook",
	})
	hook := decode[map[string]any](t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("webhook status = %d (%v)", resp.StatusCode, hook)
	}
	if hook["secret"] == "" || hook["target_url"] != "https://example.test/hook" {
		t.Fatalf("webhook body = %v", hook)
	}

	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/webhooks", e.token, map[string]string{
		"target_url": "file:///etc/passwd",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad webhook status = %d, want 400", resp.StatusCode)
	}

	otherToken, otherHash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.CreateUser(context.Background(), "bob", otherHash); err != nil {
		t.Fatal(err)
	}
	resp = e.do(http.MethodPost, "/api/v1/repos/alice/demo/webhooks", otherToken, map[string]string{
		"target_url": "https://example.test/other",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-owner webhook status = %d, want 403", resp.StatusCode)
	}
}

func TestInternalPostReceive(t *testing.T) {
	e := newEnv(t)
	e.createRepo("demo")

	payload := map[string]string{
		"repo":    "alice/demo",
		"oldrev":  strings.Repeat("0", 40),
		"newrev":  strings.Repeat("1", 40),
		"refname": "refs/heads/main",
	}
	body, _ := json.Marshal(payload)

	req := httptest.NewRequest(http.MethodPost, "/internal/hooks/post-receive", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("loopback status = %d (%s)", rec.Code, rec.Body.String())
	}
	if e.hooks.count() != 1 || e.hooks.last().NewRev != strings.Repeat("1", 40) {
		t.Fatalf("hook events = %+v", e.hooks.events)
	}

	// Non-loopback callers see a 404.
	req = httptest.NewRequest(http.MethodPost, "/internal/hooks/post-receive", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:5555"
	rec = httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-loopback status = %d, want 404", rec.Code)
	}

	// Unknown repositories and malformed refs are rejected.
	payload["repo"] = "alice/missing"
	body, _ = json.Marshal(payload)
	req = httptest.NewRequest(http.MethodPost, "/internal/hooks/post-receive", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown repo status = %d, want 404", rec.Code)
	}

	payload["repo"] = "alice/demo"
	payload["refname"] = "main"
	body, _ = json.Marshal(payload)
	req = httptest.NewRequest(http.MethodPost, "/internal/hooks/post-receive", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad ref status = %d, want 400", rec.Code)
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:1":    true,
		"[::1]:2222":     true,
		"192.0.2.1:1234": false,
		"10.0.0.5:80":    false,
		"not-an-address": false,
		"":               false,
	} {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

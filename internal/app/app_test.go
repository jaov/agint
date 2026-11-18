package app_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"agint/internal/app"
	"agint/internal/auth"
	"agint/internal/db"
	"agint/internal/webhook"
)

type delivery struct {
	body []byte
	sig  string
}

type harness struct {
	t          *testing.T
	app        *app.App
	cancel     context.CancelFunc
	done       chan error
	token      string
	user       db.User
	keyPath    string
	home       string
	secret     string
	deliveries chan delivery
	receiver   *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	h := &harness{
		t:          t,
		home:       filepath.Join(root, "home"),
		deliveries: make(chan delivery, 16),
		done:       make(chan error, 1),
	}
	if err := os.MkdirAll(h.home, 0o700); err != nil {
		t.Fatal(err)
	}

	application, err := app.New(app.Config{
		DataDir:  filepath.Join(root, "data"),
		SSHAddr:  "127.0.0.1:0",
		HTTPAddr: "127.0.0.1:0",
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	h.app = application

	h.receiver = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case h.deliveries <- delivery{body: body, sig: r.Header.Get(webhook.SignatureHeader)}:
		default:
			t.Errorf("webhook delivery channel full")
		}
		w.WriteHeader(http.StatusOK)
	}))

	token, hash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	h.token = token
	h.user, err = h.app.DB.CreateUser(context.Background(), "alice", hash)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	t.Cleanup(func() {
		if h.cancel != nil {
			h.cancel()
		}
		select {
		case err := <-h.done:
			if err != nil {
				t.Errorf("app run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("app did not shut down")
		}
		h.receiver.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- h.app.Run(ctx) }()

	h.waitForReady()

	keyPath := filepath.Join(root, "id_ed25519")
	h.keyPath = keyPath
	authorized := h.writeKey(t, keyPath)

	h.expectStatus(h.request(http.MethodPost, "/api/v1/repos", h.token, map[string]string{"name": "demo"}), http.StatusCreated)
	h.expectStatus(h.request(http.MethodPost, "/api/v1/keys", h.token, map[string]string{"public_key": authorized}), http.StatusCreated)

	resp := h.request(http.MethodPost, "/api/v1/repos/alice/demo/webhooks", h.token, map[string]string{
		"target_url": h.receiver.URL,
	})
	var hook struct {
		Secret string `json:"secret"`
	}
	h.decode(resp, http.StatusCreated, &hook)
	h.secret = hook.Secret

	return h
}

func (h *harness) waitForReady() {
	h.t.Helper()
	httpURL := "http://" + h.app.HTTPAddr() + "/api/v1/repos"
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-h.done:
			h.t.Fatalf("app stopped before becoming ready: %v", err)
		default:
		}
		if !strings.HasSuffix(h.app.SSHAddr(), ":0") {
			if resp, err := http.Get(httpURL); err == nil {
				_ = resp.Body.Close()
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("app never became ready (http %s, ssh %s)", h.app.HTTPAddr(), h.app.SSHAddr())
}

// writeKey stores an OpenSSH private key and returns its authorized_keys line.
func (h *harness) writeKey(t *testing.T, path string) string {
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
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

func (h *harness) cloneURL(keyPath string) string {
	return "ssh://alice@" + h.app.SSHAddr() + "/alice/demo.git"
}

func (h *harness) git(keyPath, dir string, args ...string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_SSH_COMMAND="+sshCommand(keyPath),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"HOME="+h.home,
		"SHELL=/bin/sh",
		"GIT_AUTHOR_NAME=Agent", "GIT_AUTHOR_EMAIL=agent@agint",
		"GIT_COMMITTER_NAME=Agent", "GIT_COMMITTER_EMAIL=agent@agint",
	)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (h *harness) mustGit(keyPath, dir string, args ...string) string {
	h.t.Helper()
	out, err := h.git(keyPath, dir, args...)
	if err != nil {
		h.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func (h *harness) mustGitRaw(keyPath, dir string, args ...string) []byte {
	h.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_SSH_COMMAND="+sshCommand(keyPath),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"HOME="+h.home,
		"SHELL=/bin/sh",
	)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr = string(exitErr.Stderr)
		}
		h.t.Fatalf("git %v: %v\n%s", args, err, stderr)
	}
	return out
}

func sshCommand(keyPath string) string {
	return fmt.Sprintf(
		"ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes -o LogLevel=ERROR",
		keyPath)
}

func (h *harness) request(method, path, token string, body any) *http.Response {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://"+h.app.HTTPAddr()+path, reader)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func (h *harness) rawRequest(method, path string, body []byte, token string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, "http://"+h.app.HTTPAddr()+path, bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func (h *harness) decode(resp *http.Response, wantStatus int, dst any) {
	h.t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		body, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("status = %d, want %d: %s", resp.StatusCode, wantStatus, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		h.t.Fatalf("decode response: %v", err)
	}
}

func (h *harness) expectStatus(resp *http.Response, want int) {
	h.t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("status = %d, want %d: %s", resp.StatusCode, want, body)
	}
}

func (h *harness) nextDelivery() (webhook.Payload, []byte) {
	h.t.Helper()
	select {
	case d := <-h.deliveries:
		if got, want := d.sig, webhook.Sign(h.secret, d.body); got != want {
			h.t.Fatalf("webhook signature = %q, want %q", got, want)
		}
		var payload webhook.Payload
		if err := json.Unmarshal(d.body, &payload); err != nil {
			h.t.Fatalf("decode webhook payload: %v", err)
		}
		return payload, d.body
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out waiting for a webhook delivery")
		return webhook.Payload{}, nil
	}
}

func TestEndToEndGitOverSSH(t *testing.T) {
	h := newHarness(t)
	clone := filepath.Join(t.TempDir(), "clone")

	if out, err := h.git(h.keyPath, "", "clone", "-q", h.cloneURL(h.keyPath), clone); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}

	writeFile(t, filepath.Join(clone, "readme.md"), "hello\n")
	h.mustGit(h.keyPath, clone, "add", "readme.md")
	h.mustGit(h.keyPath, clone, "commit", "-qm", "first")
	firstCommit := h.mustGit(h.keyPath, clone, "rev-parse", "HEAD")
	if out, err := h.git(h.keyPath, clone, "push", "-q", "origin", "main"); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}

	payload, _ := h.nextDelivery()
	if payload.Repo != "alice/demo" || payload.RefName != "refs/heads/main" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.NewRev != firstCommit {
		t.Fatalf("newrev = %s, want %s", payload.NewRev, firstCommit)
	}
	if payload.OldRev != strings.Repeat("0", 40) {
		t.Fatalf("oldrev = %s, want zero", payload.OldRev)
	}

	writeFile(t, filepath.Join(clone, "readme.md"), "hello\nworld\n")
	h.mustGit(h.keyPath, clone, "commit", "-qam", "second")
	secondCommit := h.mustGit(h.keyPath, clone, "rev-parse", "HEAD")
	h.mustGit(h.keyPath, clone, "push", "-q", "origin", "main")
	payload, _ = h.nextDelivery()
	if payload.NewRev != secondCommit {
		t.Fatalf("newrev = %s, want %s", payload.NewRev, secondCommit)
	}

	// /diff must return exactly what git prints locally.
	resp := h.request(http.MethodGet, "/api/v1/repos/alice/demo/diff/"+firstCommit+"/"+secondCommit, h.token, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diff status = %d", resp.StatusCode)
	}
	serverDiff, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	localDiff := h.mustGitRaw(h.keyPath, clone, "diff", "-U3", firstCommit+".."+secondCommit)
	if !bytes.Equal(serverDiff, localDiff) {
		t.Fatalf("diff mismatch:\nserver:\n%s\nlocal:\n%s", serverDiff, localDiff)
	}

	resp = h.request(http.MethodGet, "/api/v1/repos/alice/demo/stat/"+firstCommit+"/"+secondCommit, h.token, nil)
	defer resp.Body.Close()
	stat, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stat), "readme.md") {
		t.Fatalf("stat = %q", stat)
	}

	// Apply an agent-style patch onto a new branch.
	writeFile(t, filepath.Join(clone, "readme.md"), "hello\nworld\nfrom patch\n")
	patch := h.mustGitRaw(h.keyPath, clone, "diff")
	writeFile(t, filepath.Join(clone, "readme.md"), "hello\nworld\n")

	patchResp := h.rawRequest(http.MethodPost,
		"/api/v1/repos/alice/demo/patch?base="+secondCommit+"&branch=feature&message=patch+it",
		patch, h.token)
	var applied struct {
		Branch string `json:"branch"`
		Commit string `json:"commit"`
		Files  []string
	}
	h.decode(patchResp, http.StatusOK, &applied)
	if applied.Branch != "feature" || applied.Commit == "" {
		t.Fatalf("patch response = %+v", applied)
	}
	payload, _ = h.nextDelivery()
	if payload.RefName != "refs/heads/feature" || payload.NewRev != applied.Commit {
		t.Fatalf("patch webhook = %+v", payload)
	}

	h.mustGit(h.keyPath, clone, "fetch", "-q", "origin", "feature")
	if got := h.mustGit(h.keyPath, clone, "show", "origin/feature:readme.md"); got != "hello\nworld\nfrom patch" {
		t.Fatalf("feature content = %q", got)
	}

	// Read-only users may clone but not push.
	bobToken, bobHash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.DB.CreateUser(context.Background(), "bob", bobHash); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	bobKey := filepath.Join(t.TempDir(), "id_ed25519")
	bobAuthorized := h.writeKey(t, bobKey)
	h.expectStatus(h.request(http.MethodPost, "/api/v1/keys", bobToken, map[string]string{"public_key": bobAuthorized}), http.StatusCreated)

	bobClone := filepath.Join(t.TempDir(), "bob")
	if out, err := h.git(bobKey, "", "clone", "-q", h.cloneURL(bobKey), bobClone); err != nil {
		t.Fatalf("bob clone: %v\n%s", err, out)
	}
	writeFile(t, filepath.Join(bobClone, "bob.txt"), "nope\n")
	h.mustGit(bobKey, bobClone, "add", "bob.txt")
	h.mustGit(bobKey, bobClone, "commit", "-qm", "bob")
	if out, err := h.git(bobKey, bobClone, "push", "-q", "origin", "main"); err == nil {
		t.Fatalf("bob push unexpectedly succeeded:\n%s", out)
	}

	remote := strings.TrimSpace(string(h.mustGitRaw(h.keyPath, bobClone, "ls-remote", h.cloneURL(h.keyPath), "refs/heads/main")))
	if !strings.Contains(remote, secondCommit) {
		t.Fatalf("remote main = %q, want %s", remote, secondCommit)
	}

	// Arbitrary commands and traversal are rejected by the SSH server.
	assertSSHRejected(t, h, h.keyPath, h.user.Username, "echo pwned")
	assertSSHRejected(t, h, h.keyPath, h.user.Username, "git-upload-pack '../../etc/passwd.git'")
}

func assertSSHRejected(t *testing.T, h *harness, keyPath, user, command string) {
	t.Helper()
	args := strings.Fields(sshCommand(keyPath))
	args = append(args, "-p", portOf(t, h.app.SSHAddr()), user+"@"+hostOf(t, h.app.SSHAddr()), command)
	cmd := exec.Command("ssh", args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("ssh %q unexpectedly succeeded: %s", command, out)
	}
	if strings.Contains(string(out), "pwned") {
		t.Fatalf("ssh %q executed: %s", command, out)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hostOf(t *testing.T, addr string) string {
	t.Helper()
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i]
		}
	}
	t.Fatalf("no host in %q", addr)
	return ""
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[i+1:]
		}
	}
	t.Fatalf("no port in %q", addr)
	return ""
}

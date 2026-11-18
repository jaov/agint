# AGENTS.md — Architectural & Implementation Specification for agint, an Agent-First Git Forge

## 0. LEARNINGS.md
Every time you learn something while implementing this, add it to LEARNINGS.md, including the problem you encountered and how you resolved it.

## 1. Objective & Design Philosophy
Build a single-binary, zero-bloat Git forge in Go backed by SQLite, optimized for autonomous coding agents rather than human web browsers. 
* **No Web UI:** Do not build HTML templates, CSS, or JavaScript frontends.
* **No Heavy Dependencies:** Rely strictly on the Go standard library (`net/http`, `database/sql`, `os/exec`, `crypto/sha256`), `golang.org/x/crypto/ssh`, and a pure-Go or CGO-free SQLite driver (e.g., `modernc.org/sqlite`).
* **Primitives Over Frameworks:** Expose raw Git packfile transport over embedded SSH, minimal JSON endpoints over HTTP, and deterministic patch-validation hooks.

---

## 2. System Architecture & Directory Layout

Structure the repository cleanly using standard Go project conventions:

```text
/cmd/agint/main.go          # Entrypoint: CLI, initializes SQLite, starts SSH & HTTP servers concurrently
/internal/app/              # Composition root: owns listeners, wiring, graceful shutdown
/internal/db/               # SQLite schema migrations and plain SQL query functions
/internal/auth/             # API token generation and hashing
/internal/ssh/              # Embedded SSH server, public key auth, and git-receive/upload-pack piping
/internal/git/              # Bare repo initialization, diff extraction, and patch validation primitives
/internal/api/              # Minimalist HTTP JSON handlers (repos, keys, diffs, internal webhooks)
/internal/webhook/          # Asynchronous webhook dispatcher and test-gate runner

```

---

## 3. Database Schema (SQLite)

Implement idempotent startup migrations using SQLite with `PRAGMA journal_mode=WAL;` and `PRAGMA foreign_keys=ON;`.

```sql
CREATE TABLE IF NOT EXISTS users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    username TEXT UNIQUE NOT NULL,
    api_token_hash TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS ssh_keys (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    public_key TEXT UNIQUE NOT NULL,
    fingerprint TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS repositories (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    owner_id INTEGER NOT NULL,
    default_branch TEXT DEFAULT 'main',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(owner_id, name),
    FOREIGN KEY(owner_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS webhooks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo_id INTEGER NOT NULL,
    target_url TEXT NOT NULL,
    secret TEXT NOT NULL,
    FOREIGN KEY(repo_id) REFERENCES repositories(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS issues (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo_id INTEGER NOT NULL,
    number INTEGER NOT NULL,
    author_id INTEGER NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'open',
    created_at TEXT NOT NULL,
    closed_at TEXT,
    UNIQUE(repo_id, number),
    FOREIGN KEY(repo_id) REFERENCES repositories(id) ON DELETE CASCADE,
    FOREIGN KEY(author_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS pulls (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo_id INTEGER NOT NULL,
    number INTEGER NOT NULL,
    author_id INTEGER NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    base_branch TEXT NOT NULL,
    base_sha TEXT NOT NULL,
    head_branch TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'open',
    additions INTEGER NOT NULL DEFAULT 0,
    deletions INTEGER NOT NULL DEFAULT 0,
    files INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    merged_at TEXT,
    merged_sha TEXT,
    UNIQUE(repo_id, number),
    FOREIGN KEY(repo_id) REFERENCES repositories(id) ON DELETE CASCADE,
    FOREIGN KEY(author_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS pull_revisions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    pull_id INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE(pull_id, head_sha),
    FOREIGN KEY(pull_id) REFERENCES pulls(id) ON DELETE CASCADE
);

```

---

## 4. Core Subsystems to Implement

### A. Embedded SSH Server (`/internal/ssh`)

* Listen on a configurable TCP port (default `:2222`).
* Auto-generate an `ed25519` host key on first boot if none exists at the configured key path.
* **Authentication:** In `PublicKeyCallback`, serialize the incoming `ssh.PublicKey` via `ssh.MarshalAuthorizedKey`, match against `ssh_keys.public_key`, and attach `user_id` and `username` to `ssh.Permission.Extensions`.
* **Command Execution:** Accept `"session"` channels and listen for `"exec"` requests.
* Parse the exec payload (strip the 4-byte uint32 big-endian length prefix).
* Allow **only** `git-receive-pack` and `git-upload-pack`. Reject all other commands immediately.
* Sanitize the repository argument: strip quotes, prevent directory traversal (`filepath.Base` validation, alphanumeric + hyphens/underscores only, ending in `.git`).
* Execute `exec.Command(gitCmd, fullRepoPath)` with `Stdin`, `Stdout`, and `Stderr` bound directly to the `ssh.Channel`. Send the exit status (`exit-status` request) before closing the channel.



### B. Bare Repository & Patch Primitives (`/internal/git`)

* Store bare repositories on disk at `<DATA_DIR>/repos/<owner>/<name>.git`.
* **Repo Provisioning:** Run `git init --bare --initial-branch=main <path>`. Immediately write an executable `hooks/post-receive` script inside the bare repo that POSTs `oldrev`, `newrev`, `refname`, and `repo` (as `owner/name`) to the internal HTTP loopback endpoint. The hook reads `<DATA_DIR>/.internal-url` at push time so changing the HTTP port never requires re-provisioning repositories; delivery failures are swallowed so a push is never rejected.
* **Context-Optimized Diffs:** Implement functions wrapping `git diff`:
* `GetStat(repo, base, head)`: runs `git diff --stat <base>..<head>`
* `GetPatch(repo, base, head, contextLines)`: runs `git diff -U<contextLines> <base>..<head>`


* **Patch Verification / Application:** Implement `ApplyPatchDryRun` (`git apply --check --3way`) and `ApplyPatch` (`git apply --3way` with `.rej` capture on failure) in ephemeral temporary worktrees (`git worktree add --detach`) so bare repositories are never corrupted.

### C. Minimalist HTTP REST API (`/internal/api`)

Authenticate external endpoints via `Authorization: Bearer <token>` hashed against `users.api_token_hash`. Bind `/internal/*` routes strictly to `127.0.0.1`.

| Method | Endpoint | Purpose |
| --- | --- | --- |
| `POST` | `/api/v1/repos` | Initialize a new bare repository in SQLite and on disk. |
| `POST` | `/api/v1/keys` | Register an SSH public key for the authenticated user. |
| `GET` | `/api/v1/repos/{owner}/{name}/stat/{base}/{head}` | Return raw `git diff --stat` text (`text/plain`). |
| `GET` | `/api/v1/repos/{owner}/{name}/diff/{base}/{head}?u=3` | Return raw unified diff (`text/plain`) for direct LLM context ingestion. |
| `POST` | `/api/v1/repos/{owner}/{name}/patch` | Accept a raw unified diff body, test/apply in a temporary worktree, commit to target branch, or return structured `.rej` error details (`422 Unprocessable Entity`). |
| `POST` | `/api/v1/repos/{owner}/{name}/issues` | Open an issue (`{"title","body"}`); any authenticated user may do this. |
| `GET` | `/api/v1/repos/{owner}/{name}/issues?state=open\|closed\|all` | List issue summaries, newest first (default `open`). |
| `GET` | `/api/v1/repos/{owner}/{name}/issues/{number}` | Fetch one issue with its body. |
| `PATCH` | `/api/v1/repos/{owner}/{name}/issues/{number}` | Close or reopen an issue (`{"state":"closed"}`); author or owner only. |
| `POST` | `/api/v1/repos/{owner}/{name}/pulls` | Open a pull request with a frozen head; any authenticated user. |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls?state=open\|merged\|closed\|all` | List pull summaries (default `open`). |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}` | Fetch one pull with base/head SHAs and diff stats. |
| `PATCH` | `/api/v1/repos/{owner}/{name}/pulls/{number}` | Close or reopen; author or owner only. |
| `POST` | `/api/v1/repos/{owner}/{name}/pulls/{number}/refresh` | Re-pin base/head and re-check the 200-line/10-file caps. |
| `POST` | `/api/v1/repos/{owner}/{name}/pulls/{number}/merge` | Fast-forward merge; owner only. |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}/diff` | Raw unified diff for review tools (`text/x-diff`). |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}/patch` | format-patch/mbox series for `git am` (`application/mbox`). |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}/revisions` | Pinned head SHAs for `git range-diff`. |
| `POST` | `/api/v1/repos/{owner}/{name}/webhooks` | Register a webhook target URL; returns the generated signing secret once. |
| `POST` | `/internal/hooks/post-receive` | Receive push events from bare repo hooks and enqueue webhook deliveries. |

Users and API tokens are provisioned out of band with the CLI (`agint user create`), so no unauthenticated user-creation endpoint exists. Pull requests pin the head SHA at open, cap changes at 200 lines and 10 files, and merge fast-forward only.

### D. Asynchronous Webhook Dispatcher (`/internal/webhook`)

* Use a bounded buffered Go channel (`make(chan PushEvent, 256)`) drained by a small worker pool.
* Sign outbound HTTP JSON payloads using HMAC-SHA256 (`X-Agint-Signature-256`) with `webhooks.secret`.
* Implement exponential backoff retries (e.g., 3 attempts: 1s, 5s, 15s) with strict HTTP client timeouts (`10s`).

---

## 5. Coding Standards & Testing Requirements for the Agent

1. **Explicit Error Handling:** Wrap all errors with context (`fmt.Errorf("ssh exec %s: %w", repo, err)`). Never ignore errors from `Close()` on file/DB writes or Git command execution.
2. **Path Traversal & Injection Guards:** Never pass raw user strings into shell interpreters (`sh -c`). Always invoke `git` directly via `exec.Command("git", args...)` and validate repository names against `^[a-zA-Z0-9_-]+$`.
3. **Integration Tests:** Write end-to-end Go tests (`*_test.go`) that spin up the server on ephemeral ports (`:0`), generate a temporary `ed25519` keypair, execute actual `git clone`, `git commit`, and `git push` commands via `os/exec` over SSH, and verify that the `post-receive` webhook fires and the `/diff` endpoint returns the exact unified patch.

---

## 6. Engineering Principles

These preferences outrank cleverness and feature parity. When in doubt, choose the smaller, simpler option.

1. **Primitives that compose.** Prefer a small number of orthogonal, well-abstracted primitives (a store, a runner, a dispatcher) that callers combine, over wide interfaces with many one-off methods. A new behavior should usually be a new composition, not a new endpoint, package, or abstraction layer.
2. **Simplicity and low maintenance.** Fewer features, fewer dependencies, and less code win. Do not add an endpoint, table, background worker, or third-party module unless the existing primitives cannot express the need. Every dependency must justify its build and upgrade cost. Standard library first.
3. **Small, orthogonal commits.** Each commit should do one thing, be cherry-pickable, and be deletable on its own. Avoid mixing refactors, formatting, and behavior changes; avoid commits that only make sense as part of a chain.
4. **Dogfood continuously.** agint is the tool we use to build agint. New code reaching `main` for this project should be integrated through pull requests in a running instance of agint, not by pushing directly to `main` once the machinery supports it. Exercise new API/SSH behavior against our own repository as part of normal development, not only in tests.
5. **Automate repeated Git ceremony.** If you notice yourself running the same sequence of Git commands more than a couple of times (creating a branch, producing a patch, applying it, syncing a worktree), stop and fold that sequence into agint's primitives or CLI instead of repeating it by hand.


```


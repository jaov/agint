<h1 align="center">agint</h1>

<p align="center">
  <strong>ag</strong>ent + <strong>g</strong>it<br>
  <em>A single-binary Git forge for autonomous coding agents.</em>
</p>

agint is a single-binary Git forge: embedded SSH for Git transport, a small JSON
API over HTTP, bare repositories on disk, and SQLite for metadata. No HTML, no
JavaScript, no frontend, no ORM.

## Build and run

```sh
go build ./cmd/agint

# Create the first user; the token is printed once.
./agint user create -data-dir ./data -username alice > token.txt

# Register a public key for that user.
./agint key add -data-dir ./data -username alice -key ~/.ssh/id_ed25519.pub

# Serve SSH on :2222 and HTTP on :8080.
./agint serve -data-dir ./data
```

Configuration is flags plus environment variables:

| Flag | Environment | Default |
| --- | --- | --- |
| `-data-dir` | `AGINT_DATA_DIR` | `data` |
| `-ssh-addr` | `AGINT_SSH_ADDR` | `:2222` |
| `-http-addr` | `AGINT_HTTP_ADDR` | `:8080` |
| `-host-key` | `AGINT_HOST_KEY` | `<data-dir>/host_key` |
| | `AGINT_INTERNAL_URL` | derived from the HTTP listener |
| | `AGINT_LOG_LEVEL` | `info` |

On first boot the server generates an ed25519 host key. Repositories live at
`<data-dir>/repos/<owner>/<name>.git`; the database is `<data-dir>/agint.db`.

## Using it

Repositories are namespaced by owner. Create one with the API, then use normal
Git over SSH:

```sh
TOKEN=$(cat token.txt)

curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"demo"}' http://127.0.0.1:8080/api/v1/repos

git clone ssh://alice@127.0.0.1:2222/alice/demo.git
cd demo
git commit --allow-empty -m "hello"
git push origin main
```

The SSH user name in the URL is ignored: the presented key decides who you are.
The repository owner may push; any registered user may clone.

### Endpoints

All `/api/v1` endpoints require `Authorization: Bearer <token>`.

| Method | Path | Purpose |
| --- | --- | --- |
| `POST` | `/api/v1/repos` | Create `<owner>/<name>` (`{"name","default_branch"}`). |
| `POST` | `/api/v1/keys` | Register an SSH public key (`{"public_key"}`). |
| `GET` | `/api/v1/repos/{owner}/{name}/stat/{base}/{head}` | `git diff --stat` as `text/plain`. |
| `GET` | `/api/v1/repos/{owner}/{name}/diff/{base}/{head}?u=3` | Unified diff as `text/plain` (context 0-25). |
| `POST` | `/api/v1/repos/{owner}/{name}/patch?base=&branch=&message=` | Apply a raw unified diff, commit it, advance the branch. |
| `POST` | `/api/v1/repos/{owner}/{name}/issues` | Open an issue (`{"title","body"}`); any authenticated user may do this. |
| `GET` | `/api/v1/repos/{owner}/{name}/issues?state=open\|closed\|all` | List issue summaries, newest first (default `open`). |
| `GET` | `/api/v1/repos/{owner}/{name}/issues/{number}` | Fetch one issue with its body. |
| `PATCH` | `/api/v1/repos/{owner}/{name}/issues/{number}` | Close or reopen (`{"state":"closed"}`); author or owner only. |
| `POST` | `/api/v1/repos/{owner}/{name}/pulls` | Open a pull request (`{"title","body","base","head"}`); any authenticated user. |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls?state=open\|merged\|closed\|all` | List pull summaries (default `open`). |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}` | Fetch one pull with base/head SHAs and stats. |
| `PATCH` | `/api/v1/repos/{owner}/{name}/pulls/{number}` | Close or reopen; author or owner only. |
| `POST` | `/api/v1/repos/{owner}/{name}/pulls/{number}/refresh` | Re-pin base/head and re-check the caps. |
| `POST` | `/api/v1/repos/{owner}/{name}/pulls/{number}/merge` | Fast-forward merge; owner only. |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}/diff?u=3` | Unified diff (`text/x-diff`). |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}/patch` | format-patch/mbox series (`application/mbox`). |
| `GET` | `/api/v1/repos/{owner}/{name}/pulls/{number}/revisions` | Pinned head SHAs, for `git range-diff`. |
| `POST` | `/api/v1/repos/{owner}/{name}/webhooks` | Add a webhook target (`{"target_url"}`), returns the secret once. |
| `POST` | `/internal/hooks/post-receive` | Loopback-only push hook receiver. |

Refs containing slashes can be passed as `?base=`/`?head=` query parameters
instead of path segments.

### Reading context for an agent

```sh
curl -sS -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8080/api/v1/repos/alice/demo/diff/main~1/main?u=3"
```

### Applying a patch

Patches are applied inside a throwaway `git worktree`, committed with the
token owner's identity, and the target branch is advanced with a compare-and-swap.
If the branch exists, the patch is applied on top of the branch tip, so a stale
base can never rewind history.

```sh
git diff > change.patch
curl -sS -X POST -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: text/plain' --data-binary @change.patch \
  "http://127.0.0.1:8080/api/v1/repos/alice/demo/patch?base=main&branch=feature&message=add+feature"
```

A clean application returns `200` with `branch`, `base`, `commit`, `oldrev`, and
`files`. Conflicts return `422`:

```json
{"error":"patch_conflict","files":["file.txt"],"detail":"..."}
```

A new branch plus patch application is the primitive pull-request flow: apply to
a feature branch, review the diff, then apply the follow-up to the default
branch.

### Issues

Issues are repo-scoped and numbered per repository. Any authenticated user can
open an issue on any repository, which is how one repo's agent reports problems
to another; only the issue author or the repo owner can close or reopen it.

```sh
curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"title":"State directory is not discoverable","body":"Reproduction..."}' \
  http://127.0.0.1:8080/api/v1/repos/alice/demo/issues

curl -sS -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8080/api/v1/repos/alice/demo/issues?state=open"

curl -sS -X PATCH -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"state":"closed"}' \
  http://127.0.0.1:8080/api/v1/repos/alice/demo/issues/1
```

Listing returns summaries without bodies; fetch a single issue for the full
description. There are intentionally no comments, labels, or issue webhooks yet:
agents poll `?state=open`, and closing is an explicit state change rather than a
merge side effect.

### Pull requests

A pull request is a frozen commit for human review. Opening one records the
`head_sha`; later pushes do not change the review until an explicit refresh.
Only the repository owner can merge, and merges are fast-forward only.

- **Caps**: 200 changed lines (`additions + deletions`) and 10 files. Over-limit
  requests are rejected with `422 pull_too_large`; split the work instead.
- **Frozen head**: `head_sha` is captured at open; `POST .../refresh` re-pins the
  branch, recomputes stats, and records a revision.
- **Fast-forward**: the current base tip must contain the pull head; otherwise
  merge returns `409 rebase_required`.
- **Interop**: the pull head is mirrored to `refs/pulls/{n}/head`, and raw diff,
  mbox patch, and revision endpoints are provided for Git tools and diff viewers.
- **No comments or approvals**; review feedback goes through issues or chat.

```sh
# Open (base defaults to the repository default branch)
curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"title":"Add feature","body":"Refs #3","base":"main","head":"agent/feature"}' \
  http://127.0.0.1:8080/api/v1/repos/alice/demo/pulls

# Review
curl -sS -H "Authorization: Bearer $TOKEN" \
  http://127.0.0.1:8080/api/v1/repos/alice/demo/pulls/1
curl -sS -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8080/api/v1/repos/alice/demo/pulls/1/diff?u=3"

# Merge
curl -sS -X POST -H "Authorization: Bearer $TOKEN" \
  http://127.0.0.1:8080/api/v1/repos/alice/demo/pulls/1/merge
```

Reviewers who prefer their own tools should start with
[`docs/review.md`](docs/review.md), which maps the endpoints to `delta`,
`difftastic`, `tig`/`lazygit`, editors, and `git range-diff`.

### Webhooks

```sh
curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"target_url":"https://example.test/hook"}' \
  http://127.0.0.1:8080/api/v1/repos/alice/demo/webhooks
```

The response includes the generated `secret`. Deliveries are asynchronous, signed
with HMAC-SHA256 over the exact body:

```
X-Agint-Signature-256: sha256=<hex digest>
```

Payload:

```json
{
  "event": "push",
  "repo": "alice/demo",
  "oldrev": "…",
  "newrev": "…",
  "refname": "refs/heads/main",
  "received_at": "2026-11-18T10:00:00Z"
}
```

Retries back off at 1s/5s/15s with a 10s request timeout. A slow webhook
consumer never blocks a push: the queue is bounded and drops (with a log line)
when full.

## Permanent test remote (VM)

`scripts/vm.sh` maintains a long-lived Ubuntu VM that runs agint under systemd:

```sh
scripts/vm.sh up       # create/start the VM, deploy agint, create the repo
scripts/vm.sh deploy   # rebuild and redeploy the binary, rotate the API token
scripts/vm.sh status   # VM, service, and API state
scripts/vm.sh remote   # configure the local "vm" remote and its ssh command
scripts/vm.sh token    # print the API token
```

Defaults: `ssh://agint@agint-test/agint/agint.git` and
`http://192.168.122.50:8080`. `scripts/vm.sh` keeps a managed `Host agint-test`
block in `~/.ssh/config` (key, port, no host-key prompts), so any clone of the
repository works without extra environment variables. The VM disk and image
cache live on persistent storage (`/mnt/totalnet/archivos/agint-vm`), while the
client key and token live under `~/.local/share/agint-vm`. The address is a
reserved DHCP lease, the VM autostarts with libvirt, and `agint.service` is
enabled inside the guest, so the remote survives host and guest reboots once the
share is mounted.

Override locations with `AGINT_VM_STATE_DIR`, `AGINT_VM_CONFIG_DIR`,
`AGINT_VM_NAME`, `AGINT_VM_IP`, `AGINT_VM_SSH_ALIAS`, and `AGINT_VM_REMOTE`.

The vmlite friction encountered while building this workflow is documented in
[`docs/vmlite-feedback.md`](docs/vmlite-feedback.md).

### Additional owners

The instance is multi-owner. Each owner has its own key, token, and SSH alias:

| Owner | Repo | SSH URL | Credentials |
| --- | --- | --- | --- |
| `agint` | `agint/agint` | `ssh://agint@agint-test/agint/agint.git` | `client_ed25519`, `token` |
| `vmlite` | `vmlite/vmlite` | `ssh://vmlite@agint-vmlite/vmlite/vmlite.git` | `vmlite_ed25519`, `vmlite.token` |

Credential paths are relative to `~/.local/share/agint-vm/`. To add another
owner:

1. Generate a new key: `ssh-keygen -t ed25519 -N '' -f ~/.local/share/agint-vm/NAME_ed25519`.
2. Upload the public key and, inside the guest as the forge OS user, run
   `agint user create -username NAME`, `agint key add -username NAME -key …`, and
   `agint user token -username NAME`; store that token on the host as
   `~/.local/share/agint-vm/NAME.token`.
3. Create the repository with that owner's token:
   `POST /api/v1/repos {"name":"REPO"}`.
4. Add a separate SSH `Host` block (unique alias, `IdentityFile` = the new key),
   then `git remote add … ssh://NAME@ALIAS/NAME/REPO.git`.

Each owner needs a distinct key because `ssh_keys.public_key` is globally
unique, and repository creation authenticates as the owner being created.
Owner-only pushes still apply: the `agint` key can open issues on `vmlite/vmlite`
but cannot push to it.

## Design notes

* **Primitives over methods.** `internal/git` is a store over the git CLI;
  `internal/webhook` is one queue plus one signer; the API composes them.
* **No shell.** Git is always invoked via `exec.Command` after name/ref
  validation. Repository names must match `^[a-zA-Z0-9][a-zA-Z0-9_-]*$`.
* **Write isolation.** Patches never touch bare repositories directly; they run
  in temporary worktrees that are always removed.
* **Loopback-only internals.** `/internal/*` returns 404 unless the request's
  peer address is loopback.
* **Few dependencies.** Standard library, `golang.org/x/crypto/ssh`, and
  `modernc.org/sqlite` (pure Go, no CGO).

## Tests

```sh
go test ./... -count=1
go test -race ./... -count=1
```

`internal/app/app_test.go` is the end-to-end test: it starts the real servers on
ephemeral ports, registers a generated ed25519 key, runs actual
`git clone`/`commit`/`push` over SSH, verifies the webhook signature and payload,
compares `/diff` output byte-for-byte with local `git diff`, applies a patch, and
checks that a non-owner can clone but not push.

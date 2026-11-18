# LEARNINGS

Each entry records a problem encountered while building agint and how it was
resolved.

## SQLite driver vs. installed Go

`modernc.org/sqlite` v1.60.1 (the newest cached copy) declares `go 1.26.0`, which
would force a toolchain download on a machine with Go 1.22. agint needs
nothing newer than Go 1.22, so pin `modernc.org/sqlite v1.35.0` (and
`golang.org/x/crypto v0.31.0`): all transitive modules declare `go <= 1.21`.
Trade-off: an older bundled SQLite engine, irrelevant for plain DDL/DML.

## `git apply --check --3way` does not fail on conflicts

`git apply --check --3way` exits 0 while printing "with conflicts"; it only
checks that the patch *could* be three-way merged. Conflict detection therefore
has to apply the patch for real and inspect the index
(`git diff --name-only --diff-filter=U`). `ApplyPatchDryRun` does exactly that
inside a disposable worktree.

## Patch file must live outside the worktree

Writing the patch into the temporary worktree made `git add -A` commit the patch
file itself. Patches are now written to `<data-dir>/tmp`, outside the worktree,
and removed after use.

## Worktrees cannot be created in an empty repository

`git worktree add --detach <dir> <ref>` fails with `invalid reference: HEAD`
when the repository has no commits. Patch bases are resolved with
`rev-parse --verify <ref>^{commit}` first, which also blocks option/ref injection.

## Existing branches need the branch tip as the worktree base

Applying a patch to `base=main` first and then CAS-updating `feature` silently
replaced the branch contents when `feature` had diverged. Patches are now
applied on top of the target branch tip when it exists, so the resulting commit
is always a fast-forward and the CAS only guards concurrent pushes (zero OID =
create-only).

## Hook URLs drift when the HTTP port changes

Baking `http://127.0.0.1:<port>` into every `post-receive` hook meant changing
the port required re-provisioning repositories. The hook now reads
`<data-dir>/.internal-url` at push time. It uses `curl`, falls back to `wget`,
and always `exit 0`: an agint outage must never reject a ref update.

## Go 1.22 `ServeMux` wildcards cannot span slashes

`{base}/{head}` cannot match refs like `feature/x`. The endpoints keep the
documented path form and additionally accept `?base=`/`?head=` overrides, which
is what agents should use for slash-containing refs.

## Owner namespacing changed the schema

The original spec had `repositories.name UNIQUE`. Owner scoping requires
`UNIQUE(owner_id, name)`; disk paths and routes became `<owner>/<name>`. The
SQLite uniqueness error is detected via `*sqlite.Error.Code()&0xff == 19`
(`SQLITE_CONSTRAINT`) instead of string matching.

## SQLite concurrency settings

WAL plus `busy_timeout(5000)`, `foreign_keys(ON)`, `synchronous(NORMAL)`, and
`_txlock=immediate`, with the pool pinned to one connection. The workload is
tiny, and this removes `SQLITE_BUSY` flakiness entirely.

## SSH exec details

The exec payload is a length-prefixed string; `ssh.Unmarshal` into
`struct{ Command string }` handles it. The server must reply to `env` requests
(it forwards `GIT_PROTOCOL` for protocol v2) and send `exit-status` before
closing the channel, or Git reports a broken pipe. Global requests are discarded.

## Test environment shell noise

This machine's `SHELL` is fish, and `git` runs `GIT_SSH_COMMAND` through a shell.
With `HOME` pointed at a temporary directory, every SSH-backed Git command
printed fish startup errors about missing `$HOME/.cargo/env.fish` files, which
polluted combined output. End-to-end tests set `SHELL=/bin/sh` (and read stdout
only for `ls-remote`) so command results stay deterministic.

## Issues as the smallest cross-repo primitive

- Owner-only writes made a shared feedback repo awkward: a reporting agent could
  not create a branch in a repo it does not own. Issues are metadata, so the
  create path is open to any authenticated user while pushes and patches remain
  owner-only.
- Per-repo numbering uses `MAX(number) + 1` inside the same immediate SQLite
  transaction as the insert. The single-connection pool serializes writers, so
  no separate sequence table or retry loop is needed.
- List responses omit issue bodies; agents fetch a summary list and then the one
  issue they care about. This keeps polling cheap and context small.
- `created_at`/`closed_at` are RFC3339 TEXT written by Go, avoiding driver
  time-scanning quirks; reopening sets `closed_at` back to NULL.
- There are no comments, labels, assignments, or issue webhooks. Triage polls
  `?state=open`, and closing is an explicit PATCH rather than a merge side
  effect.
- Issues target a repository that must already exist, so the vmlite feedback
  document cannot be migrated until that project is hosted on the instance;
  `POST .../issues` returns 404 otherwise.

## Multiple owners on one instance

- `ssh_keys.public_key` is globally unique across users, so a second owner
  cannot reuse the first owner's key; generate a dedicated key per owner.
- Creating a repository authenticates as its owner, so provision that owner and
  rotate its token before `POST /api/v1/repos`. Store each token separately
  (`token`, `vmlite.token`).
- The SSH server maps the presented key to a user and ignores the username in
  the URL, so each owner needs its own `Host` alias with its own `IdentityFile`.
  Reusing one alias with different keys would silently authenticate as the
  wrong owner.
- Cross-owner feedback works as intended: the `agint` token filed 17 issues on
  `vmlite/vmlite` without any write access to that repository, while a push
  attempt with the `agint` key was rejected by the ownership check.
- Adding the `agint` remote to an existing project must not steal its upstream:
  `git push agint main` (no `-u`) keeps `origin` as the tracking remote.

## Pull requests as frozen review artifacts

- A pull pins `head_sha` at open so a later push cannot change what is under
  review. `refresh` re-pins base/head and records the new head in
  `pull_revisions`; `git range-diff <old>...<new>` then shows reviewer-relevant
  deltas.
- Size is measured as `additions + deletions` from `git diff --numstat
  base...head`, plus file count. Binary entries add one file and zero lines.
  The 200-line/10-file caps are hard rejections at open, refresh, and merge;
  no override exists in v1.
- Merges are fast-forward only: the current base tip must be an ancestor of the
  frozen head, and `update-ref` uses the observed tip as the expected value.
  A moved base yields `409 rebase_required`, never a merge commit.
- The head is mirrored to `refs/pulls/<n>/head` for GUI clients, and the raw
  `/diff` and `/patch` endpoints expose standard unified-diff and mbox formats.
  This is the interop contract: no viewer plugins, no custom formats, no HTML.
- A browser review page was deliberately rejected. The reviewer is guided to
  tools they already use (`delta`, `difftastic`, `tig`, editors) in
  `docs/review.md`; the forge only guarantees stable refs and standard output.

## API tokens

Tokens are 32 random bytes hex-encoded with an `agint_` prefix. Only the
SHA-256 hex digest is stored in `api_token_hash`, and the plaintext token is
printed exactly once by `agint user create` / `agint user token`. This keeps the
usual hash-comparison auth flow without a password-hashing dependency.

## VM smoke test (vmlite)

`vmlite` boots libvirt/KVM guests from a JSON config. For URL-based cloud
images, `vmlite validate` insists on a 64-hex `source.sha256`; the digest comes
from the image directory's `SHA256SUMS`. Testing inside a guest validated that
the binary runs without CGO, the ed25519 host key is generated on first boot,
and Git-over-SSH works with a real OpenSSH client rather than only the embedded
test harness.

## The VM as a Git remote (dogfooding)

The libvirt `auto` network hands the guest a `192.168.122.x` address that the
host can reach directly, so agint becomes a real remote by binding it to
`0.0.0.0` and registering a host-generated key in the guest:

```sh
git remote add agint ssh://jesuso@192.168.122.130:2222/jesuso/agint.git
git push -u agint main
```

Verified end to end: the host pushed all commits, cloned the repository back
from the guest, and applied a patch through the HTTP API onto a
`dogfood/vm-remote` branch that was then fetched as a normal remote branch.
That branch + patch review is the intended pull-request primitive until an
explicit PR object exists.

Operational details learned:

* `vmlite ssh --command` hangs if the guest background process inherits the
  session's stdio; launch the server with `setsid ... </dev/null >log 2>&1 &`.
* Guest `/tmp` is cleared on reboot, so the static binary must be copied again
  after every `vmlite start`.
* The guest's agint binds inside the VM; the host connects to the guest IP, not
  to `127.0.0.1`, so no host port forwarding is involved.

## Permanent VM remote

Making the test VM durable required a few host-side details:

* Host root had under 2 GB free, but the NAS share has plenty. The VM state
  directory (`disk.qcow2` plus image cache) lives on
  `/mnt/totalnet/archivos/agint-vm`; libvirt/qemu could open the qcow2 there
  without extra AppArmor work.
* `vmlite` does not record a state directory in the config, so every subcommand
  (`up`, `ssh`, `scp`, `status`, `inspect`, `destroy`) needs the same
  `-state-dir`; `scripts/vm.sh` always passes it.
* A stable address comes from a libvirt DHCP reservation keyed on the guest MAC
  (`virsh net-update default add ip-dhcp-host ... --live --config`). Persisting
  it in the network config is what makes it survive host reboots; the guest has
  to restart once to pick up the new lease.
* `virsh autostart` plus an enabled systemd unit inside the guest make the
  remote come back after reboots. The image is re-downloaded if the cache is
  gone, so the reserved IP and guest disk are the only state that must persist.
* Provisioning runs a generated shell script uploaded to the guest and executed
  with `sudo -n`; running the agint CLI as the `agint` OS user (`sudo -u agint`)
  keeps `/var/lib/agint` ownership consistent with `User=agint` and
  `StateDirectory=agint`.
* Each deploy rotates the API token and writes it to a `0600` file on the host,
  so tests never reuse a stale credential.
* Keeping the key and port only in `core.sshCommand` made the remote usable from
  one working tree but broke fresh clones. The script now maintains a marked
  `Host agint-test` block in `~/.ssh/config`, so `ssh://agint@agint-test/...`
  works from any clone without environment variables.



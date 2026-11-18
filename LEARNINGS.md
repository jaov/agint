# LEARNINGS

Each entry records a problem encountered while building the forge and how it was
resolved.

## SQLite driver vs. installed Go

`modernc.org/sqlite` v1.60.1 (the newest cached copy) declares `go 1.26.0`, which
would force a toolchain download on a machine with Go 1.22. The forge needs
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
and always `exit 0`: a forge outage must never reject a ref update.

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

## API tokens

Tokens are 32 random bytes hex-encoded with a `forge_` prefix. Only the
SHA-256 hex digest is stored in `api_token_hash`, and the plaintext token is
printed exactly once by `forge user create` / `forge user token`. This keeps the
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
host can reach directly, so the forge becomes a real remote by binding it to
`0.0.0.0` and registering a host-generated key in the guest:

```sh
git remote add forge ssh://jesuso@192.168.122.130:2222/jesuso/agint.git
git push -u forge main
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
* The guest's forge binds inside the VM; the host connects to the guest IP, not
  to `127.0.0.1`, so no host port forwarding is involved.


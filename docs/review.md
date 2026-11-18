# Reviewing pull requests without a web UI

agint has no browser UI. A pull request is a frozen commit plus a standard
unified diff, so review works with whatever Git or diff tool you already use.

If you only read this section: fetch `refs/pulls/<n>/head` and compare it with
the base branch. Everything else is tooling.

## Access

You need two things:

- A registered SSH key to fetch refs. Ask the repository owner to register it,
  or use the key you already use for this forge.
- An API token for the raw diff/patch endpoints. Tokens are per user, printed
  once by `agint user token`, and must never be committed or pasted into a pull
  request.

If the forge is not already a remote:

```sh
git remote add agint "ssh://<owner>@<forge-host>/<owner>/<repo>.git"
```

## What a pull request is

- A repo-scoped number (`owner/repo#12`), a title, and a body.
- A **frozen head commit**. Later pushes to the branch do not change the review
  until someone refreshes the pull.
- A base branch and base SHA.
- Additions/deletions/file counts.
- A cap of **200 changed lines** (`additions + deletions`) and **10 files**.
  Larger changes are rejected and must be split.
- Fast-forward-only merge by the repository owner. If the base moved, the merge
  returns `409 rebase_required`; refresh after rebasing.
- No comments or approvals. Use an issue for review discussion.

## Pick your workflow

| You have | Start here |
| --- | --- |
| VS Code / GitLens | fetch the pull ref, compare with the base branch |
| JetBrains | fetch the pull ref, Git → Compare with Branch |
| Neovim | `:Gfetch`, then fugitive/neogit diff |
| Terminal | `tig`, `lazygit`, `delta`, `difftastic` |
| A patch viewer | download the raw diff or mbox patch |
| Need to run tests | review in a separate `git worktree` |

## Fetch the pull

```sh
REMOTE=agint
PR=12
git fetch "$REMOTE" "refs/pulls/$PR/head:refs/remotes/$REMOTE/pr-$PR"
git diff --stat "main...refs/remotes/$REMOTE/pr-$PR"
git log --oneline --reverse "main..refs/remotes/$REMOTE/pr-$PR"
```

The ref is stable for the life of the pull, even if the author deletes the
branch. If the base branch is not `main`, substitute its name.

## Terminal viewers

`delta` understands a plain unified diff:

```sh
API=http://127.0.0.1:8080/api/v1
TOKEN=... # your agint API token
OWNER=alice
REPO=demo

curl -sS -H "Authorization: Bearer $TOKEN" \
  "$API/repos/$OWNER/$REPO/pulls/$PR/diff?u=3" | delta
```

Other useful clients:

```sh
# Navigate commits and files
tig "refs/remotes/$REMOTE/pr-$PR"
lazygit

# Whole-PR diff after fetching
git diff "main...refs/remotes/$REMOTE/pr-$PR"
git diff --word-diff "main...refs/remotes/$REMOTE/pr-$PR"

# Structural diff (if configured as a git difftool)
git difftool --tool=difftastic "main...refs/remotes/$REMOTE/pr-$PR"
```

`git range-diff` is the “what changed since my last review?” tool. Each pinned
head is mirrored to `refs/pulls/{n}/revisions/<sha>` so it stays fetchable even
after a force-push:

```sh
curl -sS -H "Authorization: Bearer $TOKEN" \
  "$API/repos/$OWNER/$REPO/pulls/$PR/revisions"
git fetch "$REMOTE" \
  "refs/pulls/$PR/revisions/*:refs/remotes/$REMOTE/pr-$PR-revisions/*"
git range-diff <old-head>...<new-head>
```

## Editors

- **VS Code / GitLens**: fetch the ref, then compare the PR ref with `main`.
  GitLens shows the full commit and file diff without leaving the editor.
- **JetBrains**: fetch, then **Git → Compare with Branch** (or compare commits).
- **Neovim**: see below; no plugin required for the quick path.
- **Sublime Merge / Fork / GitKraken**: fetch the ref and open the branch; the
  standard diff is what the client already renders.

### Neovim

The fastest read-only review is the raw diff in a buffer:

```sh
curl -sS -H "Authorization: Bearer $TOKEN" \
  "$API/repos/$OWNER/$REPO/pulls/$PR/diff?u=3" > "/tmp/pr-$PR.diff"
nvim -R "/tmp/pr-$PR.diff"
```

Run `:set ft=diff` for highlighting, `/^@@` then `n` to walk hunks, and `:q` to
leave.

For per-file side-by-side review with Vim's built-in diff mode:

```sh
git config --global difftool.nvim.cmd 'nvim -d "$LOCAL" "$REMOTE"'
git fetch "$REMOTE" "refs/pulls/$PR/head:refs/remotes/$REMOTE/pr-$PR"
git difftool --tool=nvim -y "main...refs/remotes/$REMOTE/pr-$PR"
```

`]c` and `[c` jump between changes, `zo`/`zc` fold, and `:qa` closes each file.
If fugitive or neogit is installed, fetch the ref with `:Git fetch ...` and open
it from the status/log view; agint needs no plugin either way.

No agint-specific plugin is needed or provided.

## Raw API artifacts

All endpoints need `Authorization: Bearer <token>`:

| Artifact | Endpoint | Type |
| --- | --- | --- |
| Unified diff | `/pulls/{n}/diff?u=3` | `text/x-diff` |
| Patch series / mbox | `/pulls/{n}/patch` | `application/mbox` |
| Metadata and stats | `/pulls/{n}` | JSON |
| Pinned head history | `/pulls/{n}/revisions` | JSON |

Save a reviewable patch:

```sh
curl -sS -OJ -H "Authorization: Bearer $TOKEN" \
  "$API/repos/$OWNER/$REPO/pulls/$PR/patch"

# Unified diff for git apply
curl -sS -H "Authorization: Bearer $TOKEN" \
  "$API/repos/$OWNER/$REPO/pulls/$PR/diff?u=3" > pr-$PR.diff
git apply --check pr-$PR.diff

# mbox series for git am
git am < "$OWNER-$REPO-pull-$PR.patch"
```

## Review in a worktree

Keeps your working tree and current branch untouched:

```sh
git worktree add "../review-$PR" "refs/remotes/$REMOTE/pr-$PR"
cd "../review-$PR"
go test ./...        # or the project's test command
```

Remove it with `git worktree remove ../review-$PR` when finished.

## Review checklist

- Does the change do one coherent thing?
- Are the 200 lines and 10 files spent on the intended change?
- Are tests included or explicitly unnecessary?
- Do docs or generated files make the diff hard to read? Ask for a split.
- Are binary files necessary? They count as one file but cannot be read in a
  diff.
- Does the PR body reference the issue and state the tests run?
- If the base moved, is the branch rebased rather than merged with unrelated
  changes?

## Pull lifecycle

| Action | Who | Result |
| --- | --- | --- |
| Open | any authenticated user | pins head SHA, computes stats, enforces caps |
| Refresh | author or owner | re-pins base/head, re-checks caps, records a revision |
| Close / reopen | author or owner | state only; the ref remains |
| Merge | repository owner | fast-forward-only, compare-and-swap on the base |

Merged pulls cannot be closed or reopened. Closing a pull does not delete the
head ref or the branch.

## Troubleshooting

- **401**: missing or rotated token. Ask for a new token; do not paste tokens
  into issues or commit them.
- **403 on merge**: only the repository owner can merge.
- **409 rebase_required**: the base branch advanced past the pull head. Rebase
  (or merge the base into the branch), push, then refresh the pull.
- **422 pull_too_large**: over 200 changed lines or 10 files. Split the change.
- **422 no changes**: the branch contains no diff against the base (empty
  commits do not count).
- **404**: wrong owner/repo/number, or the repository is not on this instance.
- **Empty patch**: the pull has no commits between base and head, which should
  not happen for an accepted pull.

## Handoff template for agents

When an agent asks a human to review, include this in the PR body or message:

```text
PR: owner/repo#12
Fetch: git fetch agint refs/pulls/12/head:refs/remotes/agint/pr-12
Diff:  main...refs/remotes/agint/pr-12  (120 lines, 4 files)
Viewer: delta / GitLens / tig
Tests: go test ./... (passed)
Limitations: ...
Review focus: ...
```

That is the whole “guide to water”: a stable ref, a standard diff, and the
viewer the reviewer already trusts.

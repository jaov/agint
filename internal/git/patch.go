package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var zeroOID = strings.Repeat("0", 40)

// ApplyResult describes a patch that was committed.
type ApplyResult struct {
	Base   string
	Branch string
	OldRev string
	NewRev string
	Files  []string
}

// ConflictError reports a patch that did not apply cleanly. Files lists the
// paths left with conflicts; Detail carries git's own explanation.
type ConflictError struct {
	Files  []string
	Detail string
}

func (e *ConflictError) Error() string {
	if len(e.Files) == 0 {
		return "patch does not apply"
	}
	return "patch conflicts in " + strings.Join(e.Files, ", ")
}

// ApplyPatchDryRun tries a patch in a throwaway worktree and discards it.
func (s *Store) ApplyPatchDryRun(ctx context.Context, repoDir, base string, patch []byte) error {
	if len(bytes.TrimSpace(patch)) == 0 {
		return fmt.Errorf("%w: patch body is empty", ErrNoChanges)
	}
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return fmt.Errorf("dry run base: %w", err)
	}
	wt, cleanup, err := s.worktree(ctx, repoDir, baseOID)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := applyInWorktree(ctx, s.root, wt, patch); err != nil {
		return err
	}
	return nil
}

// ApplyPatch applies a unified diff to base inside a temporary worktree, commits
// it, and advances branch with a compare-and-swap so concurrent pushes are never
// clobbered. When branch already exists the patch is applied on top of the branch
// tip (not base), so a stale base can never rewind history.
func (s *Store) ApplyPatch(ctx context.Context, repoDir, base, branch, message, authorName, authorEmail string, patch []byte) (ApplyResult, error) {
	if len(bytes.TrimSpace(patch)) == 0 {
		return ApplyResult{}, fmt.Errorf("%w: patch body is empty", ErrNoChanges)
	}
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("apply base: %w", err)
	}
	if err := checkBranch(ctx, repoDir, branch); err != nil {
		return ApplyResult{}, err
	}
	if message == "" {
		message = "Apply patch via API"
	}
	if authorName == "" {
		authorName = "agint"
	}
	if authorEmail == "" {
		authorEmail = "agint@localhost"
	}

	applyBase := baseOID
	oldRev := zeroOID
	if tip, ok := resolveTip(ctx, repoDir, "refs/heads/"+branch); ok {
		applyBase = tip
		oldRev = tip
	}

	wt, cleanup, err := s.worktree(ctx, repoDir, applyBase)
	if err != nil {
		return ApplyResult{}, err
	}
	defer cleanup()

	if _, err := applyInWorktree(ctx, s.root, wt, patch); err != nil {
		return ApplyResult{}, err
	}

	if _, err := runGit(ctx, wt, "add", "-A"); err != nil {
		return ApplyResult{}, fmt.Errorf("stage patch: %w", err)
	}
	if _, err := runGit(ctx, wt, "diff", "--cached", "--quiet"); err == nil {
		return ApplyResult{}, fmt.Errorf("%w: patch does not change any file", ErrNoChanges)
	} else if code, ok := exitCode(err); !ok || code != 1 {
		return ApplyResult{}, fmt.Errorf("inspect staged patch: %w", err)
	}

	out, err := runGit(ctx, wt, "diff", "--cached", "--name-only")
	if err != nil {
		return ApplyResult{}, fmt.Errorf("list patched files: %w", err)
	}
	files := splitLines(out)

	identity := []string{
		"GIT_AUTHOR_NAME=" + authorName,
		"GIT_AUTHOR_EMAIL=" + authorEmail,
		"GIT_COMMITTER_NAME=" + authorName,
		"GIT_COMMITTER_EMAIL=" + authorEmail,
	}
	if _, err := runGitEnv(ctx, wt, identity, "commit", "--no-verify", "-m", message); err != nil {
		return ApplyResult{}, fmt.Errorf("commit patch: %w", err)
	}
	out, err = runGit(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		return ApplyResult{}, fmt.Errorf("resolve patch commit: %w", err)
	}
	newRev := strings.TrimSpace(string(out))

	if _, err := runGit(ctx, repoDir, "update-ref", "refs/heads/"+branch, newRev, oldRev); err != nil {
		return ApplyResult{}, fmt.Errorf("%w: %v", ErrBranchMoved, err)
	}

	return ApplyResult{
		Base:   applyBase,
		Branch: branch,
		OldRev: oldRev,
		NewRev: newRev,
		Files:  files,
	}, nil
}

// applyInWorktree applies patch in wt. It returns ConflictError for conflicts
// and a wrapped CmdError otherwise. The patch never lives inside the worktree,
// so `git add -A` cannot pick it up.
func applyInWorktree(ctx context.Context, tmpRoot, wt string, patch []byte) ([]byte, error) {
	file, err := os.CreateTemp(tmpRoot, "patch-*.diff")
	if err != nil {
		return nil, fmt.Errorf("create patch file: %w", err)
	}
	name := file.Name()
	defer func() { _ = os.Remove(name) }()

	if _, err := file.Write(patch); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("write patch file: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("chmod patch file: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close patch file: %w", err)
	}

	if _, err := runGit(ctx, wt, "apply", "--3way", name); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		conflicts, cerr := unmergedFiles(ctx, wt)
		if cerr == nil && len(conflicts) > 0 {
			return nil, &ConflictError{Files: conflicts, Detail: err.Error()}
		}
		return nil, fmt.Errorf("apply patch: %w", err)
	}
	if conflicts, cerr := unmergedFiles(ctx, wt); cerr == nil && len(conflicts) > 0 {
		return nil, &ConflictError{Files: conflicts}
	}
	return nil, nil
}

func unmergedFiles(ctx context.Context, wt string) ([]string, error) {
	out, err := runGit(ctx, wt, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, fmt.Errorf("list conflicts: %w", err)
	}
	return splitLines(out), nil
}

// worktree creates a detached worktree at ref and returns a cleanup function
// that always removes it.
func (s *Store) worktree(ctx context.Context, repoDir, ref string) (string, func(), error) {
	dir, err := os.MkdirTemp(filepath.Join(s.root, "tmp"), "wt-")
	if err != nil {
		return "", nil, fmt.Errorf("create worktree dir: %w", err)
	}
	cleanup := func() {
		if _, err := runGit(context.Background(), repoDir, "worktree", "remove", "--force", dir); err != nil {
			_ = os.RemoveAll(dir)
			_, _ = runGit(context.Background(), repoDir, "worktree", "prune")
		}
	}
	if _, err := runGit(ctx, repoDir, "worktree", "add", "--detach", dir, ref); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("create worktree at %s: %w", ref, err)
	}
	return dir, cleanup, nil
}

func splitLines(out []byte) []string {
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

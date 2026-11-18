package git

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// DiffStats is the churn between two revisions. Binary entries count as a file
// with zero added/deleted lines.
type DiffStats struct {
	Additions int
	Deletions int
	Files     int
}

// DiffStats computes additions, deletions, and file count for base...head.
func (s *Store) DiffStats(ctx context.Context, repoDir, base, head string) (DiffStats, error) {
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff stats base: %w", err)
	}
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff stats head: %w", err)
	}
	out, err := runGit(ctx, repoDir, "diff", "--numstat", baseOID+"..."+headOID)
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff --numstat %s...%s: %w", base, head, err)
	}

	var stats DiffStats
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			return DiffStats{}, fmt.Errorf("parse numstat line %q", line)
		}
		stats.Files++
		if fields[0] != "-" {
			added, err := strconv.Atoi(fields[0])
			if err != nil {
				return DiffStats{}, fmt.Errorf("parse numstat additions %q: %w", fields[0], err)
			}
			stats.Additions += added
		}
		if fields[1] != "-" {
			deleted, err := strconv.Atoi(fields[1])
			if err != nil {
				return DiffStats{}, fmt.Errorf("parse numstat deletions %q: %w", fields[1], err)
			}
			stats.Deletions += deleted
		}
	}
	return stats, nil
}

// BranchCommit resolves a local branch under refs/heads to its commit.
func (s *Store) BranchCommit(ctx context.Context, repoDir, branch string) (string, error) {
	if err := checkBranch(ctx, repoDir, branch); err != nil {
		return "", err
	}
	out, err := runGit(ctx, repoDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: branch %q does not exist", ErrInvalidRef, branch)
	}
	oid := strings.TrimSpace(string(out))
	if oid == "" {
		return "", fmt.Errorf("%w: branch %q does not exist", ErrInvalidRef, branch)
	}
	return oid, nil
}

// IsAncestor reports whether ancestor is reachable from descendant.
func (s *Store) IsAncestor(ctx context.Context, repoDir, ancestor, descendant string) (bool, error) {
	ancestorOID, err := resolveCommit(ctx, repoDir, ancestor)
	if err != nil {
		return false, fmt.Errorf("ancestor: %w", err)
	}
	descendantOID, err := resolveCommit(ctx, repoDir, descendant)
	if err != nil {
		return false, fmt.Errorf("descendant: %w", err)
	}
	if _, err := runGit(ctx, repoDir, "merge-base", "--is-ancestor", ancestorOID, descendantOID); err != nil {
		if code, ok := exitCode(err); ok && code == 1 {
			return false, nil
		}
		return false, fmt.Errorf("merge-base --is-ancestor: %w", err)
	}
	return true, nil
}

// CommitExists reports whether sha names a commit object in the repository.
func (s *Store) CommitExists(ctx context.Context, repoDir, sha string) (bool, error) {
	if !ValidRef(sha) {
		return false, fmt.Errorf("%w: %q", ErrInvalidRef, sha)
	}
	out, err := runGit(ctx, repoDir, "rev-parse", "--verify", "--quiet", sha+"^{commit}")
	if err != nil {
		if code, ok := exitCode(err); ok && code == 1 {
			return false, nil
		}
		return false, fmt.Errorf("rev-parse %s: %w", sha, err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// FastForward advances branch to newSHA only if it still points at expected.
func (s *Store) FastForward(ctx context.Context, repoDir, branch, newSHA, expected string) error {
	if err := checkBranch(ctx, repoDir, branch); err != nil {
		return err
	}
	if _, err := resolveCommit(ctx, repoDir, newSHA); err != nil {
		return fmt.Errorf("fast-forward head: %w", err)
	}
	if _, err := resolveCommit(ctx, repoDir, expected); err != nil {
		return fmt.Errorf("fast-forward expected: %w", err)
	}
	if _, err := runGit(ctx, repoDir, "update-ref", "refs/heads/"+branch, newSHA, expected); err != nil {
		return fmt.Errorf("%w: %v", ErrBranchMoved, err)
	}
	return nil
}

// WriteRef points ref at sha. It is used for the stable refs/pulls/N/head refs.
func (s *Store) WriteRef(ctx context.Context, repoDir, ref, sha string) error {
	if !strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") || strings.HasPrefix(ref, "refs/heads/") {
		return fmt.Errorf("%w: ref %q", ErrInvalidRef, ref)
	}
	if _, err := runGit(ctx, repoDir, "check-ref-format", ref); err != nil {
		return fmt.Errorf("%w: ref %q", ErrInvalidRef, ref)
	}
	if _, err := resolveCommit(ctx, repoDir, sha); err != nil {
		return fmt.Errorf("write ref %s: %w", ref, err)
	}
	if _, err := runGit(ctx, repoDir, "update-ref", ref, sha); err != nil {
		return fmt.Errorf("write ref %s: %w", ref, err)
	}
	return nil
}

// FormatPatch returns a format-patch/mbox series for base..head.
func (s *Store) FormatPatch(ctx context.Context, repoDir, base, head string) ([]byte, error) {
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return nil, fmt.Errorf("format-patch base: %w", err)
	}
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return nil, fmt.Errorf("format-patch head: %w", err)
	}
	out, err := runGit(ctx, repoDir, "format-patch", "--stdout", "--binary", "--no-signature", baseOID+".."+headOID)
	if err != nil {
		return nil, fmt.Errorf("format-patch %s..%s: %w", base, head, err)
	}
	return out, nil
}

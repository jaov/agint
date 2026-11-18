package git

import (
	"context"
	"fmt"
)

// Stat returns the output of git diff --stat base..head.
func (s *Store) Stat(ctx context.Context, repoDir, base, head string) ([]byte, error) {
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return nil, fmt.Errorf("stat base: %w", err)
	}
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return nil, fmt.Errorf("stat head: %w", err)
	}
	out, err := runGit(ctx, repoDir, "diff", "--stat", baseOID+".."+headOID)
	if err != nil {
		return nil, fmt.Errorf("diff --stat %s..%s: %w", base, head, err)
	}
	return out, nil
}

// UnifiedDiff returns git diff -U<contextLines> base..head, capped to a sane
// context range for LLM consumption.
func (s *Store) UnifiedDiff(ctx context.Context, repoDir, base, head string, contextLines int) ([]byte, error) {
	if contextLines < 0 {
		contextLines = 0
	}
	if contextLines > 25 {
		contextLines = 25
	}
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return nil, fmt.Errorf("diff base: %w", err)
	}
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return nil, fmt.Errorf("diff head: %w", err)
	}
	out, err := runGit(ctx, repoDir, "diff", fmt.Sprintf("-U%d", contextLines), baseOID+".."+headOID)
	if err != nil {
		return nil, fmt.Errorf("diff %s..%s: %w", base, head, err)
	}
	return out, nil
}

// ChangedFiles lists paths that differ between base and head.
func (s *Store) ChangedFiles(ctx context.Context, repoDir, base, head string) ([]string, error) {
	baseOID, err := resolveCommit(ctx, repoDir, base)
	if err != nil {
		return nil, fmt.Errorf("changed files base: %w", err)
	}
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return nil, fmt.Errorf("changed files head: %w", err)
	}
	out, err := runGit(ctx, repoDir, "diff", "--name-only", baseOID+".."+headOID)
	if err != nil {
		return nil, fmt.Errorf("diff --name-only %s..%s: %w", base, head, err)
	}
	return splitLines(out), nil
}

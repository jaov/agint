// Package git wraps the git CLI. It knows how to provision bare repositories,
// produce context-sized diffs, and apply patches inside throwaway worktrees. It
// never passes user input through a shell.
package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Sentinel errors mapped to HTTP status codes by the API layer.
var (
	ErrInvalidName = errors.New("invalid name")
	ErrInvalidRef  = errors.New("invalid ref")
	ErrExists      = errors.New("already exists")
	ErrNoChanges   = errors.New("patch produced no changes")
	ErrBranchMoved = errors.New("branch moved concurrently")
)

// Names and refs are restricted to characters that git accepts and that cannot
// escape a path or look like an option.
var (
	nameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,99}$`)
	refRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/~^-]{0,254}$`)
)

// ValidName reports whether s is a safe owner or repository name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// ValidRef reports whether s looks like a branch, tag, or revision.
func ValidRef(s string) bool {
	if !refRE.MatchString(s) {
		return false
	}
	if strings.Contains(s, "..") || strings.Contains(s, "@{") {
		return false
	}
	if strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".lock") {
		return false
	}
	return true
}

// Store is the on-disk layout for bare repositories and scratch worktrees.
type Store struct {
	root            string
	internalURLFile string
}

// NewStore creates the data directories under root and returns their layout.
func NewStore(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir %q: %w", root, err)
	}
	for _, dir := range []string{"repos", "tmp"} {
		if err := os.MkdirAll(filepath.Join(abs, dir), 0o750); err != nil {
			return nil, fmt.Errorf("create data dir %q: %w", dir, err)
		}
	}
	return &Store{
		root:            abs,
		internalURLFile: filepath.Join(abs, ".internal-url"),
	}, nil
}

// Root is the absolute data directory.
func (s *Store) Root() string { return s.root }

// RepoDir is the bare repository path for owner/name.
func (s *Store) RepoDir(owner, name string) string {
	return filepath.Join(s.root, "repos", owner, name+".git")
}

// WriteInternalURL records where push hooks should post. The hook reads this
// file at push time, so restarting on a different HTTP port needs no repo
// re-provisioning.
func (s *Store) WriteInternalURL(rawURL string) error {
	rawURL = strings.TrimRight(rawURL, "/")
	if err := writeFileAtomic(s.internalURLFile, []byte(rawURL+"\n"), 0o644); err != nil {
		return fmt.Errorf("write internal url file: %w", err)
	}
	return nil
}

// InitBare creates a bare repository and installs its post-receive hook.
func (s *Store) InitBare(ctx context.Context, owner, name, defaultBranch string) (string, error) {
	if !ValidName(owner) || !ValidName(name) {
		return "", fmt.Errorf("%w: repository %q", ErrInvalidName, owner+"/"+name)
	}
	if !ValidRef(defaultBranch) {
		return "", fmt.Errorf("%w: default branch %q", ErrInvalidRef, defaultBranch)
	}
	dir := s.RepoDir(owner, name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return "", fmt.Errorf("create repository parent: %w", err)
	}
	// Claim the directory exclusively so two concurrent creates cannot race
	// into the same path. git init accepts an existing empty directory.
	if err := os.Mkdir(dir, 0o750); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("repository %s/%s already exists on disk: %w", owner, name, ErrExists)
		}
		return "", fmt.Errorf("create repository dir %s: %w", dir, err)
	}
	if _, err := runGit(ctx, "", "init", "--bare", "--initial-branch="+defaultBranch, dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("init bare repository %s/%s: %w", owner, name, err)
	}
	if err := s.installPostReceive(dir, owner+"/"+name); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create directory for %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

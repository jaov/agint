package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// The server must not inherit a developer's global git configuration.
var baseEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GIT_CONFIG_GLOBAL=" + os.DevNull,
	"GIT_CONFIG_SYSTEM=" + os.DevNull,
	"LC_ALL=C",
}

// CmdError carries the command line and stderr of a failed git invocation.
type CmdError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	detail := e.Stderr
	if detail == "" {
		detail = e.Err.Error()
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.Args, " "), detail)
}

func (e *CmdError) Unwrap() error { return e.Err }

// runGit runs git in dir and returns stdout. stderr is captured for errors.
func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return runGitEnv(ctx, dir, nil, args...)
}

func runGitEnv(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = append(append(os.Environ(), baseEnv...), extraEnv...)

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return stdout.Bytes(), fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
		}
		return stdout.Bytes(), &CmdError{
			Args:   append([]string(nil), args...),
			Stderr: strings.TrimSpace(stderr.String()),
			Err:    err,
		}
	}
	return stdout.Bytes(), nil
}

func exitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	var cmdErr *CmdError
	if errors.As(err, &cmdErr) {
		return exitCode(cmdErr.Err)
	}
	return 0, false
}

// resolveCommit validates a ref and returns the commit object it names.
func resolveCommit(ctx context.Context, dir, ref string) (string, error) {
	if !ValidRef(ref) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	out, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: %q does not resolve to a commit", ErrInvalidRef, ref)
	}
	oid := strings.TrimSpace(string(out))
	if oid == "" {
		return "", fmt.Errorf("%w: %q does not resolve to a commit", ErrInvalidRef, ref)
	}
	return oid, nil
}

// resolveTip returns the commit currently at ref, or ok=false if it is absent.
func resolveTip(ctx context.Context, dir, ref string) (oid string, ok bool) {
	out, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return "", false
	}
	oid = strings.TrimSpace(string(out))
	return oid, oid != ""
}

// checkBranch rejects branch names git would refuse or that could become
// another kind of ref.
func checkBranch(ctx context.Context, dir, branch string) error {
	if !ValidRef(branch) {
		return fmt.Errorf("%w: branch %q", ErrInvalidRef, branch)
	}
	if _, err := runGit(ctx, dir, "check-ref-format", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("%w: branch %q", ErrInvalidRef, branch)
	}
	return nil
}

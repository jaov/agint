package ssh

import (
	"fmt"
	"strings"

	"agint/internal/git"
)

// parseGitCommand accepts exactly "git-receive-pack <path>" or
// "git-upload-pack <path>" where path is /owner/name.git. Everything else is
// rejected before a process is spawned.
func parseGitCommand(raw string) (prog, owner, name string, err error) {
	raw = strings.TrimSpace(raw)
	prog, rest, ok := strings.Cut(raw, " ")
	if !ok {
		return "", "", "", fmt.Errorf("unsupported command")
	}
	switch prog {
	case "git-receive-pack", "git-upload-pack":
	default:
		return "", "", "", fmt.Errorf("unsupported command %q", prog)
	}

	path := strings.TrimSpace(rest)
	if len(path) >= 2 {
		first, last := path[0], path[len(path)-1]
		if (first == '\'' && last == '\'') || (first == '"' && last == '"') {
			path = path[1 : len(path)-1]
		}
	}
	path = strings.TrimPrefix(path, "/")
	path = strings.TrimSuffix(path, "/")
	if !strings.HasSuffix(path, ".git") {
		return "", "", "", fmt.Errorf("invalid repository path %q", path)
	}
	path = strings.TrimSuffix(path, ".git")

	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		return "", "", "", fmt.Errorf("invalid repository path %q", path)
	}
	owner, name = parts[0], parts[1]
	if !git.ValidName(owner) || !git.ValidName(name) {
		return "", "", "", fmt.Errorf("invalid repository path %q", path)
	}
	return prog, owner, name, nil
}

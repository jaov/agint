package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The hook reads the internal URL at push time and never fails the push: a
// agint outage must not cost an agent its ref update.
const hookTemplate = `#!/bin/sh
# Installed by agint. Relays push events to the internal API.
url_file={{URL_FILE}}
repo={{REPO}}
[ -r "$url_file" ] || exit 0
url=$(cat "$url_file")
[ -n "$url" ] || exit 0
endpoint="$url/internal/hooks/post-receive"
while read -r oldrev newrev refname; do
	payload=$(printf '{"repo":"%s","oldrev":"%s","newrev":"%s","refname":"%s"}' "$repo" "$oldrev" "$newrev" "$refname")
	if command -v curl >/dev/null 2>&1; then
		curl -fsS -m 5 -H 'Content-Type: application/json' --data-binary "$payload" "$endpoint" >/dev/null 2>&1 || true
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O /dev/null -T 5 --header='Content-Type: application/json' --post-data="$payload" "$endpoint" 2>/dev/null || true
	fi
done
exit 0
`

func (s *Store) installPostReceive(repoDir, repo string) error {
	script := strings.NewReplacer(
		"{{URL_FILE}}", shellQuote(s.internalURLFile),
		"{{REPO}}", shellQuote(repo),
	).Replace(hookTemplate)

	path := filepath.Join(repoDir, "hooks", "post-receive")
	if err := writeFileAtomic(path, []byte(script), 0o755); err != nil {
		return fmt.Errorf("install post-receive hook: %w", err)
	}
	if info, err := os.Stat(path); err != nil {
		return fmt.Errorf("stat post-receive hook: %w", err)
	} else if info.Mode().Perm()&0o100 == 0 {
		return fmt.Errorf("post-receive hook %s is not executable", path)
	}
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

package ssh

import "testing"

func TestParseGitCommand(t *testing.T) {
	valid := []struct {
		raw         string
		prog        string
		owner, name string
	}{
		{"git-upload-pack '/alice/demo.git'", "git-upload-pack", "alice", "demo"},
		{`git-receive-pack "/alice/demo.git"`, "git-receive-pack", "alice", "demo"},
		{"git-upload-pack alice/demo.git", "git-upload-pack", "alice", "demo"},
		{"  git-upload-pack '/alice/demo.git/'  ", "git-upload-pack", "alice", "demo"},
		{"git-upload-pack '/agent_1/repo-2.git'", "git-upload-pack", "agent_1", "repo-2"},
	}
	for _, test := range valid {
		prog, owner, name, err := parseGitCommand(test.raw)
		if err != nil {
			t.Errorf("parseGitCommand(%q) error: %v", test.raw, err)
			continue
		}
		if prog != test.prog || owner != test.owner || name != test.name {
			t.Errorf("parseGitCommand(%q) = %s %s/%s", test.raw, prog, owner, name)
		}
	}

	invalid := []string{
		"",
		"sh",
		"sh -c 'rm -rf /'",
		"git-upload-archive '/alice/demo.git'",
		"git-upload-pack",
		"git-upload-pack '/alice/demo'",
		"git-upload-pack '/alice/demo.git' extra",
		"git-upload-pack '/'",
		"git-upload-pack '/demo.git'",
		"git-upload-pack '/alice/demo/extra.git'",
		"git-upload-pack '/../demo.git'",
		"git-upload-pack '/alice/../../etc/passwd.git'",
		"git-upload-pack '/alice/.git'",
		"git-upload-pack 'alice/-demo.git'",
	}
	for _, raw := range invalid {
		if _, _, _, err := parseGitCommand(raw); err == nil {
			t.Errorf("parseGitCommand(%q) unexpectedly succeeded", raw)
		}
	}
}

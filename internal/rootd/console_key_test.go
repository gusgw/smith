package rootd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Revoking the grant of Claude Code's login deletes the login, whichever
// way it was made, and without the grant none survives a start. A Console
// login made with "Create an API key" is kept by Claude Code 2.1.352 as
// primaryApiKey in its .claude.json, and in the copies of that file that it
// makes in backups/ (TestAConsoleKeyIsKept in cmd/supervisor makes one with
// the real program), and not in the two places where the other logins lie.
func TestARevokeDeletesAConsoleLoginsKey(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	_, release := claudeRelease(t, "#!/bin/sh\nsleep 60\n")
	r.s.ClaudeCode = &release
	r.do(t, Request{Op: "new", Agent: "cc", Folder: r.folder, Program: &Program{Kind: ClaudeCode}})
	installClaude(t, r, release, "#!/bin/sh\nsleep 60\n")
	if resp := r.do(t, Request{Op: "start", Agent: "cc"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	const key = "sk-ant-api03-made-up-key"
	state := filepath.Join(r.s.agentDir("cc"), "claude")
	logIn := func() {
		os.MkdirAll(filepath.Join(state, "backups"), 0o700)
		os.WriteFile(filepath.Join(state, ".credentials.json"), []byte("{}"), 0o600)
		for _, f := range []string{".claude.json", "backups/.claude.json.backup.1798189572927"} {
			if err := os.WriteFile(filepath.Join(state, f), []byte(`{"numStartups": 3, "primaryApiKey": "`+key+`", "projects": {"/x": {"a<b": [1, 2.5, true]}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	left := func() (out []string) {
		filepath.WalkDir(state, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if b, _ := os.ReadFile(p); strings.Contains(string(b), key) {
					rel, _ := filepath.Rel(state, p)
					out = append(out, rel)
				}
			}
			return nil
		})
		return out
	}
	logIn()
	resp := r.do(t, Request{Op: "revoke", Agent: "cc", Kind: "claude-login", Value: "true"})
	if !resp.OK || !resp.Changed {
		t.Fatalf("revoking it: %+v", resp)
	}
	if l := left(); len(l) != 0 {
		t.Errorf("the owner was told %q, and the login's key is still in %q", resp.Warnings, l)
	}
	// What else Claude Code had noted is as it was.
	notes := func() string { b, _ := os.ReadFile(filepath.Join(state, ".claude.json")); return string(b) }
	var kept map[string]any
	if err := json.Unmarshal([]byte(notes()), &kept); err != nil || len(kept) != 2 || kept["numStartups"] != 3.0 ||
		!strings.Contains(notes(), "2.5") || kept["projects"].(map[string]any)["/x"].(map[string]any)["a<b"] == nil {
		t.Errorf("after the revoke its notes are %s (%v)", notes(), err)
	}
	logIn()
	r.do(t, Request{Op: "stop", Agent: "cc"})
	if resp := r.do(t, Request{Op: "start", Agent: "cc"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if l := left(); len(l) != 0 {
		t.Errorf("without the grant, the login's key survived a start, in %q", l)
	}

	// Something in the box puts a link, a pipe, or what is no JSON in the
	// notes' place. Nothing is read or written through it, nothing waits on
	// it, and none is left.
	victim := filepath.Join(t.TempDir(), "victim")
	path := filepath.Join(state, ".claude.json")
	for what, put := range map[string]func() error{
		"a link": func() error { return os.Symlink(victim, path) },
		"a link to a pipe": func() error {
			return errors.Join(syscall.Mkfifo(victim+".pipe", 0o600), os.Symlink(victim+".pipe", path))
		},
		"a pipe":  func() error { return syscall.Mkfifo(path, 0o600) },
		"no JSON": func() error { return os.WriteFile(path, []byte(`{"primaryApiKey": "`+key), 0o600) },
	} {
		os.WriteFile(victim, []byte(`{"primaryApiKey": "the owner's own"}`), 0o600)
		os.Remove(path)
		if err := put(); err != nil {
			t.Fatal(err)
		}
		if err := r.s.forgetClaudeLogin("cc"); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s was left in the place of the notes", what)
		}
		if b, _ := os.ReadFile(victim); string(b) != `{"primaryApiKey": "the owner's own"}` {
			t.Errorf("%s: a file outside was changed to %q", what, b)
		}
	}
}

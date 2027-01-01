package creds

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"smith/internal/box"
)

// The grant of Claude Code's login is missing until the agent's Claude
// Code holds a login, and ok once it does: the file it keeps a login in,
// with something in it, or the folder of the other kind of sign-in. The
// check looks only at whether the login is there. It opens nothing, so
// that what the box puts in the login's place cannot hold it up, and it
// never shows the login.
func TestClaudeCodesLoginIsCheckedWithoutBeingOpened(t *testing.T) {
	dir := t.TempDir()
	e := Env{Home: t.TempDir(), ClaudeDir: dir}
	const login = "made-up-login-0f3e"
	check := func(want, detail string) {
		t.Helper()
		s := Check("claude-login", "true", e)
		if s.State != want || !strings.Contains(s.Detail, detail) || strings.Contains(s.Line(), login) {
			t.Errorf("got %q %q, want %q with %q", s.State, s.Detail, want, detail)
		}
	}
	file := filepath.Join(dir, filepath.Base(box.ClaudeLogin))
	check(Missing, "no login yet: attach a terminal to the agent and log in to Claude Code there")
	// An empty file is no login, nor is a folder, a link or a named pipe
	// in the file's place: none of them is opened.
	os.WriteFile(file, nil, 0o600)
	check(Missing, "no login yet")
	os.Remove(file)
	os.Mkdir(file, 0o700)
	check(Missing, "no login yet")
	os.Remove(file)
	target := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(target, []byte(login), 0o600)
	os.Symlink(target, file)
	check(Missing, "no login yet")
	os.Remove(file)
	// A named pipe would hold up whoever opened it.
	if err := unix.Mkfifo(file, 0o600); err == nil {
		check(Missing, "no login yet")
		os.Remove(file)
	}
	os.WriteFile(file, []byte(login), 0o600)
	check(OK, "logged in, with a login of its own, kept in its record (never shown)")
	os.Remove(file)
	// The other kind of sign-in keeps its tokens in a folder.
	os.MkdirAll(filepath.Join(dir, filepath.Base(box.ClaudeProfiles), "credentials"), 0o700)
	check(OK, "logged in")
	// An asker that cannot look says what the grant is, and no more.
	e.ClaudeDir = ""
	check(OK, "a login of its own, made in its box and kept in its record")
}

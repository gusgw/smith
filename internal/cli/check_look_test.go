package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/rootd"
)

// An option written with its value, --folder=PATH, is an ordinary way to
// write it, and worked in the release before. A value that has the letters
// "dry" in it is no near miss of the option that only looks.
func TestCheckAnOptionWhoseValueHasDryInIt(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, "")
	folder := filepath.Join(w.home, "laundry")
	os.MkdirAll(folder, 0o755)
	for _, args := range [][]string{
		{"new", "sleeper", "--folder=" + folder, "--program", "/usr/bin/sleep", "--", "60"},
		{"new", "sundries", "--folder=/usr/share", "--program=/usr/bin/sleep", "--", "60"},
		{"new", "audrey", "--folder=/usr/share", "--account=@audrey:example.org", lookOption},
	} {
		if code, out := w.run("", args...); code != 0 {
			t.Errorf("%q: exit status %d\n%s", args, code, out)
		}
	}
}

// A profile that leaves out two grants of folders, one inside the other, has
// both taken from a running agent at once. The look says so too, and does
// not warn that the outer one must wait.
func TestCheckALookAtAProfileThatTakesTwoFoldersAway(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, "")
	outer := filepath.Join(w.home, "outer")
	os.MkdirAll(filepath.Join(outer, "inner"), 0o755)
	w.root(rootd.Request{Op: "grant", Agent: "alice", Kind: "bind", Value: filepath.Join(outer, "inner") + ":ro"})
	w.root(rootd.Request{Op: "grant", Agent: "alice", Kind: "bind", Value: outer})
	w.root(rootd.Request{Op: "start", Agent: "alice"})
	const warns = "could not be changed"
	_, look := w.run("", "profile", "alice", "--replace", lookOption)
	code, out := w.run("", "profile", "alice", "--replace")
	if code != 0 {
		t.Fatal(out)
	}
	if strings.Contains(look, warns) != strings.Contains(out, warns) {
		t.Errorf("the look said:\n%s\nand the command:\n%s", look, out)
	}
}

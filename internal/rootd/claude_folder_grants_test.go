package rootd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/internal/name"
)

// inRoot follows the links in a path below a box's root folder, as
// systemd-nspawn does for the place where it mounts something (chase with
// CHASE_PREFIX_ROOT in mount_bind, src/nspawn/nspawn-mount.c): a link to a
// whole path leads to that path below the root folder.
func inRoot(root, path string) string {
	at, rest := "/", strings.Split(strings.Trim(path, "/"), "/")
	for links := 0; len(rest) > 0 && links < 40; {
		next := filepath.Join(at, rest[0])
		to, err := os.Readlink(filepath.Join(root, next))
		if err != nil {
			at, rest = next, rest[1:]
			continue
		}
		links++
		if !filepath.IsAbs(to) {
			to = filepath.Join(at, to)
		}
		at, rest = "/", append(strings.Split(strings.Trim(to, "/"), "/"), rest[1:]...)
	}
	return at
}

// mountOrder is the order in which systemd-nspawn makes a box's mounts: not
// the order they are given in, but that of their places, part by part, as
// they were named and before any link is followed (custom_mount_compare and
// custom_mount_prepare_all in the same file).
func mountOrder(binds []box.Bind) []box.Bind {
	target := func(b box.Bind) string {
		if b.Target != "" {
			return b.Target
		}
		return b.Source
	}
	out := slices.Clone(binds)
	for i := range out {
		out[i].Target = target(out[i])
	}
	slices.SortStableFunc(out, func(a, b box.Bind) int {
		return slices.Compare(strings.Split(a.Target, "/"), strings.Split(b.Target, "/"))
	})
	return out
}

// A folder granted to a Claude Code agent is in its box, wherever it lies:
// here a folder of skills inside the owner's own ~/.claude, which an owner
// may well share with the agent. In the box ~/.claude is a link to the
// agent's own folder of Claude Code. A mount that is made after another,
// at a place above it, covers it, so the folder granted must be made after
// the agent's own.
func TestAFolderGrantedInsideTheOwnersClaudeFolderIsSeen(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	_, release := claudeRelease(t, "#!/bin/sh\nsleep 60\n")
	r.s.ClaudeCode = &release
	r.do(t, Request{Op: "new", Agent: "cc", Folder: r.folder, Program: &Program{Kind: ClaudeCode}})
	installClaude(t, r, release, "#!/bin/sh\nsleep 60\n")
	a, _ := r.s.readAgent("cc")
	o, err := r.s.owner(*a)
	if err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(o.Home, ".claude", "skills")
	os.MkdirAll(skills, 0o700)
	if resp := r.do(t, Request{Op: "grant", Agent: "cc", Kind: "bind", Value: skills + ":ro"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	resp := r.do(t, Request{Op: "start", Agent: "cc"})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	spec := r.e.running[name.Machine("cc")]
	seen, coveredBy := false, ""
	for _, b := range mountOrder(spec.Binds) {
		place := inRoot(spec.Root, b.Target)
		switch {
		case b.Source == skills:
			seen, coveredBy = true, ""
		case seen && within(place, inRoot(spec.Root, skills)):
			coveredBy = b.Source + " at " + place
		}
	}
	if !seen {
		t.Fatalf("the box is not given the folder at all: %+v", spec.Binds)
	}
	if coveredBy != "" {
		t.Errorf("the box is given %s at %s, and then covers it with %s; the owner was told nothing: %q",
			skills, inRoot(spec.Root, skills), coveredBy, resp.Warnings)
	}

	// What is hidden inside such a folder is covered where the folder lies,
	// and so after it.
	secret := filepath.Join(skills, "private.md")
	os.WriteFile(secret, []byte("hidden"), 0o600)
	r.do(t, Request{Op: "stop", Agent: "cc"})
	if resp := r.do(t, Request{Op: "grant", Agent: "cc", Kind: "hide", Value: secret}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "start", Agent: "cc"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if spec := r.e.running[name.Machine("cc")]; !slices.Equal(spec.Hidden, []string{box.Claude + "/skills/private.md"}) {
		t.Errorf("covered in the box: %v", spec.Hidden)
	}
	// The whole folder cannot be granted: the agent has its own there.
	if resp := r.do(t, Request{Op: "grant", Agent: "cc", Kind: "bind", Value: filepath.Dir(skills)}); resp.OK || !strings.Contains(resp.Error, "has a folder of its own for Claude Code") {
		t.Errorf("a grant of the whole of ~/.claude: %+v", resp)
	}
	// An agent that runs another program has no such folder, and is given
	// the path as it is.
	r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"60"}}})
	r.do(t, Request{Op: "grant", Agent: "job", Kind: "bind", Value: skills + ":ro"})
	if resp := r.do(t, Request{Op: "start", Agent: "job"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if spec := r.e.running[name.Machine("job")]; !slices.ContainsFunc(spec.Binds, func(b box.Bind) bool { return b.Source == skills && b.Target == skills }) {
		t.Errorf("another program's box is given %+v", spec.Binds)
	}
}

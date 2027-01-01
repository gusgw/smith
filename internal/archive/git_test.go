package archive

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What git writes down with a whole path in it is written anew when a
// project is unpacked, for where the project now lies. A path that leads
// out of the project is noted when the archive is made; so is one that is
// relative and climbs out. Every other file arrives as it was, whatever is
// written in it.
func TestGitsWholePathsFollowTheProject(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	const folder = "/home/old/helper"
	files := map[string]string{
		// A second working tree in the project, and its record.
		"review/.git":                         "gitdir: " + folder + "/app/.git/worktrees/review\n",
		"app/.git/worktrees/review/gitdir":    folder + "/review/.git\n",
		"app/.git/worktrees/review/commondir": "../..\n",
		// A clone that borrows from two others, one of them outside.
		"copy/.git/objects/info/alternates": folder + "/lib/.git/objects\n# a note\n/srv/shared/objects\n",
		// A working tree whose repository lies elsewhere.
		"site/.git": "gitdir: /home/old/main-site/.git/worktrees/site\n",
		// A submodule, by relative paths, which are left as they are.
		"app/sub/.git": "gitdir: ../.git/modules/sub\n",
		"climbs/.git":  "gitdir: ../../other/.git/worktrees/climbs\n",
		// No record of git's, though each has such a name or such words.
		"gitdir":          folder + "/review/.git\n",
		"docs/alternates": folder + "/lib/.git/objects\n",
		"notes/worktrees": "gitdir: " + folder + "\n",
		"odd/.git":        "nothing that git wrote: " + folder + "\n",
		"app/.git/config": "[core]\n\tx = " + folder + "\n",
	}
	for name, text := range files {
		put(t, filepath.Join(src, name), text, 0o644)
	}
	data, end := write(t, func(a *Writer) {
		if err := a.Tree(PartProject, src, Tree{Project: folder}); err != nil {
			t.Fatal(err)
		}
	})
	var notes []string
	for _, n := range end.Notes {
		notes = append(notes, n.Path+": "+strings.TrimPrefix(n.Why, NoteOutside))
	}
	want := []string{
		"climbs/.git: /home/old/other/.git/worktrees/climbs",
		"copy/.git/objects/info/alternates: /srv/shared/objects",
		"site/.git: /home/old/main-site/.git/worktrees/site",
	}
	if !slices.Equal(notes, want) {
		t.Errorf("noted as needing what lies outside:\n%s\nwant\n%s", strings.Join(notes, "\n"), strings.Join(want, "\n"))
	}
	moved := func(p string) string {
		if rest, ok := strings.CutPrefix(p, folder); ok {
			return "/srv/agents/new place" + rest
		}
		return p
	}
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst, Moved: moved}); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		switch name {
		case "review/.git", "app/.git/worktrees/review/gitdir", "copy/.git/objects/info/alternates":
			text = strings.ReplaceAll(text, folder, "/srv/agents/new place")
		}
		if b, _ := os.ReadFile(filepath.Join(dst, name)); string(b) != text {
			t.Errorf("%s arrived as %q, want %q", name, b, text)
		}
	}
}

// The agent's folder is opened by its real path, and a link anywhere in
// that path is refused: it was put there since the path was found.
func TestAProjectIsNotOpenedThroughALink(t *testing.T) {
	top := t.TempDir()
	put(t, filepath.Join(top, "elsewhere", "web", "id_ed25519"), "a key\n", 0o600)
	if err := os.Symlink("elsewhere", filepath.Join(top, "projects")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	a, err := NewWriter(&buf, manifest())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(top, "projects", "web")
	if err := a.Tree(PartProject, folder, Tree{Project: folder}); err == nil {
		t.Error("the folder was opened through a link")
	}
	if err := a.Tree(PartProject, filepath.Join(top, "gone"), Tree{Project: folder}); err == nil {
		t.Error("a project that is not there made an empty part")
	}
	real := filepath.Join(top, "elsewhere", "web")
	if err := a.Tree(PartProject, real, Tree{Project: folder}); err != nil {
		t.Errorf("by its real path: %v", err)
	}
}

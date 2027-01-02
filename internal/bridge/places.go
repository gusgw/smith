package bridge

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// folder is a folder the owner has granted the agent.
type folder struct {
	path     string
	readOnly bool
}

// folders reads the granted folders, each a line PATH or PATH:ro, which the
// root service writes when a folder grant changes. The agent's own folder
// is always one of them. If the list cannot be read, only that is known.
func (b *Bridge) folders() []folder {
	out := []folder{{path: filepath.Clean(b.cfg.Directory)}}
	if b.cfg.FoldersFile == "" {
		return out
	}
	data, err := os.ReadFile(b.cfg.FoldersFile)
	msg := ""
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		msg = err.Error()
	}
	b.mu.Lock()
	if msg != b.foldersErr && msg != "" {
		log.Printf("reading the granted folders: %s", msg)
	}
	b.foldersErr = msg
	b.mu.Unlock()
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		path, mode, _ := strings.Cut(l, ":")
		f := folder{path: filepath.Clean(path), readOnly: mode == "ro"}
		if f.path == out[0].path {
			out[0] = f
			continue
		}
		out = append(out, f)
	}
	return out
}

// abs is a path as the agent wrote it, made whole: one that does not start
// at the top is under the agent's own folder.
func (b *Bridge) abs(path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(b.cfg.Directory, path)
	}
	return filepath.Clean(path)
}

// place says where a path lies: inside a granted folder, the innermost if
// several hold it, or outside them all, which in a box means the box's own
// files or the host's programs. It goes by the path as written: the bridge
// is outside the box and cannot see where a link in it leads.
func place(folders []folder, path string) string {
	in := holder(folders, path)
	switch {
	case in == nil:
		return "outside the granted folders"
	case in.readOnly:
		return fmt.Sprintf("inside the granted folder %s, which is read-only", in.path)
	}
	return "inside the granted folder " + in.path
}

// holder is the granted folder that a path lies inside, the innermost if
// several hold it, or nil if none does.
func holder(folders []folder, path string) *folder {
	var in *folder
	for i, f := range folders {
		if path != f.path && !strings.HasPrefix(path, strings.TrimSuffix(f.path, "/")+"/") {
			continue
		}
		if in == nil || len(f.path) > len(in.path) {
			in = &folders[i]
		}
	}
	return in
}

// changeText describes what an edit would change: each file's lines added
// and removed, then its diff from the first changed lines on, without the
// header that only names the file again.
func changeText(changes []Change) string {
	var t strings.Builder
	for i, c := range changes {
		if i > 0 {
			t.WriteString("\n")
		}
		what := map[string]string{"added": "A new file", "deleted": "Deletes the file", "written": "The whole file as it will be"}[c.Status]
		if what == "" {
			what = "The change"
		}
		if len(changes) > 1 {
			what += " to " + c.Path
		}
		fmt.Fprintf(&t, "%s (+%d -%d lines):\n", what, c.Additions, c.Deletions)
		patch := c.Patch
		if at := strings.Index(patch, "\n@@"); at >= 0 {
			patch = patch[at+1:]
		}
		t.WriteString(strings.TrimRight(patch, "\n"))
	}
	return t.String()
}

package archive

import (
	"bytes"
	"path"
	"path/filepath"
	"strings"
)

// Git writes whole paths in a few small files of a repository: where the
// repository of a second working tree lies, where that working tree lies,
// and whose objects a clone borrows. In another folder they lead nowhere,
// and git refuses to work, or forgets the working tree and the commits that
// only it held. Git itself is never run on a project here, since the
// project's own settings and hooks, which the agent can write, would run
// with it. So an export reads those files as the text they are, and says
// which of them lead out of the folder, where the archive does not go; and
// an import writes those that lead into it anew, for where the folder now
// is.

// maxGitRecord is the most that such a file holds.
const maxGitRecord = 64 << 10

// gitRecord reports whether a path in a project is one of those files.
func gitRecord(rel string) bool {
	dir, base := path.Split(rel)
	dir = strings.TrimSuffix(dir, "/")
	switch base {
	case ".git":
		// In a repository's own working tree this is a folder; as a file it
		// says where the repository is.
		return true
	case "gitdir":
		return path.Base(path.Dir(dir)) == "worktrees"
	case "alternates":
		return strings.HasSuffix("/"+dir, "/objects/info")
	}
	return false
}

// gitPaths gives each path that such a file names to change, and returns
// the file with what change made of them. A relative path is given as it
// is.
func gitPaths(rel string, text []byte, change func(p string) string) []byte {
	lines := bytes.SplitAfter(text, []byte("\n"))
	for i, line := range lines {
		body, end := line, []byte(nil)
		if b, ok := bytes.CutSuffix(line, []byte("\n")); ok {
			body, end = b, []byte("\n")
		}
		head := []byte(nil)
		if path.Base(rel) == ".git" {
			after, ok := bytes.CutPrefix(body, []byte("gitdir: "))
			if !ok {
				continue
			}
			head, body = []byte("gitdir: "), after
		}
		if len(body) == 0 || body[0] == '#' {
			continue
		}
		lines[i] = bytes.Join([][]byte{head, []byte(change(string(body))), end}, nil)
	}
	return bytes.Join(lines, nil)
}

// gitOutside is the first path in such a file that leads out of the
// project, which lies in folder, or "" if none does.
func gitOutside(rel string, text []byte, folder string) string {
	// A relative path is read from where git reads it: the folder that the
	// file .git is in, the record of the working tree, or the folder of the
	// objects.
	from := path.Dir(rel)
	if path.Base(rel) == "alternates" {
		from = path.Dir(from)
	}
	found := ""
	gitPaths(rel, text, func(p string) string {
		at := p
		if !filepath.IsAbs(at) {
			at = filepath.Join(folder, from, p)
		}
		if r, err := filepath.Rel(folder, at); found == "" && (err != nil || r == ".." || strings.HasPrefix(r, "../")) {
			found = filepath.Clean(at)
		}
		return p
	})
	return found
}

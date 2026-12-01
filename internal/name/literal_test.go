package name

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNameAppearsOnlyWhereAllowed fails if the program's name appears in the
// source anywhere other than this package, the build files, the Go module
// path (in go.mod and import lines) and the documentation.
func TestNameAppearsOnlyWhereAllowed(t *testing.T) {
	root := repoRoot(t)
	word := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(Default) + `\b`)
	importLine := regexp.MustCompile(`^\s*(import\s+)?(\w+\s+)?"` + regexp.QuoteMeta(Default) + `/`)
	// .test holds scratch data from test runs, which is never committed.
	skipDirs := map[string]bool{".git": true, ".test": true, "docs": true, "bin": true, "dist": true, "target": true}
	allowedFiles := map[string]bool{"go.mod": true, "go.sum": true, "Makefile": true, "LICENSE": true, "PKGBUILD": true, "arch.install": true, "guix.scm": true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			// makepkg builds in the Arch package's folder, in folders of its
			// own, which are never committed.
			arch := filepath.Join("packaging", "arch")
			if skipDirs[d.Name()] || rel == filepath.Join("internal", "name") || filepath.Dir(rel) == arch {
				return filepath.SkipDir
			}
			return nil
		}
		// Only regular files: reading a named pipe would wait for ever. In a
		// git worktree, .git is a file naming the main checkout.
		if !d.Type().IsRegular() || d.Name() == ".git" || allowedFiles[d.Name()] || strings.HasSuffix(d.Name(), ".md") ||
			strings.Contains(d.Name(), ".pkg.tar") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(data), "\n") {
			if strings.HasSuffix(path, ".go") && importLine.MatchString(line) {
				continue
			}
			if word.MatchString(line) {
				t.Errorf("%s:%d: the name %q appears outside internal/name: %s", rel, i+1, Default, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

package name

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The planning documents are the developers' own, and are not published:
// nothing else may cite them, by name, by section or by requirement number,
// so that a reader of the code and its public documents never needs them.
var (
	planningDocs = regexp.MustCompile(`^docs/((GOALS|REQUIREMENTS|DESIGN|PLAN|PROGRESS|DECISIONS)\.md|decisions/)`)
	citation     = regexp.MustCompile(`(PLAN|DESIGN|REQUIREMENTS|GOALS|DECISIONS|PROGRESS)\.md|docs/decisions/|\bQ[0-9]{1,3}\b`)
)

func TestNoPlanningDocumentIsCited(t *testing.T) {
	root := repoRoot(t)
	// .forgejo holds the development forge's templates, and public-tree.sh
	// names the planning documents to leave them out; neither is published.
	// This file spells out the patterns, and the lock files hold hashes, in
	// which a citation's pattern can occur.
	skipDirs := map[string]bool{".git": true, ".test": true, ".forgejo": true, "bin": true, "dist": true, "target": true}
	skipFiles := map[string]bool{"scripts/public-tree.sh": true, "internal/name/citations_test.go": true,
		"go.sum": true, "matrix/Cargo.lock": true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDirs[d.Name()] || rel == "docs/decisions" || filepath.Dir(rel) == "packaging/arch" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || planningDocs.MatchString(rel) || skipFiles[rel] || strings.Contains(d.Name(), ".pkg.tar") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(data), "\n") {
			if m := citation.FindString(line); m != "" {
				t.Errorf("%s:%d: cites a planning document (%s): %s", rel, i+1, m, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

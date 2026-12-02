package rootd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"smith/internal/box"
)

// On a host where sh is a link to dash and /bin a link to /usr/bin, each
// real program is mounted over once, where the links lead, and kept under
// box.Real; OpenCode is told to use the first bash.
func TestRestrictBindsMountOverEachRealProgramOnce(t *testing.T) {
	host := t.TempDir()
	os.MkdirAll(filepath.Join(host, "usr/bin"), 0o755)
	os.MkdirAll(filepath.Join(host, "usr/local/bin"), 0o755)
	for _, p := range []string{"bash", "dash", "git"} {
		os.WriteFile(filepath.Join(host, "usr/bin", p), nil, 0o755)
	}
	os.Symlink("dash", filepath.Join(host, "usr/bin/sh"))
	os.Symlink("usr/bin", filepath.Join(host, "bin"))
	binds, bash, err := restrictBinds("/lib/restrict", host)
	if err != nil {
		t.Fatal(err)
	}
	if bash != "/usr/bin/bash" {
		t.Errorf("bash %q", bash)
	}
	var got []string
	for _, b := range binds {
		src := b.Source
		if src != "/lib/restrict" {
			src, _ = filepath.Rel(host, src)
		}
		got = append(got, src+" -> "+b.Target)
		if !b.ReadOnly {
			t.Errorf("%s is not read-only", b.Target)
		}
	}
	want := []string{
		"/lib/restrict -> /usr/bin/bash", "usr/bin/bash -> " + box.Real + "/usr/bin/bash",
		"/lib/restrict -> /usr/bin/dash", "usr/bin/dash -> " + box.Real + "/usr/bin/dash",
		"/lib/restrict -> /usr/bin/git", "usr/bin/git -> " + box.Real + "/usr/bin/git",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("binds:\n%v\nwant:\n%v", got, want)
	}
	os.Remove(filepath.Join(host, "usr/bin/bash"))
	if _, _, err := restrictBinds("/lib/restrict", host); err == nil {
		t.Fatal("a host without bash was accepted")
	}
}

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// self is a runner whose box is this test's own process, so that what a
// path leads to in the box is what it leads to here.
type self struct {
	bound func()
	calls []string
}

func (s *self) Run(_ context.Context, argv ...string) ([]byte, error) {
	s.calls = append(s.calls, strings.Join(argv, " "))
	if argv[0] == "machinectl" && argv[1] == "bind" && s.bound != nil {
		s.bound()
	}
	return []byte(strconv.Itoa(os.Getpid())), nil
}

// What was bound is compared with what the path led to: a path exchanged
// for another meanwhile is taken out again and named.
func TestBindExactNoticesASwappedPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a")
	os.Mkdir(path, 0o755)
	r := &self{}
	n := Nspawn{R: r}
	if err := n.BindExact(context.Background(), "m", path, path, false); err != nil {
		t.Fatalf("nothing was swapped: %v", err)
	}
	r.bound = func() {
		os.Rename(path, path+"2")
		os.Mkdir(path, 0o755)
	}
	if err := n.BindExact(context.Background(), "m", path, path, false); !errors.Is(err, ErrSwapped) {
		t.Errorf("a swapped folder: %v", err)
	}
	if last := r.calls[len(r.calls)-1]; !strings.Contains(last, " unmount "+path) {
		t.Errorf("the last command was %q", last)
	}
	r.bound = nil
	link := filepath.Join(dir, "link")
	os.Symlink(path, link)
	if err := n.BindExact(context.Background(), "m", link, link, false); !errors.Is(err, ErrSwapped) {
		t.Errorf("a link in the source's place: %v", err)
	}
}

func TestMountedAt(t *testing.T) {
	const table = `22 1 0:20 / / rw,relatime - zfs pool rw
23 22 0:20 /home/o/my\040work /home/o/my\040work rw - zfs pool rw
24 23 0:21 /inaccessible/file /home/o/my\040work/.env ro - tmpfs tmpfs rw
`
	for path, want := range map[string]bool{"/": true, "/home/o/my work": true, "/home/o/my work/.env": true,
		"/home/o/my": false, "/home/o/my work/.en": false, "/home/o/my work/file": false} {
		if got := mountedAt(table, path); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
	if ok, err := (Nspawn{R: &self{}}).Mounted(context.Background(), "m", "/proc"); err != nil || !ok {
		t.Errorf("/proc of this process: %v %v", ok, err)
	}
}

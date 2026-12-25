package rootd

import (
	"context"
	"encoding/binary"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/name"
)

// A cover is a mount, and the kernel takes a mount away when the file or
// folder it lies on is deleted or replaced from outside the box. Many
// programs save a file by writing a new one and renaming it over the old:
// sed -i, git, and many editors. The owner who edits a hidden file on the
// host so uncovers it in the running box, and nothing says so. The root
// service therefore watches the folders of hidden paths, and covers again
// what has lost its cover. Between the two the file is open for a moment,
// which the guide says; a hidden folder has no such moment for the files
// inside it.

// coverCheck is how often covers are looked at without any sign of change,
// which finds what the watch cannot: a folder above that was replaced.
const coverCheck = 30 * time.Second

// hiddenPath is a path hidden from an agent whose box runs.
type hiddenPath struct{ agent, path string }

// hiddenFrom are the paths hidden from an agent that lie in its folders,
// whether they exist now or not: one that was deleted may be made again.
func (s *Server) hiddenFrom(a Agent) []string {
	var out []string
	all, _ := s.record(a.Name).Read()
	for _, g := range all {
		if g.Kind != "hide" {
			continue
		}
		if _, ok := holder(a, all, g.Value); ok {
			out = append(out, g.Value)
		}
	}
	return out
}

// uncovered reports whether a hidden path exists and nothing covers it in
// its agent's running box.
func (s *Server) uncovered(ctx context.Context, agent, path string) bool {
	if _, err := os.Lstat(path); err != nil {
		return false
	}
	covered, err := s.Engine.Mounted(ctx, name.Machine(agent), path)
	return err == nil && !covered
}

// hiddenNow are the paths that should be covered in running boxes.
func (s *Server) hiddenNow(ctx context.Context) []hiddenPath {
	var out []hiddenPath
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	for _, e := range entries {
		a, err := s.readAgent(e.Name())
		if err != nil {
			continue
		}
		paths := s.hiddenFrom(*a)
		if len(paths) == 0 {
			continue
		}
		if running, _ := s.Engine.Running(ctx, name.Machine(a.Name)); running {
			for _, p := range paths {
				out = append(out, hiddenPath{a.Name, p})
			}
		}
	}
	return out
}

// open are the paths hidden from an agent that nothing covers in its
// running box.
func (s *Server) open(ctx context.Context, a Agent) []string {
	var out []string
	for _, p := range s.hiddenFrom(a) {
		if s.uncovered(ctx, a.Name, p) {
			out = append(out, p)
		}
	}
	return out
}

// coverAgain covers each hidden path that has lost its cover.
func (s *Server) coverAgain(ctx context.Context) {
	for _, h := range s.hiddenNow(ctx) {
		if s.uncovered(ctx, h.agent, h.path) && s.cover(ctx, h.agent, h.path) == nil {
			log.Printf("%s was replaced on this machine; it is hidden from %s again", h.path, h.agent)
		}
	}
}

// KeepCovered covers hidden paths again when they are replaced, until ctx
// ends. CoversChanged tells it that a box has started or a grant changed.
func (s *Server) KeepCovered(ctx context.Context) {
	w, err := newWatch()
	if err != nil {
		log.Printf("hidden files are looked at only every %s: %v", coverCheck, err)
	}
	for ctx.Err() == nil {
		if w != nil {
			// Before the look, so that no change falls between the two.
			w.watch(s.hiddenNow(ctx))
		}
		s.coverAgain(ctx)
		var seen chan struct{}
		if w != nil {
			seen = w.seen
		}
		select {
		case <-ctx.Done():
		case <-seen:
		case <-s.CoversChanged:
		case <-time.After(coverCheck):
		}
	}
	if w != nil {
		w.f.Close()
	}
}

// watch follows the folders of some paths with the kernel's inotify, and
// says when one of the paths is made anew.
type watch struct {
	f    *os.File
	seen chan struct{} // holds one sign
	mu   sync.Mutex
	dirs map[string]int32          // each folder watched, and the watch's number
	want map[int32]map[string]bool // by number, the names that matter there
}

func newWatch() (*watch, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	w := &watch{f: os.NewFile(uintptr(fd), "inotify"), seen: make(chan struct{}, 1), dirs: map[string]int32{}, want: map[int32]map[string]bool{}}
	go w.read()
	return w, nil
}

// watch follows the folders of these paths, and no others.
func (w *watch) watch(paths []hiddenPath) {
	raw, err := w.f.SyscallConn()
	if err != nil {
		return
	}
	names := map[string]map[string]bool{}
	for _, p := range paths {
		dir := filepath.Dir(p.path)
		if names[dir] == nil {
			names[dir] = map[string]bool{}
		}
		names[dir][filepath.Base(p.path)] = true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	raw.Control(func(fd uintptr) {
		for dir, n := range w.dirs {
			if names[dir] == nil {
				unix.InotifyRmWatch(int(fd), uint32(n))
				delete(w.dirs, dir)
				delete(w.want, n)
			}
		}
		for dir, want := range names {
			// The same folder again keeps its number; a folder that has
			// taken its place gets another.
			n, err := unix.InotifyAddWatch(int(fd), dir, unix.IN_CREATE|unix.IN_MOVED_TO|unix.IN_ONLYDIR)
			if err != nil {
				continue
			}
			if old, ok := w.dirs[dir]; ok && old != int32(n) {
				delete(w.want, old)
			}
			w.dirs[dir], w.want[int32(n)] = int32(n), maps.Clone(want)
		}
	})
}

// read gives a sign for each event that matters.
func (w *watch) read() {
	buf := make([]byte, 64*1024)
	for {
		n, err := w.f.Read(buf)
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				log.Printf("watching the folders of hidden files: %v", err)
			}
			return
		}
		if w.matters(buf[:n]) {
			select {
			case w.seen <- struct{}{}:
			default:
			}
		}
	}
}

// matters looks for one of the names in a run of inotify events: each is
// the watch's number, a mask, a cookie and a length, of four bytes each,
// and then a name of that length, filled up with zero bytes.
func (w *watch) matters(events []byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(events) >= unix.SizeofInotifyEvent {
		n := int32(binary.NativeEndian.Uint32(events))
		mask := binary.NativeEndian.Uint32(events[4:])
		end := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(events[12:]))
		if end > len(events) {
			return true
		}
		made := strings.TrimRight(string(events[unix.SizeofInotifyEvent:end]), "\x00")
		if w.want[n][made] || mask&unix.IN_Q_OVERFLOW != 0 {
			return true
		}
		events = events[end:]
	}
	return false
}

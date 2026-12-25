package rootd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/box"
	"smith/internal/engine"
	"smith/internal/grants"
)

// must makes a request that is to succeed.
func (r *rig) must(t *testing.T, q Request) Response {
	t.Helper()
	resp := r.do(t, q)
	if !resp.OK {
		t.Fatalf("%+v: %s", q, resp.Error)
	}
	return resp
}

// mount is one mount in a box, and table the box's mounts in the order they
// were made, as Linux keeps them: a path is seen through the newest mount
// at or above it, a mount with another inside it, or with a process in it,
// is busy, and an unmount takes the newest one off. It stands behind the
// real engine.Nspawn, for machinectl, systemd-run and its own calls in a box.
type mount struct {
	source, target string
	ro             bool
	atStart        bool // the kernel then lets nobody unmount it
}

type table struct {
	up   bool
	m    []mount
	busy map[string]bool
	// parted are the mounts parted from the host's, in order.
	parted []string
}

func (b *table) Run(_ context.Context, argv ...string) ([]byte, error) {
	line := strings.Join(argv, " ")
	switch {
	case argv[0] == "systemd-run":
		b.up, b.m = true, nil
		for _, a := range argv {
			for flag, ro := range map[string]bool{"--bind=": false, "--bind-ro=": true, "--inaccessible=": true} {
				if v, ok := strings.CutPrefix(a, flag); ok {
					src, dst, two := strings.Cut(v, ":")
					if !two {
						src, dst = "(nothing)", v
					}
					b.m = append(b.m, mount{src, dst, ro, true})
				}
			}
		}
		// nspawn mounts them in the order of their targets.
		slices.SortStableFunc(b.m, func(x, y mount) int { return strings.Compare(x.target, y.target) })
	case strings.HasPrefix(line, "systemctl stop"):
		b.up, b.m = false, nil
	case strings.HasPrefix(line, "machinectl show") && strings.Contains(line, "State"):
		if !b.up {
			return nil, errors.New("no machine")
		}
		return []byte("running"), nil
	case strings.HasPrefix(line, "machinectl show"):
		return []byte("no process"), nil
	case strings.HasPrefix(line, "machinectl bind"):
		b.m = append(b.m, mount{argv[len(argv)-2], argv[len(argv)-1], slices.Contains(argv, "--read-only"), false})
	case len(argv) == 5 && argv[1] == engine.InBoxCommand && argv[3] == "part":
		b.parted = append(b.parted, argv[4])
	case len(argv) == 5 && argv[1] == engine.InBoxCommand:
		t := argv[4]
		for i := len(b.m) - 1; i >= 0; i-- {
			if b.m[i].target != t {
				continue
			}
			if b.m[i].atStart {
				return []byte("it is there since the box started"), errors.New("exit status 1")
			}
			if b.busy[t] || slices.ContainsFunc(b.m[i+1:], func(x mount) bool { return strings.HasPrefix(x.target, t+"/") }) {
				return []byte("it is in use"), errors.New("exit status 1")
			}
			b.m = slices.Delete(b.m, i, i+1)
			return nil, nil
		}
		return []byte("nothing is mounted there"), errors.New("exit status 1")
	}
	return nil, nil
}

// seen says through which mount a path is seen in the box, and whether it
// can be opened there.
func (b *table) seen(path string) (mount, bool) {
	for i := len(b.m) - 1; i >= 0; i-- {
		if m := b.m[i]; path == m.target || strings.HasPrefix(path, m.target+"/") {
			return m, m.source != "(nothing)" && !strings.Contains(m.source, "/inaccessible/")
		}
	}
	return mount{}, false
}

// mounted reports whether something is mounted at exactly this path, which
// the kernel then neither renames nor removes.
func (b *table) mounted(path string) bool {
	return slices.ContainsFunc(b.m, func(m mount) bool { return m.target == path })
}

// boxed is a rig whose boxes have such a table, and an agent alice.
func boxed(t *testing.T) (*rig, *table) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	b := &table{busy: map[string]bool{}}
	r.s.Engine = engine.Nspawn{R: b}
	r.must(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	return r, b
}

func write(t *testing.T, path string) string {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Every folder between a writable granted folder and a path granted or
// hidden inside it is mounted on itself in the box, at a start and at once
// in a running box, so that the agent cannot rename it; none is where the
// agent cannot write (issue #211).
func TestTheFoldersAboveAHiddenPathCannotBeRenamed(t *testing.T) {
	r, b := boxed(t)
	other := t.TempDir()
	secret := write(t, filepath.Join(r.folder, "site", "prod", ".env"))
	lib := filepath.Join(r.folder, "third", "lib")
	os.MkdirAll(lib, 0o755)
	readOnly := write(t, filepath.Join(other, "deep", "secret"))
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: secret})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: lib + ":ro"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: other + ":ro"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: readOnly})
	r.must(t, Request{Op: "start", Agent: "alice"})
	check := func(when string, anchored ...string) {
		t.Helper()
		for _, d := range anchored {
			m, _ := b.seen(filepath.Join(d, "x"))
			if !b.mounted(d) || m.source != d || m.ro {
				t.Errorf("%s: %s is not mounted on itself: %+v", when, d, m)
			}
		}
	}
	check("at the start", filepath.Join(r.folder, "site"), filepath.Join(r.folder, "site", "prod"), filepath.Join(r.folder, "third"))
	if b.mounted(filepath.Join(other, "deep")) {
		t.Error("a folder that the agent cannot write in is mounted on itself")
	}
	for _, p := range []string{secret, readOnly} {
		if _, open := b.seen(p); open {
			t.Errorf("%s can be opened", p)
		}
	}
	later := write(t, filepath.Join(r.folder, "site", "test", ".env"))
	if resp := r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: later}); !resp.Live {
		t.Errorf("hiding in a running box: %+v", resp)
	}
	check("in the running box", filepath.Join(r.folder, "site", "test"))
	// Each is parted from the host's mount before anything is mounted
	// inside it, which would else be mounted on the host as well.
	if want := []string{filepath.Join(r.folder, "site", "test"), later}; !slices.Equal(b.parted, want) {
		t.Errorf("parted from the host: %q, want %q", b.parted, want)
	}
	// The folders already there are not mounted again, which would lay
	// them over what is hidden inside.
	for p, want := range map[string]bool{secret: false, later: false, filepath.Join(r.folder, "file"): true} {
		if _, open := b.seen(p); open != want {
			t.Errorf("%s can be opened: %v", p, open)
		}
	}
}

// A hidden path that is not where it was may have been moved to where the
// agent can read it: the agent does not start, and is told what to do. One
// that no grant gives any more does no harm.
func TestAnAgentDoesNotStartWithoutAHiddenPath(t *testing.T) {
	r, _ := boxed(t)
	secret := write(t, filepath.Join(r.folder, "site", ".env"))
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: secret})
	os.Rename(filepath.Dir(secret), filepath.Join(r.folder, "website"))
	refused := func(want string) {
		t.Helper()
		resp := r.do(t, Request{Op: "start", Agent: "alice"})
		if resp.OK || !strings.Contains(resp.Error, want) || !strings.Contains(resp.Error, "revoke alice hide "+secret) {
			t.Errorf("start: %+v", resp)
		}
	}
	refused("does not exist")
	os.Symlink("website", filepath.Join(r.folder, "site"))
	refused("leads through the link " + filepath.Join(r.folder, "site"))
	r.must(t, Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: secret})
	r.must(t, Request{Op: "start", Agent: "alice"})
	r.must(t, Request{Op: "stop", Agent: "alice"})

	data := t.TempDir()
	left := write(t, filepath.Join(data, "secret"))
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: data})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: left})
	r.must(t, Request{Op: "revoke", Agent: "alice", Kind: "bind", Value: data})
	if resp := r.must(t, Request{Op: "start", Agent: "alice"}); len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "not hidden: "+left) {
		t.Errorf("a hidden path in no granted folder: %+v", resp)
	}
}

// No mount follows a link that an agent could have made, in its own folder
// or in another agent's; the owner's own links, elsewhere, are followed.
func TestALinkAnAgentCouldHaveMadeIsNotFollowed(t *testing.T) {
	r, b := boxed(t)
	private := t.TempDir()
	write(t, filepath.Join(private, "work", "id_ed25519"))
	lib := filepath.Join(r.folder, "third", "lib")
	os.MkdirAll(lib, 0o755)
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: lib + ":ro"})
	os.Rename(filepath.Dir(lib), filepath.Join(r.folder, "old"))
	os.MkdirAll(filepath.Dir(lib), 0o755)
	os.Symlink(private, lib)
	resp := r.must(t, Request{Op: "start", Agent: "alice"})
	if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], lib+" is not given: "+lib+" leads through the link "+lib) {
		t.Errorf("the start's warnings: %q", resp.Warnings)
	}
	if m, _ := b.seen(filepath.Join(lib, "x")); !strings.HasPrefix(m.source, r.folder) {
		t.Errorf("the box was given %+v", m)
	}
	// Neither may a link be granted, or hidden through.
	for _, q := range []Request{{Kind: "bind", Value: filepath.Join(lib, "work")}, {Kind: "hide", Value: filepath.Join(lib, "work", "id_ed25519")}} {
		q.Op, q.Agent = "grant", "alice"
		if resp := r.do(t, q); resp.OK || !strings.Contains(resp.Error, "leads through the link") {
			t.Errorf("%+v: %+v", q, resp)
		}
	}
	// A hidden folder's parent becomes a link: the revoke follows it not.
	keys := filepath.Join(r.folder, "deploy", "work")
	os.MkdirAll(keys, 0o755)
	r.must(t, Request{Op: "stop", Agent: "alice"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: keys})
	r.must(t, Request{Op: "start", Agent: "alice"})
	os.Rename(filepath.Dir(keys), filepath.Join(r.folder, "older"))
	os.Symlink(private, filepath.Dir(keys))
	if resp := r.must(t, Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: keys}); resp.Live || len(resp.Warnings) != 1 {
		t.Errorf("the revoke: %+v", resp)
	}
	if m, open := b.seen(keys); open {
		t.Errorf("uncovering gave the box %+v", m)
	}
	// The owner's own link, outside every agent's folder.
	mine := filepath.Join(t.TempDir(), "mine")
	os.Symlink(private, mine)
	if resp := r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: mine}); !resp.Live {
		t.Errorf("the owner's link: %+v", resp)
	}
	if m, _ := b.seen(filepath.Join(mine, "x")); m.source != private {
		t.Errorf("the owner's link leads to %+v", m)
	}
}

// A folder and the hidden file in it are revoked, in the order they were
// granted, as a bundle's are: nothing gives the agent the file.
func TestRevokingAFolderAndItsHiddenFileOpensNothing(t *testing.T) {
	r, b := boxed(t)
	data := t.TempDir()
	secret := write(t, filepath.Join(data, "secret.env"))
	r.must(t, Request{Op: "start", Agent: "alice"})
	lines := []Request{{Agent: "alice", Kind: "bind", Value: data + ":ro"}, {Agent: "alice", Kind: "hide", Value: secret}}
	for _, op := range []string{"grant", "revoke"} {
		for _, l := range lines {
			l.Op = op
			resp := r.must(t, l)
			if m, open := b.seen(secret); open && !(op == "grant" && l.Kind == "bind") {
				t.Errorf("after %s %s the hidden file can be opened, through %+v (live %v)", op, l.Kind, m, resp.Live)
			}
		}
	}
}

// Changing a folder in a running box undoes no grant inside it: it waits
// for the next start, and says so.
func TestAFolderWithAGrantInsideItWaitsForTheNextStart(t *testing.T) {
	r, b := boxed(t)
	conf := filepath.Join(r.folder, "config")
	secret := write(t, filepath.Join(conf, ".env"))
	around := t.TempDir()
	keep := filepath.Join(around, "keep")
	os.Mkdir(keep, 0o755)
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: secret})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: keep + ":ro"})
	r.must(t, Request{Op: "start", Agent: "alice"})
	waits := func(q Request, inside string) {
		t.Helper()
		q.Agent = "alice"
		if resp := r.must(t, q); resp.Live || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], inside+" lies inside ") ||
			!strings.Contains(resp.Warnings[0], "restart alice") {
			t.Errorf("%s %s: %+v", q.Op, q.Value, resp)
		}
	}
	// A cover laid since the start comes off, and leaves the one inside it.
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: conf})
	if resp := r.must(t, Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: conf}); !resp.Live {
		t.Errorf("uncovering the folder: %+v", resp)
	}
	if _, open := b.seen(secret); open {
		t.Error("the file still hidden can be opened, once its folder is uncovered")
	}
	// One laid by the start cannot, and is not mounted over.
	r.must(t, Request{Op: "stop", Agent: "alice"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: conf})
	r.must(t, Request{Op: "start", Agent: "alice"})
	waits(Request{Op: "revoke", Kind: "hide", Value: conf}, "hide="+secret)
	waits(Request{Op: "grant", Kind: "bind", Value: around}, "bind="+keep+":ro")
	if _, open := b.seen(secret); open {
		t.Error("the file still hidden can be opened")
	}
	if m, _ := b.seen(filepath.Join(keep, "x")); !m.ro {
		t.Errorf("the read-only folder is seen through %+v", m)
	}
	r.must(t, Request{Op: "stop", Agent: "alice"})
	r.must(t, Request{Op: "start", Agent: "alice"})
	if m, open := b.seen(filepath.Join(conf, "other")); !open || m.ro {
		t.Errorf("after the start the folder is still hidden: %+v", m)
	}
	if _, open := b.seen(secret); open {
		t.Error("after the start the hidden file can be opened")
	}
	if m, _ := b.seen(filepath.Join(keep, "x")); !m.ro {
		t.Errorf("after the start the read-only folder is seen through %+v", m)
	}
}

// A folder in use keeps its mode until the next start, and is not covered
// with a second mount whose removal would bring the first back.
func TestAFolderInUseKeepsItsMode(t *testing.T) {
	r, b := boxed(t)
	data := t.TempDir()
	r.must(t, Request{Op: "start", Agent: "alice"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: data})
	b.busy[data] = true
	if resp := r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: data + ":ro"}); resp.Live || len(resp.Warnings) == 0 ||
		!strings.Contains(resp.Warnings[0], "it is in use") {
		t.Errorf("made read-only while in use: %+v", resp)
	}
	b.busy[data] = false
	if resp := r.must(t, Request{Op: "revoke", Agent: "alice", Kind: "bind", Value: data}); !resp.Live {
		t.Errorf("the revoke: %+v", resp)
	}
	if m, open := b.seen(filepath.Join(data, "x")); open {
		t.Errorf("after a revoke that applies now, the folder is seen through %+v", m)
	}
	// Not in use, the mode changes at once.
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: data})
	if resp := r.must(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: data + ":ro"}); !resp.Live {
		t.Errorf("made read-only: %+v", resp)
	}
	if m, _ := b.seen(filepath.Join(data, "x")); !m.ro || len(slices.DeleteFunc(slices.Clone(b.m), func(m mount) bool { return m.target != data })) != 1 {
		t.Errorf("the folder is seen through %+v of %+v", m, b.m)
	}
}

// losesCovers is a box that loses its covers when the host replaces the
// files under them, and remembers what was bound into it.
type losesCovers struct {
	*fakeEngine
	mu    sync.Mutex
	inode map[string]os.FileInfo // by path, the file its cover lies on
}

func (l *losesCovers) BindExact(_ context.Context, _, src, dst string, _ bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.Contains(src, "inaccessible") {
		l.inode[dst], _ = os.Lstat(dst)
	}
	return nil
}

func (l *losesCovers) Mounted(_ context.Context, _, path string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, err := os.Lstat(path)
	return err == nil && l.inode[path] != nil && os.SameFile(now, l.inode[path]), nil
}

// The owner saves a hidden file by replacing it, or deletes it and makes it
// again: it is covered again within a moment, and until then the status
// names it.
func TestAReplacedHiddenFileIsCoveredAgain(t *testing.T) {
	r, _ := boxed(t)
	l := &losesCovers{fakeEngine: &fakeEngine{running: map[string]box.Spec{}}, inode: map[string]os.FileInfo{}}
	r.s.Engine = l
	r.s.CoversChanged = make(chan struct{}, 1)
	secret := write(t, filepath.Join(r.folder, "conf", ".env"))
	r.must(t, Request{Op: "start", Agent: "alice"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: secret})
	replace := func() {
		next := write(t, secret+".new")
		if err := os.Rename(next, secret); err != nil {
			t.Fatal(err)
		}
	}
	replace()
	if st := r.must(t, Request{Op: "status"}); !slices.Equal(st.Agents[0].Open, []string{secret}) {
		t.Fatalf("the status names %q", st.Agents[0].Open)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.s.KeepCovered(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	covered := func(what string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if ok, _ := l.Mounted(ctx, "", secret); ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("not covered again after %s", what)
			}
		}
	}
	covered("a replacement before the watch began")
	time.Sleep(100 * time.Millisecond) // the watch is waiting for a sign
	for range 20 {
		replace()
		covered("a replacement")
	}
	os.Remove(secret)
	time.Sleep(50 * time.Millisecond)
	write(t, secret)
	covered("a deletion and a new file")
}

func TestAnchorsAreTheFoldersBetween(t *testing.T) {
	a := Agent{Name: "alice", Folder: "/w"}
	all := []grants.Grant{{Kind: "bind", Value: "/w"}, {Kind: "bind", Value: "/w/a/b/lib:ro"}, {Kind: "hide", Value: "/w/a/b/lib/x/secret"},
		{Kind: "hide", Value: "/w/a/c/.env"}, {Kind: "hide", Value: "/w/top"}, {Kind: "hide", Value: "/elsewhere/file"}, {Kind: "env", Value: "A=token:b"}}
	if got, want := anchors(a, all, all), []string{"/w/a", "/w/a/b", "/w/a/c"}; !slices.Equal(got, want) {
		t.Errorf("anchors %q, want %q", got, want)
	}
}

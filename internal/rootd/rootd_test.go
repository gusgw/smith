package rootd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"smith/internal/box"
	"smith/internal/config"
	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/restrict"
	"smith/internal/signing"
	"smith/internal/units"
)

// fakeEngine records what the server asks of it.
type fakeEngine struct {
	mu      sync.Mutex
	running map[string]box.Spec
	binds   []string
	// dies makes a box stop as soon as it has started, and diesAfter a
	// moment later.
	dies      bool
	diesAfter time.Duration
	// refuseBinds refuses to bind into a running box, as systemd-machined
	// does under Fedora's SELinux.
	refuseBinds bool
}

func (f *fakeEngine) Start(_ context.Context, s box.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dies {
		f.running[s.Machine] = s
	}
	if f.diesAfter > 0 {
		time.AfterFunc(f.diesAfter, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.running, s.Machine)
		})
	}
	return nil
}
func (f *fakeEngine) Stop(_ context.Context, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for m, s := range f.running {
		if s.Unit == unit {
			delete(f.running, m)
		}
	}
	return nil
}
func (f *fakeEngine) Running(_ context.Context, m string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.running[m]
	return ok, nil
}
func (f *fakeEngine) Bind(_ context.Context, m, src, dst string, ro bool) error {
	if f.refuseBinds {
		return errors.New("Failed to bind mount: Access denied")
	}
	f.binds = append(f.binds, "+"+src)
	return nil
}
func (f *fakeEngine) BindExact(ctx context.Context, m, src, dst string, ro bool) error {
	return f.Bind(ctx, m, src, dst, ro)
}
func (f *fakeEngine) Mounted(context.Context, string, string) (bool, error) { return true, nil }
func (f *fakeEngine) Unbind(_ context.Context, m, dst string) error {
	f.binds = append(f.binds, "-"+dst)
	return nil
}

type rig struct {
	s      *Server
	e      *fakeEngine
	me     Caller
	folder string
	inBox  atomic.Bool
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{e: &fakeEngine{running: map[string]box.Spec{}}, folder: t.TempDir()}
	r.me = Caller{UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), PID: int32(os.Getpid())}
	r.s = &Server{Engine: r.e, StateDir: t.TempDir(), RunDir: t.TempDir(), GroupID: os.Getgid(),
		Command: func(Agent) []string { return []string{"/usr/bin/sleep", "infinity"} },
		InBox:   func(int32) bool { return r.inBox.Load() },
		Users:   func(uid uint32) (*user.User, error) { return user.LookupId(itoa(uid)) }}
	return r
}

func itoa(u uint32) string { return strconv.FormatUint(uint64(u), 10) }

func (r *rig) do(t *testing.T, req Request) Response {
	t.Helper()
	return r.s.Handle(context.Background(), r.me, req)
}

func TestMakeStartStopAndStatus(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); resp.OK {
		t.Fatal("made the same agent twice")
	}
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	spec := r.e.running[name.Machine("alice")]
	if spec.Workdir != r.folder || !slices.ContainsFunc(spec.Binds, func(b box.Bind) bool { return b.Source == r.folder && !b.ReadOnly }) {
		t.Fatalf("spec %+v", spec)
	}
	if _, err := os.Stat(filepath.Join(spec.Root, "etc", "passwd")); err != nil {
		t.Fatal("no fresh root was built")
	}
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); resp.OK {
		t.Fatal("started a running agent")
	}
	st := r.do(t, Request{Op: "status"})
	if len(st.Agents) != 1 || !st.Agents[0].Running {
		t.Fatalf("status %+v", st)
	}
	if resp := r.do(t, Request{Op: "stop", Agent: "alice"}); !resp.OK || !resp.Changed {
		t.Fatalf("stop %+v", resp)
	}
	if st := r.do(t, Request{Op: "status"}); st.Agents[0].Running {
		t.Fatal("still running")
	}
	r.do(t, Request{Op: "start", Agent: "alice"})
	if resp := r.do(t, Request{Op: "remove", Agent: "alice"}); resp.OK {
		t.Fatal("removed a running agent")
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})
	if resp := r.do(t, Request{Op: "remove", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if st := r.do(t, Request{Op: "status"}); len(st.Agents) != 0 {
		t.Fatalf("still listed: %+v", st.Agents)
	}
}

func TestGrantsAreCheckedRecordedAndAppliedLive(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "start", Agent: "alice"})
	extra := t.TempDir()
	resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: extra + ":ro"})
	if !resp.OK || !resp.Changed || !resp.Live {
		t.Fatalf("grant %+v", resp)
	}
	if again := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: extra + "/:ro"}); !again.OK || again.Changed {
		t.Fatalf("the same folder written two ways: %+v", again)
	}
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "bind", Value: extra + ":ro"})
	if !slices.Equal(r.e.binds, []string{"+" + extra, "-" + extra}) {
		t.Fatalf("binds %v", r.e.binds)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "room", Value: "!abc:example.org"}); !resp.Live {
		t.Fatalf("room %+v", resp)
	}
	before := r.do(t, Request{Op: "grants", Agent: "alice"}).Grants
	for _, bad := range []Request{
		{Op: "grant", Agent: "alice", Kind: "bind", Value: "/nonexistent-folder"},
		{Op: "grant", Agent: "alice", Kind: "room", Value: "!x:y\nbind=/"},
		{Op: "grant", Agent: "alice", Kind: "frobnicate", Value: "x"},
		{Op: "grant", Agent: "bob", Kind: "room", Value: "!abc:example.org"},
	} {
		if resp := r.do(t, bad); resp.OK {
			t.Errorf("accepted %+v", bad)
		}
	}
	if after := r.do(t, Request{Op: "grants", Agent: "alice"}).Grants; !slices.Equal(before, after) {
		t.Fatalf("a refused grant changed the record: %v -> %v", before, after)
	}
	rooms, _ := os.ReadFile(filepath.Join(r.s.StateDir, "agents", "alice", "rooms"))
	if string(rooms) != "!abc:example.org\n" {
		t.Fatalf("room list %q", rooms)
	}
}

func TestCallersInsideABoxOrOutsideTheGroupAreRefused(t *testing.T) {
	r := newRig(t)
	if err := r.s.Allowed(r.me); err != nil {
		t.Fatalf("the owner was refused: %v", err)
	}
	r.inBox.Store(true)
	if err := r.s.Allowed(r.me); err == nil || !strings.Contains(err.Error(), "inside a box") {
		t.Fatalf("a caller in a box: %v", err)
	}
	r.inBox.Store(false)
	r.s.GroupID = 4_000_000 // a group nobody here belongs to
	if err := r.s.Allowed(r.me); err == nil || !strings.Contains(err.Error(), "join the group") {
		if os.Getuid() != 0 {
			t.Fatalf("a caller outside the group: %v", err)
		}
	}
}

func TestRequestsOverTheSocket(t *testing.T) {
	r := newRig(t)
	path := filepath.Join(t.TempDir(), "root.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.s.Serve(ctx, l)
	resp, err := Call(path, Request{Op: "status"})
	if err != nil || !resp.OK {
		t.Fatalf("%+v %v", resp, err)
	}
	r.inBox.Store(true)
	resp, err = Call(path, Request{Op: "status"})
	if err != nil || resp.OK || !strings.Contains(resp.Error, "inside a box") {
		t.Fatalf("from a box: %+v %v", resp, err)
	}
}

// A caller the service refuses still learns why if the service hangs up
// before the request is written.
func TestARefusalIsReadThoughTheServiceHungUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "root.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		c, err := l.Accept()
		if err != nil {
			return
		}
		c.Write([]byte(`{"ok":false,"error":"refused, with the reason"}` + "\n"))
		c.Close()
	}()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	<-gone
	resp, err := exchange(conn, Request{Op: "status"})
	if err != nil || resp.OK || resp.Error != "refused, with the reason" {
		t.Fatalf("%+v %v", resp, err)
	}
	// With no answer at all, the failure to write is what is reported.
	a, b := net.Pipe()
	b.Close()
	if _, err := exchange(a, Request{Op: "status"}); err == nil {
		t.Fatal("no error with no answer")
	}
}

// The sign grant gives the agent a key of its own, made at its first start
// with the grant and kept, for its owner alone, outside the box; the box's
// ~/.ssh holds its public half, and git is told to sign with it, every
// commit with sign=always. Without the grant git is told not to sign.
func TestTheSignGrantGivesTheAgentItsOwnKey(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Config = &config.Config{Owner: "@o:example.org", Model: config.Model{Endpoint: "https://m.example/v1", Name: "m"},
		OpenCode: config.OpenCode{Version: "2.2.6", Binary: "/usr/bin/true"}}
	r.s.Supervisor = "/usr/bin/sleep"
	r.s.Command = nil
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	start := func() box.Spec {
		t.Helper()
		r.do(t, Request{Op: "stop", Agent: "alice"})
		// Written read-only for the bridge, it can be written again only
		// by root, as the root service is outside tests.
		os.Remove(r.s.BridgePassword("alice"))
		if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
			t.Fatal(resp.Error)
		}
		return r.e.running[name.Machine("alice")]
	}
	git := func(spec box.Spec) map[string]string {
		keys, values := map[string]string{}, map[string]string{}
		for _, e := range spec.Env {
			k, v, _ := strings.Cut(e, "=")
			if n, ok := strings.CutPrefix(k, "GIT_CONFIG_KEY_"); ok {
				keys[n] = v
			}
			if n, ok := strings.CutPrefix(k, "GIT_CONFIG_VALUE_"); ok {
				values[n] = v
			}
		}
		out := map[string]string{}
		for n, k := range keys {
			out[k] = values[n]
		}
		return out
	}
	keyDir := filepath.Join(r.s.StateDir, "agents", "alice", "signing-key")
	boxPub := filepath.Join(r.s.RunDir, "boxes", "alice", "ssh", name.Command()+"-signing.pub")

	// Without the grant: no key, and git does not sign.
	if g := git(start()); g["commit.gpgsign"] != "false" || g["tag.gpgsign"] != "false" || g["gpg.format"] != "" {
		t.Fatalf("without the grant: %v", g)
	}
	if _, err := os.Stat(keyDir); err == nil {
		t.Fatal("a key was made without the grant")
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "sign", Value: "sometimes"}); resp.OK {
		t.Fatal("a sign grant of another value was accepted")
	}
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "sign", Value: "yes"})
	if b, _ := os.ReadFile(filepath.Join(r.s.StateDir, "agents", "alice", "signing")); string(b) != "yes\n" {
		t.Fatalf("the ssh filter's list says %q", b)
	}
	g := git(start())
	line, err := signing.PublicLine(keyDir)
	if err != nil || !strings.HasPrefix(line, "ssh-ed25519 ") || !strings.Contains(line, "agent alice on ") {
		t.Fatalf("the key: %q %v", line, err)
	}
	for p, want := range map[string]os.FileMode{keyDir: 0o700, filepath.Join(keyDir, signing.KeyFile): 0o600,
		filepath.Join(keyDir, signing.PublicFile): 0o644} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", p, fi, err)
		}
	}
	if b, _ := os.ReadFile(boxPub); string(b) != line {
		t.Fatalf("the box's copy of the public key: %q", b)
	}
	owner, _ := user.Current()
	if g["gpg.format"] != "ssh" || g["user.signingkey"] != filepath.Join(owner.HomeDir, ".ssh", name.Command()+"-signing.pub") ||
		g["commit.gpgsign"] != "false" {
		t.Fatalf("with sign=yes: %v", g)
	}

	// sign=always replaces yes, and keeps the key.
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "sign", Value: "always"})
	if g := git(start()); g["commit.gpgsign"] != "true" || g["tag.gpgsign"] != "true" {
		t.Fatalf("with sign=always: %v", g)
	}
	if again, _ := signing.PublicLine(keyDir); again != line {
		t.Fatal("the key changed")
	}
	if resp := r.do(t, Request{Op: "grants", Agent: "alice"}); slices.Contains(resp.Grants, "sign=yes") || !slices.Contains(resp.Grants, "sign=always") {
		t.Fatalf("grants %v", resp.Grants)
	}

	// Revoked: git does not sign, and the box has no public key, but the key
	// is kept for a later grant.
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "sign", Value: "always"})
	if g := git(start()); g["commit.gpgsign"] != "false" || g["gpg.format"] != "" {
		t.Fatalf("after the revoke: %v", g)
	}
	if _, err := os.Stat(boxPub); err == nil {
		t.Fatal("the box still has the public key")
	}
	if again, _ := signing.PublicLine(keyDir); again != line {
		t.Fatal("the key was not kept")
	}
}

// A hide grant covers a file or folder inside a granted folder: refused
// outside the granted folders, for the folder itself, for a link and for
// what does not exist; covered at the start, and at once in a running box,
// with an empty node nobody but root may open; uncovered at once, by the
// path bound back over the cover.
func TestHideCoversAPathInsideAGrantedFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	notes := filepath.Join(r.folder, "notes.txt")
	os.WriteFile(notes, []byte("not for the agent"), 0o600)
	os.Mkdir(filepath.Join(r.folder, "keys"), 0o700)
	os.Symlink(notes, filepath.Join(r.folder, "link"))
	elsewhere := t.TempDir()
	for value, want := range map[string]string{
		elsewhere:                          "is not inside alice's folder",
		r.folder:                           "is a granted folder itself",
		filepath.Join(r.folder, "missing"): "does not exist on this machine",
		filepath.Join(r.folder, "link"):    "is a link",
	} {
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: value}); resp.OK || !strings.Contains(resp.Error, want) {
			t.Errorf("hide %s: %+v", value, resp)
		}
	}
	// Inside a granted folder is allowed as well as inside the agent's own.
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "bind", Value: elsewhere})
	inGranted := filepath.Join(elsewhere, "secret")
	os.WriteFile(inGranted, nil, 0o600)
	for _, p := range []string{notes, inGranted} {
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: p}); !resp.OK || resp.Live {
			t.Fatalf("hide %s on a stopped agent: %+v", p, resp)
		}
	}
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if spec := r.e.running[name.Machine("alice")]; !slices.Equal(spec.Hidden, []string{notes, inGranted}) {
		t.Fatalf("covered at the start: %v", spec.Hidden)
	}
	// Running: a folder is covered at once with an empty folder, and
	// uncovered at once.
	keys := filepath.Join(r.folder, "keys")
	r.e.binds = nil
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: keys}); !resp.OK || !resp.Live {
		t.Fatalf("hide on a running agent: %+v", resp)
	}
	node := filepath.Join(r.s.RunDir, "inaccessible", "folder")
	if fi, err := os.Stat(node); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0 || !slices.Equal(r.e.binds, []string{"+" + node}) {
		t.Fatalf("the cover: %v %v %v", fi, err, r.e.binds)
	}
	// Uncovered by taking the cover off.
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: keys}); !resp.OK || !resp.Live ||
		!slices.Equal(r.e.binds, []string{"+" + node, "-" + keys}) {
		t.Fatalf("the revoke: %+v %v", resp, r.e.binds)
	}
	// Where nothing can be bound into the running box, as under Fedora's
	// SELinux, the grant waits for the next start, and says why and what to
	// do.
	r.e.refuseBinds = true
	resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "hide", Value: keys})
	if !resp.OK || resp.Live || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "the running box could not be changed (") ||
		!strings.Contains(resp.Warnings[0], "Access denied") || !strings.Contains(resp.Warnings[0], "restart alice") {
		t.Fatalf("refused by the machine: %+v", resp)
	}
}

// The card, the display and perf are off until granted. gpu gives the
// NVIDIA device files, bound and allowed on the box's service, at the start
// and at once in a running box; perf adds its system call; wayland gives the
// starting session's Wayland socket, when it is the owner's, at the start.
func TestTheCardTheDisplayAndPerfByGrant(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`}
	r.s.Units = u
	r.s.DevDir = t.TempDir()
	for _, n := range []string{"nvidiactl", "nvidia0", "nvidia-uvm", "nvidia-modeset"} {
		os.WriteFile(filepath.Join(r.s.DevDir, n), nil, 0o666)
	}
	cards := []string{filepath.Join(r.s.DevDir, "nvidiactl"), filepath.Join(r.s.DevDir, "nvidia0"), filepath.Join(r.s.DevDir, "nvidia-uvm")}
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	start := func(display string) box.Spec {
		t.Helper()
		r.do(t, Request{Op: "stop", Agent: "alice"})
		if resp := r.do(t, Request{Op: "start", Agent: "alice", Display: display}); !resp.OK {
			t.Fatal(resp.Error)
		}
		return r.e.running[name.Machine("alice")]
	}
	bound := func(spec box.Spec, p string) bool {
		return slices.ContainsFunc(spec.Binds, func(b box.Bind) bool { return b.Source == p })
	}
	// Without the grants: no card, no extra call, no display.
	spec := start("")
	if bound(spec, cards[0]) || len(spec.SystemCalls) > 0 || slices.ContainsFunc(spec.Properties, func(p string) bool { return strings.HasPrefix(p, "DeviceAllow=") }) {
		t.Fatalf("without the grants: %+v", spec)
	}
	for _, k := range []string{"gpu", "perf", "wayland"} {
		r.do(t, Request{Op: "grant", Agent: "alice", Kind: k, Value: "true"})
	}
	sock := filepath.Join(t.TempDir(), "wayland-0")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	spec = start(sock)
	for _, c := range cards {
		if !bound(spec, c) || !slices.Contains(spec.Properties, "DeviceAllow="+c+" rw") {
			t.Fatalf("the card %s: %+v", c, spec)
		}
	}
	if bound(spec, filepath.Join(r.s.DevDir, "nvidia-modeset")) {
		t.Fatal("a display's device was given")
	}
	if !slices.Equal(spec.SystemCalls, []string{"perf_event_open"}) {
		t.Fatalf("perf: %v", spec.SystemCalls)
	}
	owner, _ := user.Current()
	host := filepath.Join(owner.HomeDir, ".wayland-host")
	if !slices.Contains(spec.Binds, box.Bind{Source: sock, Target: host}) || !slices.Contains(spec.Env, "WAYLAND_DISPLAY="+host) {
		t.Fatalf("the display: %+v", spec)
	}
	// A start from a session with no display, or from one that is not a
	// socket, gives none, and says why.
	r.do(t, Request{Op: "stop", Agent: "alice"})
	resp := r.do(t, Request{Op: "start", Agent: "alice", Display: filepath.Join(r.folder, "not-a-socket")})
	if !resp.OK || !slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.Contains(w, "is not a socket") }) {
		t.Fatalf("a display that is not a socket: %+v", resp)
	}
	// In a running box the card comes and goes at once.
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gpu", Value: "true"})
	r.e.binds, u.calls = nil, nil
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "gpu", Value: "true"}); !resp.OK || !resp.Live {
		t.Fatalf("gpu on a running agent: %+v", resp)
	}
	want := []string{"+" + cards[0], "+" + cards[1], "+" + cards[2]}
	if !slices.Equal(r.e.binds, want) || !slices.Contains(u.calls, "systemctl set-property --runtime "+name.BoxUnit("alice")+" DeviceAllow="+cards[1]+" rw") {
		t.Fatalf("live: %v %v", r.e.binds, u.calls)
	}
	// A revoke covers each node with an empty file nothing may open.
	r.e.binds = nil
	cover := "+" + filepath.Join(r.s.RunDir, "inaccessible", "file")
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gpu", Value: "true"}); !resp.Live ||
		!slices.Equal(r.e.binds, []string{cover, cover, cover}) {
		t.Fatalf("live revoke: %+v %v", resp, r.e.binds)
	}
	// perf and the display wait for the next start.
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "perf", Value: "true"}); !resp.OK || resp.Live {
		t.Fatalf("perf on a running agent: %+v", resp)
	}
}

// A new agent needs a name of the program's form and an existing folder,
// and a running agent cannot be removed.
func TestNewChecksAndRemoveRefusesARunningAgent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	for _, c := range []struct{ agent, folder, want string }{
		{"a b", r.folder, "is not an agent name"},
		{"../x", r.folder, "is not an agent name"},
		{"2024", r.folder, "with at least one letter"},
		{"-x", r.folder, "beginning and ending with a letter or digit"},
		{"helper-", r.folder, "beginning and ending with a letter or digit"},
		{"21cmFAST", r.folder, `; "21cmfast" would do`},
		{"a23456789012345678901", r.folder, "up to 20"},
		{"alice", filepath.Join(r.folder, "missing"), "is not an absolute path to a folder"},
		{"alice", "relative", "is not an absolute path to a folder"},
	} {
		if resp := r.do(t, Request{Op: "new", Agent: c.agent, Folder: c.folder}); resp.OK || !strings.Contains(resp.Error, c.want) {
			t.Errorf("new %q %q: %+v", c.agent, c.folder, resp)
		}
	}
	// A name may begin with a digit.
	if resp := r.do(t, Request{Op: "new", Agent: "21cmfast", Folder: r.folder}); !resp.OK {
		t.Fatalf("new 21cmfast: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "grants", Agent: "21cmfast"}); !resp.OK {
		t.Fatalf("grants 21cmfast: %+v", resp)
	}
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "start", Agent: "alice"})
	if resp := r.do(t, Request{Op: "remove", Agent: "alice"}); resp.OK || !strings.Contains(resp.Error, "alice is running; stop it first") {
		t.Fatalf("removing a running agent: %+v", resp)
	}
}

// Removing an agent ends its start at boot, so that it does not fail at
// every boot, nor a new agent of the same name start unasked.
func TestRemovingAnAgentEndsItsStartAtBoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{}
	r.s.Units = u
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	if resp := r.do(t, Request{Op: "remove", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	want := "systemctl disable " + name.Unit(name.Name+"-agent", "alice")
	if !slices.Contains(u.calls, want) {
		t.Fatalf("no %q among %q", want, u.calls)
	}
}

// A granted ssh key with no public key file on the host is warned of at
// the start, which goes on.
func TestAMissingSSHKeyIsWarnedOf(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "ssh-key", Value: "nowhere"})
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	if !resp.OK || !slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.Contains(w, "the ssh key nowhere has no public key file") }) {
		t.Fatalf("%+v", resp)
	}
}

// The card's harder cases, as the box launcher's: a control file without
// a card is no card; a machine with no card starts the box and says so, and
// changes nothing in a running box; a refused allowance binds nothing; a
// revoke never touches the service's device list; perf revoked is gone at
// the next start; and sign and the display wait for the next start.
func TestTheCardsHarderCases(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`}
	r.s.Units = u
	r.s.DevDir = t.TempDir()
	os.WriteFile(filepath.Join(r.s.DevDir, "nvidiactl"), nil, 0o666)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "gpu", Value: "true"})
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "perf", Value: "true"})
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	spec := r.e.running[name.Machine("alice")]
	if !resp.OK || slices.ContainsFunc(spec.Binds, func(b box.Bind) bool { return strings.HasPrefix(b.Source, r.s.DevDir) }) ||
		!slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.Contains(w, "no NVIDIA device files") }) {
		t.Fatalf("a control file with no card: %+v %+v", resp, spec.Binds)
	}
	// No card: a grant to the running box changes nothing, and says so.
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gpu", Value: "true"})
	r.e.binds, u.calls = nil, nil
	resp = r.do(t, Request{Op: "grant", Agent: "alice", Kind: "gpu", Value: "true"})
	if !resp.OK || resp.Live || len(r.e.binds) > 0 || !slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.Contains(w, "no NVIDIA device files") }) {
		t.Fatalf("no card, running: %+v %v", resp, r.e.binds)
	}
	// A card whose allowance the service refuses is not bound at all.
	os.WriteFile(filepath.Join(r.s.DevDir, "nvidia0"), nil, 0o666)
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gpu", Value: "true"})
	u.failSetProperty = true
	r.e.binds = nil
	resp = r.do(t, Request{Op: "grant", Agent: "alice", Kind: "gpu", Value: "true"})
	if resp.Live || len(r.e.binds) > 0 || !slices.ContainsFunc(resp.Warnings, func(w string) bool { return strings.Contains(w, "refused the card's devices") }) {
		t.Fatalf("a refused allowance: %+v %v", resp, r.e.binds)
	}
	// A revoke never touches the service's own device list.
	u.failSetProperty, u.calls = false, nil
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gpu", Value: "true"})
	if slices.ContainsFunc(u.calls, func(c string) bool { return strings.Contains(c, "DeviceAllow") }) {
		t.Fatalf("the revoke touched the device list: %v", u.calls)
	}
	// sign and the display wait for the next start.
	for _, g := range [][2]string{{"sign", "yes"}, {"wayland", "true"}, {"perf", "true"}} {
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: g[0], Value: g[1]}); !resp.OK || resp.Live {
			t.Errorf("%s on a running agent: %+v", g[0], resp)
		}
	}
	// perf revoked is gone at the next start.
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "perf", Value: "true"})
	r.do(t, Request{Op: "stop", Agent: "alice"})
	r.do(t, Request{Op: "start", Agent: "alice"})
	if spec := r.e.running[name.Machine("alice")]; len(spec.SystemCalls) > 0 {
		t.Fatalf("perf after the revoke: %v", spec.SystemCalls)
	}
}

// Each start prepares OpenCode: a fresh password for the box and the
// bridge, the agent's own model token and model, read-only settings that pass
// the remote-access check, the standing context, and lasting state.
func TestStartPreparesOpenCode(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	dir := t.TempDir()
	tokens := filepath.Join(dir, "tokens")
	os.MkdirAll(tokens, 0o700)
	os.WriteFile(filepath.Join(tokens, "default"), []byte("default-token\n"), 0o600)
	os.WriteFile(filepath.Join(tokens, "bob"), []byte("bobs-token\n"), 0o600)
	r.s.Config = &config.Config{Owner: "@o:example.org", Model: config.Model{Endpoint: "https://m.example/v1", Name: "m",
		TokenFile: filepath.Join(tokens, "default")}, OpenCode: config.OpenCode{Version: "2.2.6", Binary: "/usr/bin/true"}}
	r.s.Supervisor = "/usr/bin/sleep"
	r.s.TokensDir = tokens
	r.s.Command = nil
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "new", Agent: "bob", Folder: r.folder, Model: "team-a/devstral"})
	// bob has his own token.
	ab := filepath.Join(r.s.StateDir, "agents", "bob", "agent.json")
	b, _ := os.ReadFile(ab)
	os.WriteFile(ab, []byte(strings.Replace(string(b), `"port"`, `"model_token": "bob", "port"`, 1)), 0o600)

	tokenOf := map[string]string{}
	modelOf := map[string]string{}
	ports := map[int]bool{}
	for _, agent := range []string{"alice", "bob"} {
		if resp := r.do(t, Request{Op: "start", Agent: agent}); !resp.OK {
			t.Fatalf("%s: %s", agent, resp.Error)
		}
		spec := r.e.running[name.Machine(agent)]
		run := filepath.Join(r.s.RunDir, "boxes", agent)
		pw, _ := os.ReadFile(filepath.Join(run, "secrets", "opencode-password"))
		bridgePw, _ := os.ReadFile(r.s.BridgePassword(agent))
		if len(pw) < 32 || string(pw) != string(bridgePw) {
			t.Fatalf("%s: passwords %q and %q", agent, pw, bridgePw)
		}
		tok, _ := os.ReadFile(filepath.Join(run, "secrets", "model-token"))
		tokenOf[agent] = string(tok)
		settings, _ := os.ReadFile(filepath.Join(run, "config", "opencode", "opencode.jsonc"))
		if err := opencode.CheckSettings(settings); err != nil || !strings.Contains(string(settings), "{file:"+boxSecrets+"/model-token}") {
			t.Fatalf("%s: settings %v\n%s", agent, err, settings)
		}
		var parsed struct{ Model string }
		json.Unmarshal(settings, &parsed)
		modelOf[agent] = parsed.Model
		standing, _ := os.ReadFile(filepath.Join(run, "config", "standing.md"))
		if !strings.Contains(string(standing), "@o:example.org") || !strings.Contains(string(standing), "matrix_reply") {
			t.Fatalf("standing context:\n%s", standing)
		}
		if spec.Command[0] != "/usr/bin/sleep" {
			t.Fatalf("command %v", spec.Command)
		}
		// The terminal interface's folder is the owner's alone, lasts in
		// the agent's record, and is the box's to write.
		terminal := filepath.Join(r.s.StateDir, "agents", agent, "terminal")
		if fi, err := os.Stat(terminal); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: the terminal's folder: %v %v", agent, fi, err)
		}
		if !slices.Contains(spec.Binds, box.Bind{Source: terminal, Target: box.Terminal}) ||
			!slices.Contains(spec.Env, "SUPERVISOR_TERMINAL_DIR="+box.Terminal) ||
			!slices.Contains(spec.Env, "SUPERVISOR_TERMINAL_RUN="+box.TerminalRun) {
			t.Fatalf("%s: the terminal's folder is not bound or named: %+v %v", agent, spec.Binds, spec.Env)
		}
		// The folder it runs in is inside, and no one may list it.
		if fi, err := os.Stat(filepath.Join(terminal, "run")); err != nil || fi.Mode().Perm() != box.TerminalRunMode {
			t.Fatalf("%s: the folder the terminal runs in: %v %v", agent, fi, err)
		}
		var port int
		for _, e := range spec.Env {
			if v, ok := strings.CutPrefix(e, "SUPERVISOR_PORT="); ok {
				port, _ = strconv.Atoi(v)
			}
		}
		if port < restrict.FirstPort || ports[port] {
			t.Fatalf("%s: port %d", agent, port)
		}
		ports[port] = true
		var cfgRO bool
		for _, b := range spec.Binds {
			if b.Target == boxConfig && b.ReadOnly {
				cfgRO = true
			}
		}
		if !cfgRO {
			t.Fatalf("%s: the settings are not read-only: %+v", agent, spec.Binds)
		}
	}
	if tokenOf["alice"] != "default-token" || tokenOf["bob"] != "bobs-token" {
		t.Fatalf("tokens %v", tokenOf)
	}
	if modelOf["alice"] != opencode.ProviderID+"/m" || modelOf["bob"] != opencode.ProviderID+"/team-a/devstral" {
		t.Fatalf("models %v", modelOf)
	}
}

// The bridge is pointed at the supervisor's socket, in a folder that only
// the owner and the bridge's group can enter, and a start whose port
// another program has taken moves the agent to another.
func TestTheBridgeIsGivenTheSupervisorsSocket(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Accounts = fakeAccounts{}
	r.s.Command = nil
	r.s.Supervisor, r.s.Restrict = "/usr/bin/true", "/usr/bin/true"
	bin := filepath.Join(t.TempDir(), "opencode")
	os.WriteFile(bin, nil, 0o755)
	r.s.Config = &config.Config{Owner: "@o:example.org", Model: config.Model{Endpoint: "https://m.example/v1", Name: "m"},
		OpenCode: config.OpenCode{Binary: bin}}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	a, _ := r.s.readAgent("alice")
	taken, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(a.Port))
	if err != nil {
		t.Skip(err)
	}
	defer taken.Close()
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	if !resp.OK || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], fmt.Sprintf("listens on port %d, which was alice's", a.Port)) {
		t.Fatalf("start %+v", resp)
	}
	moved, _ := r.s.readAgent("alice")
	if moved.Port == a.Port || moved.Port == 0 {
		t.Fatalf("its port is %d, and was %d", moved.Port, a.Port)
	}
	dir := r.s.serverDir("alice")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o710 {
		t.Fatalf("the socket's folder: %v %v", fi, err)
	}
	spec := r.e.running[name.Machine("alice")]
	if !slices.Contains(spec.Binds, box.Bind{Source: dir, Target: box.Server}) {
		t.Errorf("the folder is not in the box: %+v", spec.Binds)
	}
	for _, e := range []string{"SUPERVISOR_SERVER_SOCKET=" + box.Server + "/" + units.ServerSocketName,
		"SUPERVISOR_BRIDGE_UID=" + strconv.Itoa(os.Getuid()), "SUPERVISOR_PORT=" + strconv.Itoa(moved.Port)} {
		if !slices.Contains(spec.Env, e) {
			t.Errorf("no %s among %v", e, spec.Env)
		}
	}
	env, _ := os.ReadFile(filepath.Join(r.s.agentDir("alice"), "bridge.env"))
	for _, e := range []string{"BRIDGE_OPENCODE_SOCKET=" + filepath.Join(dir, units.ServerSocketName), "127.0.0.1:" + strconv.Itoa(moved.Port)} {
		if !strings.Contains(string(env), e+"\n") {
			t.Errorf("no %s in the bridge's settings:\n%s", e, env)
		}
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})
	r.do(t, Request{Op: "remove", Agent: "alice"})
	if _, err := os.Stat(dir); err == nil {
		t.Error("the folder outlives the agent")
	}
}

// Only the listed key holder commands, with plain arguments, may be run
// through the root service, and always as the agent's key holder account.
func TestKeyholderCommandsAreChecked(t *testing.T) {
	r := newRig(t)
	r.s.LibDir = "/usr/lib/x"
	argv, err := r.s.keyholderArgv("alice", []string{"verify", "@o:example.org"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"--uid=" + name.Name + "-k-alice", "--pipe", "LoadCredential=passphrase:",
		"/usr/lib/x/" + name.KeyHolder() + " verify @o:example.org"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	for _, bad := range [][]string{{"run"}, {"trust", "@o:x"}, {"verify"}, {"verify", "@o:x; rm -rf /"}, {"login", "u", "dev\nname"}} {
		if _, err := r.s.keyholderArgv("alice", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// fakeUnits answers systemctl and the key holder's whoami.
type fakeUnits struct {
	mu     sync.Mutex
	whoami string
	// of holds the answers of agents that have one of their own.
	of map[string]string
	// failSetProperty refuses every change to a running service.
	failSetProperty bool
	// journal is what a box's log holds.
	journal string
	calls   []string
	// addresses is what the judge's program finds for a host's name, and
	// failJudge makes a judge's service fail to start.
	addresses string
	failJudge bool
}

func (f *fakeUnits) Run(_ context.Context, argv ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(argv, " "))
	if argv[len(argv)-1] == "whoami" {
		for a, id := range f.of {
			if slices.Contains(argv, "--uid="+units.KeyHolderUser(a)) {
				return []byte("a log line\n" + id + "\n"), nil
			}
		}
		return []byte("a log line\n" + f.whoami + "\n"), nil
	}
	if argv[0] == "journalctl" {
		return []byte(f.journal), nil
	}
	if len(argv) > 2 && argv[len(argv)-2] == "addresses" {
		if f.addresses == "" {
			return []byte("looking up the host: no such host"), errors.New("exit status 1")
		}
		return []byte(f.addresses), nil
	}
	if f.failJudge && argv[0] == "systemd-run" && argv[len(argv)-1] == filepath.Join("/lib", name.Judge()) {
		return []byte("Failed to start transient service unit"), errors.New("exit status 1")
	}
	if f.failSetProperty && len(argv) > 1 && argv[1] == "set-property" {
		return []byte("Access denied"), errors.New("exit status 1")
	}
	return nil, nil
}

// A box that stops as soon as it starts is not reported as started: the
// start fails with the box's own reason, and the agent's key holder and
// bridge are stopped again.
func TestABoxThatStopsAtOnceIsNotStarted(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	why := name.Supervisor() + ": refusing to start OpenCode: the kernel's Landlock is not available"
	u := &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`,
		journal: "Started the box.\n" + why + ": \nMain process exited, code=exited, status=78/CONFIG\n"}
	r.s.Units = u
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.e.dies = true
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	if resp.OK || !strings.Contains(resp.Error, "alice stopped as soon as it started: "+why+";") ||
		!strings.Contains(resp.Error, "logs alice shows more") {
		t.Fatalf("the start: %+v", resp)
	}
	if !slices.ContainsFunc(u.calls, func(c string) bool { return strings.HasPrefix(c, "systemctl stop ") }) {
		t.Fatalf("the key holder and bridge were left running: %v", u.calls)
	}
	// With a log that says nothing, the failure still says what happened.
	u.journal = ""
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); resp.OK || !strings.Contains(resp.Error, "its log says nothing") {
		t.Fatalf("with an empty log: %+v", resp)
	}
	r.e.dies = false
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
}

// A new box is watched until it stops or its supervisor shows that it
// stays up, whichever is first. A sign left by the last run does not count.
func TestANewBoxIsWatchedUntilItShowsItStaysUp(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.StartCheck = time.Minute
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	sign := r.s.provedSign("alice")

	// The box stops a moment after starting, with the last run's sign there.
	if err := os.MkdirAll(filepath.Dir(sign), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(sign, nil, 0o600)
	r.e.diesAfter = 150 * time.Millisecond
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); resp.OK || !strings.Contains(resp.Error, "stopped as soon as it started") {
		t.Fatalf("a box that stopped after a moment: %+v", resp)
	}
	if _, err := os.Lstat(sign); err == nil {
		t.Fatal("the last run's sign was left")
	}

	// The box stays up and shows it: the start does not wait out the watch.
	r.e.diesAfter = 0
	time.AfterFunc(150*time.Millisecond, func() { os.WriteFile(sign, nil, 0o600) })
	began := time.Now()
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if took := time.Since(began); took > 20*time.Second {
		t.Fatalf("the start waited %s", took)
	}
}

// An agent whose key holder is not logged in, or has not compared emoji
// with the owner, is not started.
func TestStartRefusesAnAgentNotReady(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{}
	r.s.Units = u
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	for _, c := range []struct{ whoami, want string }{
		{"", "its key holder could not be asked"},
		{`{"logged_in":false,"owner":null}`, "not logged in to Matrix"},
		{`{"logged_in":true,"owner":null}`, "has not compared emoji"},
	} {
		u.whoami = c.whoami
		resp := r.do(t, Request{Op: "start", Agent: "alice"})
		if resp.OK || !strings.Contains(resp.Error, c.want) || !strings.Contains(resp.Error, "new alice") {
			t.Fatalf("%s: %+v", c.whoami, resp)
		}
		if len(r.e.running) != 0 {
			t.Fatal("the box started")
		}
	}
	u.whoami = `{"logged_in":true,"owner":"@o:example.org"}`
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if !slices.ContainsFunc(u.calls, func(c string) bool { return strings.HasPrefix(c, "systemctl start ") }) {
		t.Fatalf("the key holder and bridge were not started: %v", u.calls)
	}
}

// An identity that one agent confirmed by emoji is handed to another of the
// same owner, from one key holder's record to the other's: a caller names
// the agent, never a key. Nothing is handed on that was not confirmed, or
// between agents of different owners.
func TestAConfirmedIdentityIsHandedOn(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	key, old := strings.Repeat("k", 42)+"8", strings.Repeat("o", 42)+"8"
	said := func(owner, identity string) string {
		return fmt.Sprintf(`{"logged_in":true,"owner":%q,"identity":%q}`, owner, identity)
	}
	u := &fakeUnits{of: map[string]string{"alice": said("@o:example.org", key), "bob": said("@o:example.org", old),
		"carol": said("@else:example.org", old), "dan": `{"logged_in":true,"owner":null}`, "erin": said("@o:example.org", ""),
		"fay": said("@o:example.org", "../../etc/passwd")}}
	r.s.Units = u
	for a := range u.of {
		if resp := r.do(t, Request{Op: "new", Agent: a, Folder: t.TempDir()}); !resp.OK {
			t.Fatal(resp.Error)
		}
	}
	file := func(a string) string {
		b, _ := os.ReadFile(filepath.Join(r.s.agentDir(a), "identity"))
		return string(b)
	}
	if resp := r.do(t, Request{Op: "pass-on", Agent: "bob", Value: "alice"}); !resp.OK || !resp.Changed {
		t.Fatalf("handing on: %+v", resp)
	}
	if got := file("bob"); got != key+"\n" {
		t.Fatalf("bob was given %q", got)
	}
	if fi, err := os.Stat(filepath.Join(r.s.agentDir("bob"), "identity")); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("the file: %v %v", fi, err)
	}
	for _, c := range []struct{ to, from, want string }{
		{"carol", "alice", "carol belongs to @else:example.org, and alice to @o:example.org"},
		{"dan", "alice", "has not compared emoji with anyone yet"},
		{"bob", "erin", "erin has not recorded that it confirmed your identity"},
		{"bob", "fay", "fay has not recorded that it confirmed your identity"},
		{"bob", "nobody", "there is no agent called nobody"},
		{"nobody", "alice", "there is no agent called nobody"},
		{"alice", "alice", "cannot hand your identity to itself"},
		{"../bob", "alice", "agent"},
	} {
		if resp := r.do(t, Request{Op: "pass-on", Agent: c.to, Value: c.from}); resp.OK || !strings.Contains(resp.Error, c.want) {
			t.Errorf("from %s to %s: %+v, want %q", c.from, c.to, resp, c.want)
		}
	}
	if file("carol")+file("dan")+file("alice") != "" || file("bob") != key+"\n" {
		t.Error("a refusal wrote a file")
	}
	// An agent that has confirmed the same identity is left alone.
	u.of["bob"] = said("@o:example.org", key)
	if resp := r.do(t, Request{Op: "pass-on", Agent: "bob", Value: "alice"}); !resp.OK || resp.Changed {
		t.Fatalf("to one that has it: %+v", resp)
	}
}

// While a command is at work on an agent's keys, such as the comparison of
// emoji, the agent is not started, and no second command begins.
func TestAnAgentIsNotStartedDuringItsComparison(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Units = &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`}
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.s.atKeys.Store("alice", "verify")
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); resp.OK || !strings.Contains(resp.Error, "alice is comparing emoji with you; finish that first") {
		t.Fatalf("started during its comparison: %+v", resp)
	}
	here, there := net.Pipe()
	go r.s.streamKeyholder(context.Background(), there, bufio.NewReader(there), Request{Op: "keyholder", Agent: "alice", Args: []string{"verify", "@o:example.org"}})
	line, err := bufio.NewReader(here).ReadString('\n')
	if err != nil || !strings.Contains(line, "another command is at work on the keys of alice") {
		t.Fatalf("a second comparison: %q %v", line, err)
	}
	r.s.atKeys.Delete("alice")
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
}

// enable and disable switch the agent's boot unit, and status reports it.
func TestEnableAndDisable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{}
	r.s.Units = u
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	for _, op := range []string{"enable", "disable"} {
		if resp := r.do(t, Request{Op: op, Agent: "alice"}); !resp.OK {
			t.Fatal(resp.Error)
		}
		if want := "systemctl " + op + " " + units.AgentUnit("alice"); !slices.Contains(u.calls, want) {
			t.Fatalf("no %q in %v", want, u.calls)
		}
	}
	if resp := r.do(t, Request{Op: "enable", Agent: "nobody"}); resp.OK {
		t.Fatal("enabled an agent that does not exist")
	}
}

// fakeAccounts makes no accounts; every account is the test's own.
type fakeAccounts struct{}

func (fakeAccounts) Create(context.Context, string) error { return nil }
func (fakeAccounts) Remove(context.Context, string) error { return nil }
func (fakeAccounts) Lookup(string) (int, int, error)      { return os.Getuid(), os.Getgid(), nil }

// The key holder and the bridge can pass through the folders above their
// own, but not list them, and their own folders are theirs alone. Found in
// testing, where the key holder could not reach its store.
func TestTheServicesCanReachTheirFolders(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Accounts = fakeAccounts{}
	r.s.Config = &config.Config{Homeserver: "https://m.example", Model: config.Model{Name: "m"}}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(r.s.StateDir, "agents"):                        0o711,
		filepath.Join(r.s.StateDir, "agents", "alice"):               0o711,
		filepath.Join(r.s.StateDir, "agents", "alice", "keyholder"):  0o700,
		filepath.Join(r.s.StateDir, "agents", "alice", "bridge"):     0o700,
		filepath.Join(r.s.RunDir, "agents"):                          0o711,
		filepath.Join(r.s.RunDir, "agents", "alice"):                 0o711,
		filepath.Join(r.s.StateDir, "agents", "alice", "passphrase"): 0o400,
		filepath.Join(r.s.StateDir, "agents", "alice", "grants"):     0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, fi.Mode().Perm(), err, want)
		}
	}
	// The folders that files pass through, to the agent and from it, are
	// closed to others, and new files in them take the folder's group. The
	// key holder and the bridge are told theirs, and the box sees the inbox
	// read-only and the outbox to write.
	dir := filepath.Join(r.s.StateDir, "agents", "alice")
	for _, f := range []string{"files-in", "inbox", "outbox", "files-out"} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil || fi.Mode().Perm() != 0o770 || fi.Mode()&os.ModeSetgid == 0 {
			t.Errorf("%s: %v %v", f, fi.Mode(), err)
		}
	}
	kh, _ := os.ReadFile(filepath.Join(dir, "keyholder.env"))
	br, _ := os.ReadFile(filepath.Join(dir, "bridge.env"))
	if !strings.Contains(string(kh), "KEYHOLDER_FILES_DIR="+filepath.Join(dir, "files-in")+"\n") ||
		!strings.Contains(string(kh), "KEYHOLDER_MAX_FILE_BYTES=26214400\n") ||
		!strings.Contains(string(kh), "KEYHOLDER_SEND_DIR="+filepath.Join(dir, "files-out")+"\n") ||
		!strings.Contains(string(br), "BRIDGE_INBOX_DIR="+filepath.Join(dir, "inbox")+"\n") ||
		!strings.Contains(string(br), "BRIDGE_OUTBOX_DIR="+filepath.Join(dir, "outbox")+"\n") ||
		!strings.Contains(string(br), "BRIDGE_SEND_DIR="+filepath.Join(dir, "files-out")+"\n") ||
		!strings.Contains(string(br), "BRIDGE_SECRETS_FILE="+filepath.Join(dir, "leak-check")+"\n") {
		t.Errorf("settings:\n%s\n%s", kh, br)
	}
	a, _ := r.s.readAgent("alice")
	spec, _, err := r.s.spec(*a, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.Binds, box.Bind{Source: filepath.Join(dir, "inbox"), Target: box.Inbox, ReadOnly: true}) ||
		!slices.Contains(spec.Binds, box.Bind{Source: filepath.Join(dir, "outbox"), Target: box.Outbox}) {
		t.Errorf("the box does not see the inbox read-only and the outbox: %+v", spec.Binds)
	}
	// A speech-to-text endpoint's key is copied for the bridge alone, and
	// taken away again when the endpoint is.
	if strings.Contains(string(br), "BRIDGE_SPEECH_TOKEN_FILE") || !strings.Contains(string(br), "BRIDGE_SPEECH_ENDPOINT=\n") {
		t.Errorf("speech settings without an endpoint:\n%s", br)
	}
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte("speech-key\n"), 0o600)
	r.s.Config.Speech = config.Speech{Endpoint: "https://speech.example/v1", Model: "whisper", TokenFile: key}
	if err := r.s.setUpServices(context.Background(), *a); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(dir, "speech-token")
	br, _ = os.ReadFile(filepath.Join(dir, "bridge.env"))
	got, _ := os.ReadFile(copied)
	fi, _ := os.Stat(copied)
	if string(got) != "speech-key\n" || fi.Mode().Perm() != 0o440 ||
		!strings.Contains(string(br), "BRIDGE_SPEECH_ENDPOINT=https://speech.example/v1\nBRIDGE_SPEECH_MODEL=whisper\nBRIDGE_SPEECH_TOKEN_FILE="+copied+"\n") {
		t.Errorf("speech settings: key %q %v\n%s", got, fi.Mode(), br)
	}
	r.s.Config.Speech = config.Speech{}
	r.s.setUpServices(context.Background(), *a)
	if _, err := os.Stat(copied); err == nil {
		t.Error("the key stayed after the endpoint was taken out")
	}
}

// An account another agent uses is refused, whether written in full or by
// its local part; the account the homeserver reports is recorded.
func TestAnAccountIsUsedByOneAgent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "new", Agent: "bob", Folder: r.folder})
	if resp := r.do(t, Request{Op: "account", Kind: "set", Agent: "alice", Value: "@agent-one:example.org"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	for _, v := range []string{"@agent-one:example.org", "agent-one", "@Agent-One:example.org"} {
		resp := r.do(t, Request{Op: "account", Kind: "check", Agent: "bob", Value: v})
		if resp.OK || !strings.Contains(resp.Error, "already used by the agent alice") {
			t.Errorf("%s: %+v", v, resp)
		}
	}
	if resp := r.do(t, Request{Op: "account", Kind: "check", Agent: "bob", Value: "@agent-two:example.org"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "account", Kind: "check", Agent: "alice", Value: "@agent-one:example.org"}); !resp.OK {
		t.Fatalf("an agent's own account: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "account", Kind: "set", Agent: "bob", Value: "not an id"}); resp.OK {
		t.Fatal("recorded a malformed id")
	}
	a, _ := r.s.readAgent("alice")
	if a.Account != "@agent-one:example.org" || a.Port == 0 || a.Folder != r.folder {
		t.Fatalf("record %+v", a)
	}
}

// new takes an optional owner and model token: a malformed owner or a
// missing token is refused; both are recorded, and the owner is the one
// the standing context and status name.
func TestNewTakesAnOwnerAndAModelToken(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.TokensDir = t.TempDir()
	r.s.Config = &config.Config{Owner: "@installation:example.org", Model: config.Model{Name: "m"}}
	os.WriteFile(filepath.Join(r.s.TokensDir, "alices"), []byte("t\n"), 0o600)
	for _, bad := range []Request{
		{Op: "new", Agent: "alice", Folder: r.folder, Owner: "someone"},
		{Op: "new", Agent: "alice", Folder: r.folder, Token: "missing"},
	} {
		if resp := r.do(t, bad); resp.OK {
			t.Errorf("accepted %+v", bad)
		}
	}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder, Owner: "@other:example.org", Token: "alices"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	r.do(t, Request{Op: "new", Agent: "bob", Folder: t.TempDir()})
	a, _ := r.s.readAgent("alice")
	if a.Owner != "@other:example.org" || a.ModelToken != "alices" {
		t.Fatalf("record %+v", a)
	}
	if !strings.Contains(r.s.standing(*a), "@other:example.org") {
		t.Fatal("the standing context names another owner")
	}
	owners := map[string]string{}
	for _, st := range r.do(t, Request{Op: "status"}).Agents {
		owners[st.Name] = st.Owner
	}
	if owners["alice"] != "@other:example.org" || owners["bob"] != "@installation:example.org" {
		t.Fatalf("status owners %v", owners)
	}
}

// The rooms an agent stopped acting on are listed from its key holder's
// record, and only the digest the owner was shown is accepted.
func TestARoomChangeIsAcceptedByItsDigest(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	kh := filepath.Join(r.s.StateDir, "agents", "alice", "keyholder")
	os.MkdirAll(kh, 0o700)
	os.WriteFile(filepath.Join(kh, "suspended.json"), []byte(`{"!r:x": {"changes": "new members @s:x", "digest": "d1"}}`), 0o600)
	resp := r.do(t, Request{Op: "changes", Agent: "alice"})
	if len(resp.Changes) != 1 || resp.Changes[0].Changes != "new members @s:x" {
		t.Fatalf("changes %+v", resp)
	}
	if st := r.do(t, Request{Op: "status"}); st.Agents[0].Stopped != 1 {
		t.Fatalf("status %+v", st.Agents)
	}
	if resp := r.do(t, Request{Op: "accept", Agent: "alice", Value: "other"}); resp.OK {
		t.Fatal("accepted a digest the owner was not shown")
	}
	if resp := r.do(t, Request{Op: "accept", Agent: "alice", Value: "d1"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	b, _ := os.ReadFile(filepath.Join(r.s.StateDir, "agents", "alice", "accepted"))
	if string(b) != "!r:x d1\n" {
		t.Fatalf("accepted %q", b)
	}
}

// The key holder's self-check reaches status, and a check that has not run
// for three of its intervals while the key holder is active is late.
func TestStatusShowsTheSelfCheck(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if st := r.do(t, Request{Op: "status"}); st.Agents[0].SelfCheck != nil {
		t.Fatal("a self-check before any ran")
	}
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	r.s.Now = func() time.Time { return now }
	dir := filepath.Join(r.s.agentDir("alice"), "keyholder")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(checked time.Time) {
		t.Helper()
		report := fmt.Sprintf(`{"checked_at_ms":%d,"every_secs":600,"stuck_after_secs":900,"rooms":1,
			"stuck":[{"room":"!r:x","event_id":"$e","waited_secs":1200}],"missing":[],"missing_total":2,"error":null}`,
			checked.UnixMilli())
		if err := os.WriteFile(filepath.Join(dir, "audit.json"), []byte(report), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(now.Add(-5 * time.Minute))
	c := r.do(t, Request{Op: "status"}).Agents[0].SelfCheck
	if c == nil || len(c.Stuck) != 1 || c.Stuck[0].WaitedSecs != 1200 || c.MissingTotal != 2 || c.Late {
		t.Fatalf("self-check %+v", c)
	}
	if c := r.s.selfCheck("alice", "active"); c.Late {
		t.Fatal("late five minutes after a check")
	}
	write(now.Add(-32 * time.Minute))
	if c := r.s.selfCheck("alice", "active"); !c.Late {
		t.Fatal("not late 32 minutes after a check every 10 minutes")
	}
	if c := r.s.selfCheck("alice", "inactive"); c.Late {
		t.Fatal("late while the key holder is not running")
	}
	// A key holder that started after its last self-check has not yet had
	// time to make one: lateness runs from its start, which its version
	// file records.
	started := filepath.Join(dir, "version")
	os.WriteFile(started, []byte("1\n"), 0o644)
	os.Chtimes(started, now.Add(-time.Minute), now.Add(-time.Minute))
	if c := r.s.selfCheck("alice", "active"); c.Late {
		t.Fatal("late a minute after the key holder started")
	}
	os.Chtimes(started, now.Add(-40*time.Minute), now.Add(-40*time.Minute))
	if c := r.s.selfCheck("alice", "active"); !c.Late {
		t.Fatal("not late 32 minutes after a check, by a key holder started before it")
	}
}

// The box's view of its grants is written at its start (writeView, called
// from start) and rewritten at each grant change, beside its other secrets, with the grants and their states
// and never a value.
func TestTheBoxSeesItsGrants(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	// Tests start a stand-in command, not OpenCode, so they make the box's
	// secrets folder themselves, as setting up OpenCode does.
	if err := os.MkdirAll(filepath.Join(r.s.RunDir, "boxes", "alice", "secrets"), 0o750); err != nil {
		t.Fatal(err)
	}
	r.s.writeView("alice")
	view := filepath.Join(r.s.RunDir, "boxes", "alice", "secrets", ViewFile)
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(view)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// Its working folder is its first grant.
	if v := read(); !strings.Contains(v, "alice: what it may use") || !strings.Contains(v, "bind="+r.folder) {
		t.Fatalf("at the start: %s", v)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "token", Value: "absent"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if v := read(); !strings.Contains(v, "token=absent") || !strings.Contains(v, "missing") ||
		!strings.Contains(v[strings.Index(v, "grants:"):], "\n  token=absent\n") {
		t.Fatalf("after a grant: %s", v)
	}
}

// The owner limits an agent's memory and processors with a grant, one of each
// to an agent: at the start they are settings of the box's service,
// and on a running box systemd changes them at once; revoked, the limit is
// lifted.
func TestLimits(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	for _, v := range []string{"2G", "4G"} {
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "memory", Value: v}); !resp.OK {
			t.Fatal(resp.Error)
		}
	}
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "cpus", Value: "1.5"})
	gs := r.do(t, Request{Op: "grants", Agent: "alice"}).Grants
	if slices.Contains(gs, "memory=2G") || !slices.Contains(gs, "memory=4G") || !slices.Contains(gs, "cpus=1.5") {
		t.Fatalf("grants %v", gs)
	}
	a, err := r.s.readAgent("alice")
	if err != nil {
		t.Fatal(err)
	}
	spec, _, err := r.s.spec(*a, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.Properties, "MemoryMax=4G") || !slices.Contains(spec.Properties, "CPUQuota=150%") {
		t.Fatalf("properties %v", spec.Properties)
	}
	u := &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`}
	r.s.Units = u
	r.e.running[name.Machine("alice")] = box.Spec{}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "memory", Value: "1G"}); !resp.Live {
		t.Fatalf("not live: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "cpus", Value: "1.5"}); !resp.Live {
		t.Fatalf("revoke not live: %+v", resp)
	}
	unit := name.BoxUnit("alice")
	for _, want := range []string{"systemctl set-property --runtime " + unit + " MemoryMax=1G",
		"systemctl set-property --runtime " + unit + " CPUQuota="} {
		if !slices.Contains(u.calls, want) {
			t.Errorf("no %q in %v", want, u.calls)
		}
	}
}

// Each agent names its own model, since through a gateway the model's name
// decides which project pays; the installation's model is only a default,
// and without one an agent must name its own.
func TestAModelForEachAgent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Config = &config.Config{}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); resp.OK || !strings.Contains(resp.Error, "--model") {
		t.Fatalf("made an agent with no model: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder, Model: "two words"}); resp.OK {
		t.Fatal("accepted a model's name with a space")
	}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder, Model: "team-a/devstral"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	r.s.Config.Model.Name = "team-b/devstral"
	r.do(t, Request{Op: "new", Agent: "bob", Folder: t.TempDir()})
	models := map[string]string{}
	for _, st := range r.do(t, Request{Op: "status"}).Agents {
		models[st.Name] = st.Model
	}
	if models["alice"] != "team-a/devstral" || models["bob"] != "team-b/devstral" {
		t.Fatalf("status models %v", models)
	}
	if resp := r.do(t, Request{Op: "model", Agent: "bob"}); resp.Changed || resp.Model != "team-b/devstral" {
		t.Fatalf("asking: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "model", Agent: "bob", Value: "notes/or-gemma-4-31b-it"}); !resp.Changed {
		t.Fatalf("changing: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "model", Agent: "bob", Value: "bad\nname"}); resp.OK {
		t.Fatal("accepted a model's name over two lines")
	}
	if a, _ := r.s.readAgent("bob"); a.Model != "notes/or-gemma-4-31b-it" {
		t.Fatalf("record %+v", a)
	}
}

// An agent's status gives the versions its key holder and bridge recorded
// when they last started, so that an agent left running older programs
// after an upgrade can be named.
func TestStatusGivesThePartsVersions(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	for dir, v := range map[string]string{"keyholder": "0.2.4", "bridge": "0.2.5"} {
		os.MkdirAll(filepath.Join(r.s.agentDir("alice"), dir), 0o755)
		os.WriteFile(filepath.Join(r.s.agentDir("alice"), dir, "version"), []byte(v+"\n"), 0o644)
	}
	got := r.do(t, Request{Op: "status"}).Agents[0].Versions
	if got["key holder"] != "0.2.4" || got["bridge"] != "0.2.5" {
		t.Fatalf("versions %v", got)
	}
	if v := r.do(t, Request{Op: "version"}); !v.OK || v.Version == "" {
		t.Fatalf("version %+v", v)
	}
}

// A new name may begin with a digit, must begin and end with a letter or
// digit, as systemd-nspawn's host names must, and must hold a letter. A name
// refused for its capitals is offered in lower case. An existing agent's
// name is read under the looser earlier rule, so that it can be removed.
func TestAgentNames(t *testing.T) {
	for _, c := range []struct {
		name       string
		ok, known  bool
		suggestion string
	}{
		{"helper", true, true, ""}, {"21cmfast", true, true, ""}, {"a-b", true, true, ""},
		{"a2345678901234567890", true, true, ""},
		{"7", false, true, ""}, {"2024", false, true, ""}, {"helper-", false, true, ""},
		{"-x", false, false, ""}, {"a b", false, false, ""}, {"../x", false, false, ""},
		{"a23456789012345678901", false, false, ""},
		{"21cmFAST", false, false, `"21cmfast" would do`}, {"Helper-", false, false, ""},
	} {
		p := nameProblem(c.name)
		if (p == "") != c.ok || knownName.MatchString(c.name) != c.known ||
			(c.suggestion != "") != strings.Contains(p, "would do") || !strings.Contains(p, c.suggestion) {
			t.Errorf("%q: problem %q, known %v", c.name, p, knownName.MatchString(c.name))
		}
	}
}

// The bridge is told the agent's model at every start, so that it can move
// the conversation to a changed one.
func TestTheBridgeIsToldTheAgentsModel(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Accounts = fakeAccounts{}
	r.s.Config = &config.Config{Homeserver: "https://m.example", Model: config.Model{Name: "default"}}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder, Model: "team-a/first"}); !resp.OK {
		t.Fatalf("new: %+v", resp)
	}
	env := filepath.Join(r.s.StateDir, "agents", "alice", "bridge.env")
	if b, _ := os.ReadFile(env); !strings.Contains(string(b), "BRIDGE_MODEL=team-a/first\n") {
		t.Fatalf("after new:\n%s", b)
	}
	r.do(t, Request{Op: "model", Agent: "alice", Value: "team-a/second"})
	a, _ := r.s.readAgent("alice")
	if err := r.s.setUpServices(context.Background(), *a); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(env); !strings.Contains(string(b), "BRIDGE_MODEL=team-a/second\n") || !strings.Contains(string(b), "BRIDGE_PIN=\n") {
		t.Fatalf("after the model changed:\n%s", b)
	}
	// Its pin too, to name when a turn fails.
	a.Pin = &Pin{Service: OpenRouter, Hosts: []string{"coreweave"}, Precision: "int4"}
	if err := r.s.setUpServices(context.Background(), *a); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(env); !strings.Contains(string(b), "BRIDGE_PIN=coreweave at int4, through OpenRouter\n") {
		t.Fatalf("after the pin:\n%s", b)
	}
}

// A pin's words are checked as plain names, its record kept, and its
// service's own form written into OpenCode's settings at every start, on
// the agent's model alone.
func TestAPinIsKeptAndWrittenIntoTheSettings(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Config = &config.Config{Owner: "@o:example.org", Model: config.Model{Endpoint: "https://m.example/v1", Name: "m"},
		OpenCode: config.OpenCode{Version: "2.2.6", Binary: "/usr/bin/true"}}
	r.s.Supervisor = "/usr/bin/sleep"
	r.s.Command = nil
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder, Model: "team-a/kimi"})
	if resp := r.do(t, Request{Op: "pin", Agent: "alice"}); !resp.OK || resp.Pin != nil {
		t.Fatalf("an agent made afresh is pinned: %+v", resp)
	}
	for _, c := range []struct{ service, hosts, precision, want string }{
		{"together", "coreweave", "", "is not a service a pin can be for"},
		{"openrouter", "Core Weave", "", "is not a host's name"},
		{"openrouter", "", "", "is not a host's name"},
		{"openrouter", "coreweave,coreweave", "", "is named twice"},
		{"openrouter", "a,b,c,d,e,f,g,h,i", "", "at most 8 hosts"},
		{"openrouter", "coreweave", "int 4", "is not a precision"},
		{"openrouter", `coreweave","x`, "", "is not a host's name"},
		{"vercel", "novita", "fp8", "a precision cannot be chosen through Vercel"},
		{"vercel", "deepinfra/turbo", "", "only OpenRouter can choose"},
	} {
		if resp := r.do(t, Request{Op: "pin", Agent: "alice", Kind: c.service, Value: c.hosts, Precision: c.precision}); resp.OK ||
			!strings.Contains(resp.Error, c.want) {
			t.Errorf("pin %q %q %q: %+v", c.service, c.hosts, c.precision, resp)
		}
	}
	// Each agent is started once: a test cannot write again the files a
	// start leaves for root alone.
	settingsAtStart := func(agent string) map[string]any {
		t.Helper()
		if resp := r.do(t, Request{Op: "start", Agent: agent}); !resp.OK {
			t.Fatal(resp.Error)
		}
		b, _ := os.ReadFile(filepath.Join(r.s.RunDir, "boxes", agent, "config", "opencode", "opencode.jsonc"))
		if err := opencode.CheckSettings(b); err != nil {
			t.Fatalf("settings refused: %v\n%s", err, b)
		}
		var parsed struct {
			Providers map[string]struct {
				Models map[string]map[string]any
			}
		}
		json.Unmarshal(b, &parsed)
		return parsed.Providers[opencode.ProviderID].Models["team-a/kimi"]
	}
	resp := r.do(t, Request{Op: "pin", Agent: "alice", Kind: "openrouter", Value: "coreweave", Precision: "int4"})
	if !resp.OK || !resp.Changed || resp.Pin.String() != "coreweave at int4, through OpenRouter" {
		t.Fatalf("pin: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "pin", Agent: "alice", Kind: "openrouter", Value: "coreweave", Precision: "int4"}); !resp.OK || resp.Changed {
		t.Fatalf("the same pin again changed something: %+v", resp)
	}
	got, _ := json.Marshal(settingsAtStart("alice")["body"])
	if string(got) != `{"provider":{"allow_fallbacks":false,"only":["coreweave"],"order":["coreweave"],"quantizations":["int4"]}}` {
		t.Fatalf("OpenRouter's form: %s", got)
	}
	st := r.do(t, Request{Op: "status"})
	if len(st.Agents) != 1 || st.Agents[0].Pin != "coreweave at int4, through OpenRouter" {
		t.Fatalf("status: %+v", st.Agents)
	}
	r.do(t, Request{Op: "new", Agent: "bob", Folder: r.folder, Model: "team-a/kimi"})
	r.do(t, Request{Op: "pin", Agent: "bob", Kind: "vercel", Value: "novita,deepinfra"})
	got, _ = json.Marshal(settingsAtStart("bob")["body"])
	if string(got) != `{"providerOptions":{"gateway":{"only":["novita","deepinfra"],"order":["novita","deepinfra"]}}}` {
		t.Fatalf("Vercel's form: %s", got)
	}
	r.do(t, Request{Op: "new", Agent: "carol", Folder: r.folder, Model: "team-a/kimi"})
	r.do(t, Request{Op: "pin", Agent: "carol", Kind: "openrouter", Value: "parasail"})
	if resp := r.do(t, Request{Op: "pin", Agent: "carol", Kind: "off"}); !resp.OK || !resp.Changed || resp.Pin != nil {
		t.Fatalf("off: %+v", resp)
	}
	if body, ok := settingsAtStart("carol")["body"]; ok {
		t.Fatalf("the pin outlived off: %v", body)
	}
}

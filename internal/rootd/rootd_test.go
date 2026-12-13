package rootd

import (
	"context"
	"encoding/json"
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
	f.binds = append(f.binds, "+"+src)
	return nil
}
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
	// journal is what a box's log holds.
	journal string
	calls   []string
}

func (f *fakeUnits) Run(_ context.Context, argv ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(argv, " "))
	if argv[len(argv)-1] == "whoami" {
		return []byte("a log line\n" + f.whoami + "\n"), nil
	}
	if argv[0] == "journalctl" {
		return []byte(f.journal), nil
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
	spec, _, err := r.s.spec(*a)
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
	copied := filepath.Join(dir, "bridge", "speech-token")
	br, _ = os.ReadFile(filepath.Join(dir, "bridge.env"))
	got, _ := os.ReadFile(copied)
	fi, _ := os.Stat(copied)
	if string(got) != "speech-key\n" || fi.Mode().Perm() != 0o400 ||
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
	spec, _, err := r.s.spec(*a)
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

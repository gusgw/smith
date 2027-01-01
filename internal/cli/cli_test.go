package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"smith/internal/doctor"
	"smith/internal/version"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/internal/config"
	"smith/internal/creds"
	grantrec "smith/internal/grants"
	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/signing"
)

type fakeEngine struct {
	mu      sync.Mutex
	running map[string]bool
}

func (f *fakeEngine) Start(_ context.Context, s box.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running[s.Machine] = true
	return nil
}
func (f *fakeEngine) Stop(_ context.Context, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = map[string]bool{}
	return nil
}
func (f *fakeEngine) Running(_ context.Context, m string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running[m], nil
}
func (f *fakeEngine) Bind(context.Context, string, string, string, bool) error { return nil }
func (f *fakeEngine) BindExact(context.Context, string, string, string, bool) error {
	return nil
}
func (f *fakeEngine) Unbind(context.Context, string, string) error          { return nil }
func (f *fakeEngine) Mounted(context.Context, string, string) (bool, error) { return true, nil }

// env runs commands against a root service on a temporary socket.
func env(t *testing.T, input string) (*Env, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	sock := filepath.Join(dir, "root.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := &rootd.Server{Engine: &fakeEngine{running: map[string]bool{}}, StateDir: t.TempDir(), RunDir: t.TempDir(),
		GroupID: os.Getgid(), Command: func(rootd.Agent) []string { return []string{"/bin/true"} },
		InBox:  func(int32) bool { return false },
		Config: &config.Config{Model: config.Model{Name: "default-model"}},
		Users:  func(uid uint32) (*user.User, error) { return user.LookupId(strconv.FormatUint(uint64(uid), 10)) }}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, l)
	var out, errb bytes.Buffer
	return &Env{In: bufio.NewReader(strings.NewReader(input)), Out: &out, Err: &errb, Socket: sock,
		Config: filepath.Join(dir, "missing.toml"), Root: func() bool { return false }}, &out, &errb
}

func run(e *Env, args ...string) int { return Run(args, e) }

// Every error names what failed and what fixes it.
func TestErrorsSayWhatToDo(t *testing.T) {
	for _, c := range []struct {
		args []string
		want []string
		edit func(*Env)
	}{
		{[]string{"start", "alice"}, []string{"root service is not reachable", "setup"},
			func(e *Env) { e.Socket = "/nonexistent/root.sock" }},
		{[]string{"setup", "--homeserver", "https://m.example"}, []string{"must run as root", "sudo"}, nil},
		{[]string{"new"}, []string{"missing the agent's name", "new AGENT --folder"}, nil},
		{[]string{"new", "alice"}, []string{"missing --folder"}, nil},
		{[]string{"new", "alice", "--folder", "/tmp"}, []string{"does not exist; run setup", "To fix it: run sudo"}, nil},
		{[]string{"start"}, []string{"missing the agent's name"}, nil},
		{[]string{"start", "nobody"}, []string{"there is no agent called nobody"}, nil},
		{[]string{"grant", "alice", "room"}, []string{"missing AGENT KIND VALUE"}, nil},
		{[]string{"new", "alice", "--frobnicate"}, []string{"flag provided but not defined: -frobnicate"}, nil},
		{[]string{"new", "alice", "--folder"}, []string{"flag needs an argument: -folder"}, nil},
		{[]string{"remove", "nobody"}, []string{"there is no agent called nobody"}, nil},
	} {
		e, _, errb := env(t, "")
		if c.edit != nil {
			c.edit(e)
		}
		if code := run(e, c.args...); code == 0 {
			t.Errorf("%v succeeded", c.args)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(errb.String(), w) {
				t.Errorf("%v: %q lacks %q", c.args, errb.String(), w)
			}
		}
	}
}

func TestStartStopStatusAndGrants(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, errb := env(t, "")
	folder := t.TempDir()
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		args []string
		want string
	}{
		{[]string{"status"}, "alice                stopped   " + folder + " (default-model, "},
		{[]string{"model", "alice"}, "alice uses default-model."},
		{[]string{"model", "alice", "team-a/devstral"}, "alice will use team-a/devstral from its next start"},
		{[]string{"status"}, "(team-a/devstral, "},
		{[]string{"pin", "alice"}, "alice's model is not pinned."},
		{[]string{"pin", "alice", "openrouter", "coreweave", "int4"}, "alice's model will be pinned to coreweave at int4, through OpenRouter from its next start: " + name.Command() + " restart alice."},
		{[]string{"pin", "alice"}, "alice's model is pinned to coreweave at int4, through OpenRouter."},
		{[]string{"status"}, "(team-a/devstral pinned to coreweave at int4, through OpenRouter, "},
		{[]string{"pin", "alice", "off"}, "alice's model will no longer be pinned from its next start"},
		{[]string{"start", "alice"}, "alice started."},
		{[]string{"status"}, "alice                running"},
		{[]string{"restart", "alice"}, "alice stopped.\nalice started."},
		{[]string{"grant", "alice", "room", "!abc:example.org"}, "Done; it applies now."},
		{[]string{"grant", "alice", "room", "!abc:example.org"}, "already has room=!abc:example.org; nothing changed."},
		{[]string{"grants", "alice"}, "room=!abc:example.org"},
		{[]string{"stop", "alice"}, "alice stopped."},
		{[]string{"stop", "alice"}, "alice was not running."},
		{[]string{"remove", "alice"}, "alice is removed. Its device could not be signed out"},
		{[]string{"status"}, "No agents yet."},
	}
	for _, s := range steps {
		out.Reset()
		errb.Reset()
		if code := run(e, s.args...); code != 0 {
			t.Fatalf("%v: %s", s.args, errb.String())
		}
		if !strings.Contains(out.String(), s.want) {
			t.Fatalf("%v: %q lacks %q", s.args, out.String(), s.want)
		}
	}
}

func TestUsage(t *testing.T) {
	e, out, errb := env(t, "")
	if run(e) != 2 || !strings.Contains(errb.String(), name.Command()+" new AGENT") {
		t.Fatalf("no usage: %q", errb.String())
	}
	if run(e, "help") != 0 || !strings.Contains(out.String(), "grant AGENT KIND VALUE") {
		t.Fatalf("help: %q", out.String())
	}
	for _, kind := range grantrec.Kinds {
		if !regexp.MustCompile(`(?m)^  (` + kind + ` |.*\| ` + kind + ` )`).MatchString(out.String()) {
			t.Errorf("help does not name the grant %s", kind)
		}
	}
	for _, cmd := range []string{"setup", "new", "model", "pin", "start", "stop", "restart", "status", "logs", "attach", "shell", "verify",
		"accept", "enable", "disable", "grant", "revoke", "grants", "bundles", "profile", "creds", "keys", "doctor", "remove", "export", "import"} {
		if !strings.Contains(out.String(), " "+cmd+" ") && !strings.Contains(out.String(), " "+cmd+"\n") {
			t.Errorf("help does not name the command %s", cmd)
		}
	}
}

// The owner's ssh filter follows the agent: started, stopped, enabled and
// disabled with it, and stopped for good when it is removed; as root, at
// boot, it is left alone.
func TestTheSSHFilterFollowsTheAgent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, _, errb := env(t, "")
	var calls []string
	e.UserCtl = func(args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return nil, nil
	}
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"start", "stop"} {
		if run(e, op, "alice") != 0 {
			t.Fatalf("%s: %s", op, errb.String())
		}
	}
	run(e, "remove", "alice")
	unit := name.SSHFilter() + "@alice.service"
	want := []string{"daemon-reload", "start " + unit, "stop " + unit, "disable --now " + unit}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %v, want %v", calls, want)
	}
	calls = nil
	e.Root = func() bool { return true }
	sshFilter(e, "alice", "start")
	if len(calls) != 0 {
		t.Fatalf("as root: %v", calls)
	}
}

// attach refuses without a terminal, and refuses a socket whose other end
// is not inside the agent's box, as one planted in the shared folder would
// be.
func TestAttachChecksItsTerminalAndItsPeer(t *testing.T) {
	e, _, errb := env(t, "")
	sock := boxService(t, e, nil)
	if run(e, "attach", "alice") == 0 || !strings.Contains(errb.String(), "attach needs a terminal") {
		t.Fatalf("without a terminal: %q", errb.String())
	}
	// An agent that does not run is said to, before any terminal is asked
	// for.
	errb.Reset()
	os.Remove(sock)
	if run(e, "attach", "alice") == 0 || !strings.Contains(errb.String(), "alice is not running") ||
		!strings.Contains(errb.String(), "start alice") {
		t.Fatalf("not running: %q", errb.String())
	}
	dir, _ := os.MkdirTemp("", "att-")
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "a.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			defer c.Close()
			time.Sleep(time.Second)
		}
	}()
	c, err := net.Dial("unix", filepath.Join(dir, "a.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := peerInBox(c.(*net.UnixConn), "alice"); err == nil || !strings.Contains(err.Error(), "is not in alice's box") {
		t.Fatalf("a peer outside the box: %v", err)
	}
}

// keys prints each agent's own signing key, and says how to have one when
// no agent has.
func TestKeysPrintsEachAgentsSigningKey(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, _ := env(t, "")
	dirs := t.TempDir()
	e.SigningDir = func(agent string) string { return filepath.Join(dirs, agent) }
	for _, a := range []string{"alice", "bob"} {
		if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: a, Folder: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
	}
	if run(e, "keys") != 0 || !strings.Contains(out.String(), "No agent has a signing key") ||
		!strings.Contains(out.String(), "grant AGENT sign yes") {
		t.Fatalf("with no key: %q", out.String())
	}
	line, err := signing.Make(filepath.Join(dirs, "bob"), "bob's key")
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if run(e, "keys") != 0 || out.String() != "bob: "+strings.TrimSpace(line)+"\n" {
		t.Fatalf("with bob's key: %q", out.String())
	}
}

// shell, like attach, needs a terminal and refuses root, saying how it
// was asked for.
func TestShellNeedsATerminalAndTheOwner(t *testing.T) {
	e, _, errb := env(t, "")
	boxService(t, e, nil)
	if run(e, "shell", "alice") == 0 || !strings.Contains(errb.String(), "shell needs a terminal") ||
		!strings.Contains(errb.String(), "shell alice -- COMMAND") {
		t.Fatalf("without a terminal: %q", errb.String())
	}
	errb.Reset()
	e.Root = func() bool { return true }
	if run(e, "shell", "alice") == 0 || !strings.Contains(errb.String(), "shell as the owner, not as root") ||
		!strings.Contains(errb.String(), "shell alice without sudo") {
		t.Fatalf("as root: %q", errb.String())
	}
}

// boxService stands in for an agent's terminal service, with the box's
// own attach server, and returns its socket. runs are the commands it can
// run, by program.
func boxService(t *testing.T, e *Env, runs map[string]func([]string) *exec.Cmd) string {
	t.Helper()
	dir, _ := os.MkdirTemp("", "box-")
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "attach.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &attach.Server{Command: func(string) *exec.Cmd { return exec.Command("true") },
		Programs: map[string]func(string) *exec.Cmd{"shell": func(string) *exec.Cmd { return exec.Command("true") }},
		Runs:     runs, Log: t.Logf}
	go s.Serve(l)
	e.AttachSocket = func(string) string { return sock }
	e.PeerCheck = func(*net.UnixConn, string) error { return nil }
	return sock
}

// shell AGENT -- COMMAND runs one command in the box without a terminal:
// this command's input reaches it, its output and its errors come back
// apart, and this command ends with its exit status. Without words after
// -- it is refused.
func TestShellRunsOneCommandInTheBox(t *testing.T) {
	e, out, errb := env(t, "")
	var got []string
	boxService(t, e, map[string]func([]string) *exec.Cmd{"shell": func(args []string) *exec.Cmd {
		got = args
		return exec.Command("sh", "-c", `read line; echo "out: $line"; echo "err: $1" >&2; exit 7`, "sh", args[len(args)-1])
	}})
	e.Stdin = strings.NewReader("typed in\n")
	if code := run(e, "shell", "alice", "--", "make", "a word"); code != 7 {
		t.Fatalf("exit status %d; out %q err %q", code, out.String(), errb.String())
	}
	if !slices.Equal(got, []string{"make", "a word"}) || out.String() != "out: typed in\n" || errb.String() != "err: a word\n" {
		t.Fatalf("words %q, out %q, err %q", got, out.String(), errb.String())
	}
	errb.Reset()
	if run(e, "shell", "alice", "--") == 0 || !strings.Contains(errb.String(), "a command for the box comes after --") {
		t.Fatalf("no command: %q", errb.String())
	}
	// A box that cannot run commands says so.
	errb.Reset()
	boxService(t, e, nil)
	if run(e, "shell", "alice", "--", "true") != 1 || !strings.Contains(errb.String(), "cannot run a command") {
		t.Fatalf("a box that cannot run one: %q", errb.String())
	}
}

func TestPowerWarning(t *testing.T) {
	for _, c := range []struct {
		level any
		warn  string
	}{{float64(0), ""}, {float64(49), ""}, {float64(50), "power level 50"}, {float64(100), "power level 100"}, {"creator", "cannot be lowered"}} {
		w := powerWarning(c.level)
		if (c.warn == "") != (w == "") || !strings.Contains(w, c.warn) {
			t.Errorf("%v: %q", c.level, w)
		}
	}
}

// The status line names what the self-check found wrong, and nothing when
// all is well.
func TestSelfCheckText(t *testing.T) {
	ok := rootd.AgentStatus{Name: "a", SelfCheck: &rootd.SelfCheck{CheckedAtMS: 1}}
	if got := selfCheckText(ok); got != "" {
		t.Fatalf("all well: %q", got)
	}
	stuck := rootd.AgentStatus{Name: "a", SelfCheck: &rootd.SelfCheck{
		Stuck: []rootd.SelfCheckFound{{WaitedSecs: 1500}, {WaitedSecs: 600}}, MissingTotal: 1}}
	if got := selfCheckText(stuck); !strings.Contains(got, "2 message(s) not yet delivered after 25 min") ||
		!strings.Contains(got, "1 missing message(s) in all") {
		t.Fatalf("stuck: %q", got)
	}
	late := rootd.AgentStatus{Name: "a", SelfCheck: &rootd.SelfCheck{Late: true, Stuck: stuck.SelfCheck.Stuck}}
	if got := selfCheckText(late); !strings.Contains(got, "self-check has not run since") {
		t.Fatalf("late: %q", got)
	}
}

// The creds command on the host says of each grant whether it is in order, never
// with a value; with no agent it gives a line for each, as box creds.
func TestCredsOnTheHost(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(home, "no-agent.sock"))
	t.Setenv("XDG_RUNTIME_DIR", home)
	e, out, errb := env(t, "")
	folder, shared := t.TempDir(), t.TempDir()
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	tokens := filepath.Join(home, ".config", name.Name, "tokens")
	os.MkdirAll(tokens, 0o700)
	os.WriteFile(filepath.Join(tokens, "search"), []byte("SECRET"), 0o600)
	for _, g := range [][2]string{{"bind", shared + ":ro"}, {"token", "search"}, {"env", "API=token:other"}} {
		if code := run(e, "grant", "alice", g[0], g[1]); code != 0 {
			t.Fatalf("grant %v: %s", g, errb.String())
		}
	}
	out.Reset()
	if code := run(e, "creds", "alice"); code != 0 {
		t.Fatalf("creds: %s", errb.String())
	}
	for _, want := range []string{"alice (stopped): what it may use", "bind=" + shared + ":ro", "read-only",
		"token=search", "ok", "env=API=token:other", "missing", "only the keys above"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("creds lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "SECRET") {
		t.Fatalf("a value is shown:\n%s", out.String())
	}
	out.Reset()
	if code := run(e, "creds"); code != 0 || !strings.Contains(out.String(), "alice") ||
		!strings.Contains(out.String(), "env=API=token:other (missing)") {
		t.Fatalf("creds for all: %d %s %s", code, out.String(), errb.String())
	}
}

// Inside the box, the creds command prints the host's view of the box, then what
// works in the box itself, again without values, as box-creds.
func TestCredsInTheBox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("API", "SECRET")
	tokens := filepath.Join(home, ".config", name.Name, "tokens")
	os.MkdirAll(tokens, 0o700)
	os.WriteFile(filepath.Join(tokens, "search"), []byte("SECRET"), 0o600)
	view := filepath.Join(t.TempDir(), "creds")
	os.WriteFile(view, []byte("# Written by the root service at noon.\n"+
		"alice: what it may use, as the host recorded it\n"+
		"  token=search                       ok       ~/.config/x/tokens/search, read-only\n"+
		"grants:\n  token=search\n  env=API=token:search\n  env=GONE=token:search\n  gpu=true\n"), 0o644)
	creds.DevDir = t.TempDir()
	t.Cleanup(func() { creds.DevDir = "/dev" })
	saved := boxView
	boxView = view
	t.Cleanup(func() { boxView = saved })
	e, out, errb := env(t, "")
	e.Socket = filepath.Join(home, "none.sock") // no root service in a box
	if code := run(e, "creds"); code != 0 {
		t.Fatalf("creds in the box: %s", errb.String())
	}
	for _, want := range []string{"alice: what it may use, as the host recorded it", "Live checks, in this box:",
		"ssh agent: no socket", "token file readable", "API is set (value not shown)", "GONE is NOT set",
		"the card's device files are NOT here"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("creds in the box lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "SECRET") || strings.Contains(out.String(), "Written by") || strings.Contains(out.String(), "grants:") {
		t.Fatalf("shows what it should not:\n%s", out.String())
	}
}

// bundleHome makes a home with tokens and bundles, as the owner's.
func bundleHome(t *testing.T, files map[string]string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(home, "no-agent.sock"))
	t.Setenv("XDG_RUNTIME_DIR", home)
	for rel, text := range files {
		p := filepath.Join(home, ".config", name.Name, rel)
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// A bundle is granted whole or not at all: with a source missing, nothing,
// and its make= line says how to make it; whole, every line, held in full in
// creds; revoked, exactly its lines.
func TestBundlesAreGrantedWholeOrNotAtAll(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	bundleHome(t, map[string]string{
		"tokens/forge-alice": "SECRET",
		"bundles/forge":      "# forge: the forge's token\ntoken=forge-%NAME%\nenv=FORGE=token:forge-%NAME%\n",
		"bundles/cloud":      "token=forge-%NAME%\ntoken=absent\nmake=put the token at ~/.config/x/tokens/absent\n",
	})
	e, out, errb := env(t, "")
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	grantsOf := func() string {
		resp, err := rootd.Call(e.Socket, rootd.Request{Op: "grants", Agent: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(resp.Grants, " ")
	}
	if code := run(e, "grant", "alice", "bundle", "cloud"); code == 0 || !strings.Contains(out.String(), "MISSING token=absent") ||
		!strings.Contains(errb.String(), "nothing granted") || !strings.Contains(errb.String(), "To fix it: put the token at") {
		t.Fatalf("a bundle with a missing source: %d %s %s", code, out.String(), errb.String())
	}
	if strings.Contains(grantsOf(), "token=") {
		t.Fatalf("granted part of a bundle: %s", grantsOf())
	}
	out.Reset()
	if code := run(e, "grant", "alice", "bundle", "forge"); code != 0 || !strings.Contains(out.String(), "granted token=forge-alice") {
		t.Fatalf("a whole bundle: %d %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	if run(e, "creds", "alice"); !strings.Contains(out.String(), "Bundles held in full: forge") {
		t.Fatalf("creds: %s", out.String())
	}
	out.Reset()
	if run(e, "bundles"); !strings.Contains(out.String(), "forge") || !strings.Contains(out.String(), "the forge's token") {
		t.Fatalf("bundles: %s", out.String())
	}
	out.Reset()
	if code := run(e, "revoke", "alice", "bundle", "forge"); code != 0 || strings.Contains(grantsOf(), "forge-alice") {
		t.Fatalf("revoking a bundle: %d %s, left %s", code, out.String(), grantsOf())
	}
}

// A profile adds its grants and its bundles' lines; with --replace it also
// revokes the rest, but never the agent's folder or rooms; an admin line, an
// unknown kind or a missing source changes nothing.
func TestProfiles(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	home := bundleHome(t, map[string]string{
		"tokens/forge-alice": "SECRET",
		"tokens/old":         "SECRET",
		"bundles/forge":      "token=forge-%NAME%\n",
		"profiles/alice":     "# alice's grants\nbundle=forge\nenv=API=token:forge-%NAME%\n",
	})
	e, out, errb := env(t, "")
	folder := t.TempDir()
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	for _, g := range [][2]string{{"room", "!r:example.org"}, {"token", "old"}} {
		if code := run(e, "grant", "alice", g[0], g[1]); code != 0 {
			t.Fatal(errb.String())
		}
	}
	grantsOf := func() string {
		resp, _ := rootd.Call(e.Socket, rootd.Request{Op: "grants", Agent: "alice"})
		return strings.Join(resp.Grants, " ")
	}
	if code := run(e, "profile", "alice"); code != 0 || !strings.Contains(out.String(), "Profile installed for alice") {
		t.Fatalf("profile: %d %s %s", code, out.String(), errb.String())
	}
	if g := grantsOf(); !strings.Contains(g, "token=forge-alice") || !strings.Contains(g, "env=API=token:forge-alice") || !strings.Contains(g, "token=old") {
		t.Fatalf("after adding: %s", g)
	}
	if code := run(e, "profile", "alice", "--replace"); code != 0 {
		t.Fatalf("--replace: %s", errb.String())
	}
	if g := grantsOf(); strings.Contains(g, "token=old") || !strings.Contains(g, "bind="+folder) || !strings.Contains(g, "room=!r:example.org") {
		t.Fatalf("after --replace: %s", g)
	}
	before := grantsOf()
	for _, bad := range []struct{ text, want string }{
		{"admin=true\n", "no privileged mode"},
		{"frobnicate=true\n", "unknown kind"},
		{"token=absent\n", "MISSING"},
	} {
		p := filepath.Join(home, "bad.profile")
		os.WriteFile(p, []byte("token=forge-alice\n"+bad.text), 0o600)
		out.Reset()
		errb.Reset()
		if code := run(e, "profile", "alice", p, "--replace"); code == 0 || !strings.Contains(out.String()+errb.String(), bad.want) {
			t.Errorf("%q: %d %s %s", bad.text, code, out.String(), errb.String())
		}
		if grantsOf() != before {
			t.Errorf("%q changed the grants: %s", bad.text, grantsOf())
		}
	}
}

// In a profile, as in the box launcher's, ~/ in a bind or a hide is the
// owner's home; gpu=true where the machine has no card is refused, changing
// nothing, while perf the kernel refuses is only a note.
func TestProfilesAndTheCardAndPerf(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	home := bundleHome(t, nil)
	e, out, errb := env(t, "")
	folder := filepath.Join(home, "work")
	os.MkdirAll(folder, 0o700)
	os.WriteFile(filepath.Join(folder, "notes"), nil, 0o600)
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	creds.DevDir, creds.PerfParanoidFile = t.TempDir(), filepath.Join(t.TempDir(), "paranoid")
	t.Cleanup(func() { creds.DevDir, creds.PerfParanoidFile = "/dev", "/proc/sys/kernel/perf_event_paranoid" })
	os.WriteFile(creds.PerfParanoidFile, []byte("3\n"), 0o644)
	grantsOf := func() string {
		resp, _ := rootd.Call(e.Socket, rootd.Request{Op: "grants", Agent: "alice"})
		return strings.Join(resp.Grants, " ")
	}
	p := filepath.Join(home, "p")
	os.WriteFile(p, []byte("hide=~/work/notes\nperf=true\n"), 0o600)
	if code := run(e, "profile", "alice", p); code != 0 || !strings.Contains(out.String(), "note: perf=true") {
		t.Fatalf("perf refused by the kernel: %d %s %s", code, out.String(), errb.String())
	}
	if g := grantsOf(); !strings.Contains(g, "hide="+filepath.Join(folder, "notes")) || !strings.Contains(g, "perf=true") {
		t.Fatalf("after the profile: %s", g)
	}
	before := grantsOf()
	os.WriteFile(p, []byte("token=absent-anyway\ngpu=true\n"), 0o600)
	out.Reset()
	if code := run(e, "profile", "alice", p); code == 0 || !strings.Contains(out.String(), "MISSING gpu=true: no NVIDIA device files") ||
		grantsOf() != before {
		t.Fatalf("gpu with no card: %d %s %s", code, out.String(), grantsOf())
	}
}

// If the root service refuses a line of a bundle, the lines granted before
// it are taken back, so that a bundle is applied whole or not at all.
func TestABundleRefusedPartWayIsTakenBack(t *testing.T) {
	bundleHome(t, map[string]string{
		"tokens/one": "SECRET", "tokens/two": "SECRET",
		"bundles/pair": "token=one\ntoken=two\n",
	})
	sock := filepath.Join(t.TempDir(), "root.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var seen []string
	var mu sync.Mutex
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var r rootd.Request
			json.NewDecoder(c).Decode(&r)
			mu.Lock()
			seen = append(seen, r.Op+" "+r.Kind+"="+r.Value)
			mu.Unlock()
			resp := rootd.Response{OK: true, Changed: true}
			if r.Op == "grant" && r.Value == "two" {
				resp = rootd.Response{Error: "refused for the test"}
			}
			json.NewEncoder(c).Encode(resp)
			c.Close()
		}
	}()
	var out, errb bytes.Buffer
	e := &Env{In: bufio.NewReader(strings.NewReader("")), Out: &out, Err: &errb, Socket: sock, Root: func() bool { return false }}
	if code := run(e, "grant", "alice", "bundle", "pair"); code == 0 || !strings.Contains(errb.String(), "taken back") {
		t.Fatalf("%d %s %s", code, out.String(), errb.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"grant token=one", "grant token=two", "revoke token=one"}; !slices.Equal(seen, want) {
		t.Fatalf("requests %v, want %v", seen, want)
	}
}

// With the homeserver's registration secret, new makes the agent's account
// and shows the password it chose once; an account that exists already
// is left to the owner's password.
func TestNewMakesTheAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_synapse/admin/v1/register":
			if r.Method == http.MethodGet {
				w.Write([]byte(`{"nonce":"n"}`))
				return
			}
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			if b["username"] == "taken" {
				w.WriteHeader(400)
				w.Write([]byte(`{"errcode":"M_USER_IN_USE"}`))
				return
			}
			fmt.Fprintf(w, `{"user_id":"@%s:example.org","access_token":"t"}`, b["username"])
		default:
			w.Write([]byte("{}"))
		}
	}))
	defer srv.Close()
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("registration_shared_secret: \"s\"\n"), 0o600)
	e, out, _ := env(t, "")
	pw, err := makeAccount(e, srv.URL, secret, "@agent.budget:example.org")
	if err != nil || len(pw) != 32 || !strings.Contains(out.String(), "Made the account @agent.budget:example.org") ||
		!strings.Contains(out.String(), pw) {
		t.Fatalf("%q %v\n%s", pw, err, out)
	}
	if pw, err := makeAccount(e, srv.URL, secret, "@taken:example.org"); pw != "" || err != nil || !strings.Contains(out.String(), "exists already") {
		t.Fatalf("an account in use: %q %v", pw, err)
	}
	if _, err := makeAccount(e, srv.URL, secret, "@agent:elsewhere.org"); err == nil || !strings.Contains(err.Error(), "not @agent:elsewhere.org") {
		t.Fatalf("another server's name: %v", err)
	}
	if _, err := makeAccount(e, srv.URL, secret, "@agent.21cmFAST:example.org"); err == nil || !strings.Contains(err.Error(), "no capital letters") ||
		!strings.Contains(err.Error(), "--account @agent.21cmfast:example.org") {
		t.Fatalf("a name with capitals: %v", err)
	}
}

// An account given with capitals logs in, because the homeserver ignores
// them there, but Element finds it only by the homeserver's own spelling:
// new says which that is, as it logs in and where the owner needs it.
func TestNewSaysHowTheHomeserverSpellsTheAccount(t *testing.T) {
	const real = "@agent.21cmfast:example.org"
	for _, c := range []struct {
		given   string
		respelt bool
	}{{"@agent.21cmFAST:example.org", true}, {real, false}} {
		e, out, errb := env(t, "y\n")
		doctorConfig(t, e)
		e.Password = func(string) (string, error) { return "pw", nil }
		e.Socket = filepath.Join(t.TempDir(), "s")
		l, err := net.Listen("unix", e.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		// A root service that agrees to everything, and a key holder that
		// logs in, finds the owner's invitation, and is verified already.
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				var r rootd.Request
				in := bufio.NewReader(conn)
				line, _ := in.ReadBytes('\n')
				json.Unmarshal(line, &r)
				if r.Op != "keyholder" {
					json.NewEncoder(conn).Encode(rootd.Response{OK: true, Changed: true})
					conn.Close()
					continue
				}
				switch r.Args[0] {
				case "whoami":
					fmt.Fprintln(conn, `{"logged_in":false,"owner":"@owner:example.org"}`)
				case "login":
					in.ReadBytes('\n') // the password
					fmt.Fprintf(conn, `{"user_id":%q,"device_id":"D","recovery_key":"k"}`+"\n", real)
				case "invites":
					fmt.Fprintln(conn, `{"room":"!r:example.org","from_owner":true,"encrypted":"yes"}`)
				}
				fmt.Fprintln(conn, `{"type":"exit","code":0}`)
				conn.Close()
			}
		}()
		if code := run(e, "new", "21cmfast", "--folder", t.TempDir(), "--account", c.given); code != 0 {
			t.Fatalf("%s: new failed: %s\n%s", c.given, errb, out)
		}
		for _, s := range []string{"writes this account's name as " + real + ", not " + c.given, "a direct chat with " + real + ", written exactly so."} {
			if strings.Contains(out.String(), s) != c.respelt {
				t.Errorf("%s: %q said: %v\n%s", c.given, s, !c.respelt, out)
			}
		}
		if !strings.Contains(out.String(), "a direct chat with "+real) {
			t.Errorf("%s: step 3 does not name %s:\n%s", c.given, real, out)
		}
	}
}

// One comparison of emoji serves every agent of the same owner: the others
// are given the identity, and none of them is stopped. With --from there is
// no comparison at all.
func TestOneComparisonServesEveryAgent(t *testing.T) {
	for _, args := range [][]string{{"verify", "alice"}, {"verify", "--from", "alice"}} {
		e, out, errb := env(t, "yes\n")
		doctorConfig(t, e)
		e.Socket = filepath.Join(t.TempDir(), "s")
		l, err := net.Listen("unix", e.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		var mu sync.Mutex
		var asked []string
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				var r rootd.Request
				in := bufio.NewReader(conn)
				line, _ := in.ReadBytes('\n')
				json.Unmarshal(line, &r)
				mu.Lock()
				asked = append(asked, strings.TrimSpace(r.Op+" "+r.Agent+" "+r.Value))
				mu.Unlock()
				resp := rootd.Response{OK: true}
				switch r.Op {
				case "status":
					resp.Agents = []rootd.AgentStatus{{Name: "alice", Running: true}, {Name: "bob", Running: true}, {Name: "carol"},
						{Name: "dan", Owner: "@else:example.org", Running: true}, {Name: "erin", Owner: "@owner:example.org", Running: true},
						{Name: "fay", Program: "Claude Code", Running: true}}
				case "pass-on":
					resp.Changed = r.Agent != "erin"
				case "keyholder":
					fmt.Fprintln(conn, `{"type":"emoji","emoji":[{"symbol":"x","description":"Fish"}]}`)
					in.ReadBytes('\n')
					fmt.Fprintln(conn, `{"type":"verified"}`)
					fmt.Fprintln(conn, `{"type":"exit","code":0}`)
					conn.Close()
					continue
				}
				json.NewEncoder(conn).Encode(resp)
				conn.Close()
			}
		}()
		if code := run(e, args...); code != 0 {
			t.Fatalf("%v: %s\n%s", args, errb, out)
		}
		for _, want := range []string{"bob takes your identity from alice, within a minute.", "carol takes your identity from alice, at its next start.",
			"erin trusts this identity already.", "You need not compare emoji with them."} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%v: missing %q in:\n%s", args, want, out)
			}
		}
		if strings.Contains(out.String(), "dan") || strings.Contains(out.String(), "fay") {
			t.Errorf("%v: another owner's agent, or one without Matrix, was named:\n%s", args, out)
		}
		mu.Lock()
		all := strings.Join(asked, "\n")
		mu.Unlock()
		if strings.Contains(all, "stop bob") || strings.Contains(all, "start bob") || strings.Contains(all, "pass-on dan") || strings.Contains(all, "pass-on fay") {
			t.Errorf("%v: asked for:\n%s", args, all)
		}
		if compared := strings.Contains(all, "keyholder alice"); compared != (len(args) == 2) {
			t.Errorf("%v: compared emoji: %v", args, compared)
		}
	}
	e, _, errb := env(t, "")
	doctorConfig(t, e)
	if code := run(e, "verify", "--from", "nobody"); code == 0 || !strings.Contains(errb.String(), "there is no agent called nobody") {
		t.Errorf("from no agent: %s", errb)
	}
}

// doctorConfig writes a configuration in order, with OpenCode at a file
// that exists.
func doctorConfig(t *testing.T, e *Env) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	os.WriteFile(bin, nil, 0o755)
	e.Config = filepath.Join(dir, "config.toml")
	os.WriteFile(e.Config, []byte(`owner = "@owner:example.org"
homeserver = "https://matrix.example.org"
[model]
endpoint = "https://models.example.org/v1"
name = "team-a/devstral"
[opencode]
version = "2.2.6"
binary = "`+bin+`"
`), 0o644)
}

// A sound machine and installation have no problems, and the doctor says
// so and succeeds.
func TestDoctorFindsNothingWrongWithASoundInstallation(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, errb := env(t, "")
	doctorConfig(t, e)
	e.Machine = func() []doctor.Finding { return []doctor.Finding{{OK: true, What: "systemd 257"}} }
	e.Get = func(string) (int, error) { return 200, nil }
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if code := run(e, "doctor"); code != 0 || !strings.Contains(out.String(), "No problems.") ||
		!strings.Contains(out.String(), "alice: stopped") {
		t.Fatalf("%d\n%s%s", code, out, errb)
	}
}

// Every problem is named at once, each with what fixes it, and the doctor
// fails: the machine's, an unreachable homeserver, and an agent's grant
// whose token is missing.
func TestDoctorNamesEveryProblem(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	bundleHome(t, nil)
	e, out, errb := env(t, "")
	doctorConfig(t, e)
	e.Machine = func() []doctor.Finding {
		return []doctor.Finding{{What: "systemd 252 is too old", Fix: "upgrade systemd"}, {Warn: true, What: "no memory controller", Fix: "enable it"}}
	}
	e.Get = func(url string) (int, error) {
		if strings.Contains(url, "matrix") {
			return 0, errors.New("connection refused")
		}
		return 401, nil
	}
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	run(e, "grant", "alice", "token", "absent")
	out.Reset()
	code := run(e, "doctor")
	for _, want := range []string{"PROBLEM  systemd 252 is too old", "To fix it: upgrade systemd.", "WARNING  no memory controller",
		"PROBLEM  the homeserver does not answer", "ok       the model endpoint answers", "PROBLEM  alice: token=absent is missing"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if code == 0 || !strings.Contains(errb.String(), "3 problem(s) and 1 warning(s)") {
		t.Fatalf("%d: %s", code, errb)
	}
}

// Set-up names every problem with the machine and refuses to go on if one
// stops boxes running; a warning alone does not stop it.
func TestSetupChecksTheMachine(t *testing.T) {
	e, _, errb := env(t, "")
	e.Machine = func() []doctor.Finding {
		return []doctor.Finding{{What: "systemd-nspawn is not installed", Fix: "install it"}, {Warn: true, What: "no memory controller", Fix: "enable it"}}
	}
	if err := checkMachine(e); err == nil || !strings.Contains(errb.String(), "Problem: systemd-nspawn is not installed") ||
		!strings.Contains(errb.String(), "Warning: no memory controller") {
		t.Fatalf("%v: %s", err, errb)
	}
	e.Machine = func() []doctor.Finding {
		return []doctor.Finding{{Warn: true, What: "no memory controller", Fix: "enable it"}}
	}
	if err := checkMachine(e); err != nil {
		t.Fatalf("a warning stopped set-up: %v", err)
	}
}

// The root service refuses a command of another version, as after an
// upgrade that did not restart it, saying how to restart it; it answers a
// request with no version, and tells anyone its own version.
func TestTheRootServiceRefusesACommandOfAnotherVersion(t *testing.T) {
	e, _, _ := env(t, "")
	resp, err := rootd.Call(e.Socket, rootd.Request{Op: "status", Version: "0.0.1"})
	if err != nil || resp.OK || !strings.Contains(resp.Error, "is version 0.0.1") || !strings.Contains(resp.Error, "systemctl restart") {
		t.Fatalf("%+v %v", resp, err)
	}
	if resp, _ := rootd.Call(e.Socket, rootd.Request{Op: "status"}); !resp.OK {
		t.Fatalf("a request with no version: %+v", resp)
	}
	if resp, _ := rootd.Call(e.Socket, rootd.Request{Op: "version", Version: "0.0.1"}); !resp.OK || resp.Version != version.Version {
		t.Fatalf("the version: %+v", resp)
	}
	conn, err := net.Dial("unix", e.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte(`{"op":"keyholder","agent":"alice","args":["whoami"],"version":"0.0.1"}` + "\n"))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(line, `"exit"`) || !strings.Contains(line, "is version 0.0.1") {
		t.Fatalf("a key holder command: %s", line)
	}
}

// An agent whose box stopped by itself, leaving its key holder or bridge
// running, is a problem; one stopped as a whole is not.
func TestTheDoctorNamesABoxThatStoppedByItself(t *testing.T) {
	e, _, _ := env(t, "")
	first := func(a rootd.AgentStatus) doctor.Finding { return agentFindings(e, a)[0] }
	a := rootd.AgentStatus{Name: "alice", Model: "m", KeyHolder: "active", Bridge: "activating"}
	if f := first(a); f.OK || !strings.Contains(f.What, "alice: its box is not running") ||
		!strings.Contains(f.Fix, "logs alice") || !strings.Contains(f.Fix, "restart alice") {
		t.Fatalf("a box that stopped by itself: %+v", f)
	}
	a.KeyHolder, a.Bridge = "inactive", "inactive"
	if f := first(a); !f.OK || !strings.Contains(f.What, "alice: stopped") {
		t.Fatalf("an agent stopped as a whole: %+v", f)
	}
	a.Running, a.KeyHolder, a.Bridge = true, "active", "active"
	if f := first(a); !f.OK || !strings.Contains(f.What, "alice: running") {
		t.Fatalf("a running agent: %+v", f)
	}
}

// An agent still running older programs after an upgrade is named, with
// the fix, in status and by the doctor.
func TestAnAgentRunningOlderProgramsIsNamed(t *testing.T) {
	a := rootd.AgentStatus{Name: "alice", Running: true, Model: "m",
		Versions: map[string]string{"key holder": "0.0.1", "bridge": version.Version}}
	if got := olderParts(a); got != "key holder 0.0.1" {
		t.Fatalf("older parts %q", got)
	}
	e, _, _ := env(t, "")
	found := false
	for _, f := range agentFindings(e, a) {
		if !f.OK && strings.Contains(f.What, "runs key holder 0.0.1") && strings.Contains(f.Fix, "restart alice") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the doctor did not name it: %+v", agentFindings(e, a))
	}
	a.Versions["key holder"] = version.Version
	if olderParts(a) != "" {
		t.Fatal("same versions named as older")
	}
}

// A pin through Vercel is set with a warning that it is alpha, and a pin's
// words are checked before anything is asked of the root service.
func TestAPinThroughVercelIsMarkedAlpha(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, errb := env(t, "")
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if code := run(e, "pin", "alice", "vercel", "novita"); code != 0 || !strings.Contains(out.String(), "pinned to novita, through Vercel") ||
		!strings.Contains(errb.String(), "warning: pinning through Vercel is alpha") {
		t.Fatalf("%d %q %q", code, out.String(), errb.String())
	}
	errb.Reset()
	if code := run(e, "pin", "alice", "vercel"); code == 0 || !strings.Contains(errb.String(), "pin AGENT [off | openrouter|vercel HOST") {
		t.Fatalf("a pin without hosts: %d %q", code, errb.String())
	}
}

// What a homeserver calls its rooms and members is written plainly where
// the owner decides on it: no name can move the cursor and write over a line.
// A changed identity is named by the status and the doctor.
func TestAcceptShowsWhatTheHomeserverWrote(t *testing.T) {
	e, out, _ := env(t, "n\n")
	doctorConfig(t, e)
	e.Socket = filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", e.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			var r rootd.Request
			json.NewDecoder(conn).Decode(&r)
			resp := rootd.Response{OK: true}
			switch r.Op {
			case "changes":
				resp.Changes = []rootd.RoomChange{{Room: "!r:x", Digest: "d",
					Changes: "new members @stranger:x; power levels @\x1b[2K\r\u202e:x 0 to 50; join rule \"invite\" to \"public\""}}
			case "status":
				resp.Agents = []rootd.AgentStatus{{Name: "alice", Running: true, IdentityChanged: true, Model: "m"}}
			}
			json.NewEncoder(conn).Encode(resp)
			conn.Close()
		}
	}()
	run(e, "accept", "alice")
	if s := out.String(); strings.ContainsAny(s, "\x1b\r\u202e") || !strings.Contains(s, `new members @stranger:x; power levels @\x1b[2K\r\u202e:x 0 to 50; join rule "invite" to "public"`) {
		t.Errorf("shown as %q", s)
	}
	out.Reset()
	run(e, "status")
	if s := out.String(); !strings.Contains(s, "your identity has changed: run "+name.Command()+" verify alice") {
		t.Errorf("status: %q", s)
	}
	out.Reset()
	run(e, "doctor")
	if s := out.String(); !strings.Contains(s, "not the one you confirmed by emoji") {
		t.Errorf("doctor: %q", s)
	}
}

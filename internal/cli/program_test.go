package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"smith/internal/attach"
	"smith/internal/config"
	"smith/internal/doctor"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/rootd"
)

// programEnv runs commands against a root service that installs a
// stand-in for Claude Code from a server of the test's own, for an owner
// with a home of their own and a configuration in order.
func programEnv(t *testing.T) (*Env, *bytes.Buffer, *bytes.Buffer, *rootd.Server) {
	t.Helper()
	bundleHome(t, nil)
	body := "#!/bin/sh\necho a stand-in for Claude Code\n"
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
	t.Cleanup(release.Close)
	sum := sha256.Sum256([]byte(body))
	dir := t.TempDir()
	sock := filepath.Join(dir, "root.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := &rootd.Server{Engine: &fakeEngine{running: map[string]bool{}}, StateDir: t.TempDir(), RunDir: t.TempDir(),
		GroupID: os.Getgid(), Command: func(rootd.Agent) []string { return []string{"/bin/true"} },
		InBox:      func(int32) bool { return false },
		Config:     &config.Config{Model: config.Model{Name: "default-model"}},
		Users:      func(uid uint32) (*user.User, error) { return user.LookupId(strconv.FormatUint(uint64(uid), 10)) },
		ClaudeCode: &pin.Release{Version: "9.9.9", URL: release.URL + "/claude", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, l)
	var out, errb bytes.Buffer
	e := &Env{In: bufio.NewReader(strings.NewReader("")), Out: &out, Err: &errb, Socket: sock, Root: func() bool { return false },
		UserCtl:   func(...string) ([]byte, error) { return nil, nil },
		ClaudeDir: func(agent string) string { return filepath.Join(s.StateDir, "agents", agent, "claude") }}
	doctorConfig(t, e)
	e.Machine = func() []doctor.Finding { return []doctor.Finding{{OK: true, What: "systemd 257"}} }
	e.Get = func(string) (int, error) { return 200, nil }
	return e, &out, &errb, s
}

// does runs one command, which must succeed, and returns what it printed.
func does(t *testing.T, e *Env, out, errb *bytes.Buffer, args ...string) string {
	t.Helper()
	out.Reset()
	errb.Reset()
	if code := run(e, args...); code != 0 {
		t.Fatalf("%v: %s%s", args, out, errb)
	}
	return out.String()
}

// refuses runs one command, which must fail, and returns what it said.
func refuses(t *testing.T, e *Env, out, errb *bytes.Buffer, args ...string) string {
	t.Helper()
	out.Reset()
	errb.Reset()
	if code := run(e, args...); code == 0 {
		t.Fatalf("%v succeeded: %s", args, out)
	}
	return errb.String()
}

// One command makes an agent that runs a program of the owner's and starts
// it, with no Matrix account, model or room asked for. Status, the doctor
// and creds list it without a key holder, a bridge or a model, and call
// nothing about it a fault; what belongs to an OpenCode agent is refused
// for it in plain words; run again, the command changes what it runs; and
// it is removed without a device to sign out.
func TestNewMakesAnAgentThatRunsAProgram(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, errb, _ := programEnv(t)
	folder := t.TempDir()
	made := does(t, e, out, errb, "new", "job", "--folder", folder, "--program", "/usr/bin/sleep", "--", "60")
	for _, want := range []string{"1. Making the agent's record.", "2. Starting the agent.",
		"job is ready. Attach your terminal to its program: " + name.Command() + " attach job"} {
		if !strings.Contains(made, want) {
			t.Errorf("new did not say %q:\n%s", want, made)
		}
	}
	for _, not := range []string{"Matrix", "emoji", "Claude Code"} {
		if strings.Contains(made, not) {
			t.Errorf("new spoke of %s:\n%s", not, made)
		}
	}
	if got, want := does(t, e, out, errb, "status"), "job                  running   "+folder+" (the program /usr/bin/sleep with 60)\n"; got != want {
		t.Errorf("status:\n%swant:\n%s", got, want)
	}
	// With no agent that uses them, a homeserver and an endpoint that do
	// not answer are no fault; they are asked again once an agent does.
	e.Get = func(string) (int, error) { return 0, errors.New("connection refused") }
	doc := does(t, e, out, errb, "doctor")
	if !strings.Contains(doc, "ok       job: running the program /usr/bin/sleep with 60") || !strings.Contains(doc, "No problems.") ||
		!strings.Contains(doc, "the homeserver and the model endpoint are not asked") {
		t.Errorf("the doctor:\n%s", doc)
	}
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "plain", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	if run(e, "doctor") == 0 || !strings.Contains(out.String(), "PROBLEM  the homeserver does not answer") {
		t.Errorf("the doctor, with an agent that runs OpenCode:\n%s", out)
	}
	does(t, e, out, errb, "remove", "plain")
	e.Get = func(string) (int, error) { return 200, nil }
	if got := does(t, e, out, errb, "creds", "job"); !strings.Contains(got, "job (running): what it may use") || !strings.Contains(got, "bind="+folder) {
		t.Errorf("creds:\n%s", got)
	}
	if got := does(t, e, out, errb, "grant", "job", "memory", "1G"); !strings.Contains(got, "Done") {
		t.Errorf("a limit: %s", got)
	}
	for _, args := range [][]string{{"model", "job"}, {"pin", "job"}, {"grant", "job", "room", "!abc:example.org"}, {"verify", "job"}} {
		if said := refuses(t, e, out, errb, args...); !strings.Contains(said, "runs a program of its own") {
			t.Errorf("%v: %s", args, said)
		}
	}
	again := does(t, e, out, errb, "new", "job", "--folder", folder, "--program", "/usr/bin/sleep", "--", "90")
	for _, want := range []string{"Already made; carrying on.", "From its next start it runs the program /usr/bin/sleep with 90.",
		"job is running, with what it ran before. Restart it to run the new: " + name.Command() + " restart job"} {
		if !strings.Contains(again, want) {
			t.Errorf("new, run again, did not say %q:\n%s", want, again)
		}
	}
	if said := refuses(t, e, out, errb, "remove", "job"); !strings.Contains(said, "job is running") || !strings.Contains(said, "stop job") {
		t.Errorf("removing it while it runs: %s", said)
	}
	does(t, e, out, errb, "stop", "job")
	if got := does(t, e, out, errb, "status"); !strings.Contains(got, "stopped   "+folder+" (the program /usr/bin/sleep with 90)") {
		t.Errorf("status after the change:\n%s", got)
	}
	if got := does(t, e, out, errb, "remove", "job"); !strings.Contains(got, "job is removed, with everything "+name.Command()+" kept for it. Its working folder is as it was.") {
		t.Errorf("remove: %s", got)
	}
	if strings.Contains(out.String()+errb.String(), "device") {
		t.Errorf("remove spoke of a device: %s%s", out, errb)
	}
}

// Claude Code is a named choice: the command fetches it if the machine
// has not got it, checks it, and says so; a second agent finds it there.
// The login is a grant that the new agent holds, shown by creds and the
// doctor as missing until the owner has logged in, and never shown itself.
func TestNewMakesAClaudeCodeAgent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, errb, s := programEnv(t)
	folder := t.TempDir()
	made := does(t, e, out, errb, "new", "cc", "--folder", folder, "--claude", "--", "--continue")
	for _, want := range []string{"1. Making the agent's record.", "2. Fetching Claude Code, if this machine has not got it.",
		"Fetching Claude Code 9.9.9, about ", "Fetched, and its checksum is the pinned one.", "3. Starting the agent.",
		"cc is ready. Attach your terminal to its program: " + name.Command() + " attach cc",
		"Claude Code asks you to log in the first time; the login is kept for this agent alone."} {
		if !strings.Contains(made, want) {
			t.Errorf("new did not say %q:\n%s", want, made)
		}
	}
	if _, err := os.Stat(rootd.ClaudeBinary(s.StateDir, *s.ClaudeCode)); err != nil {
		t.Fatalf("Claude Code was not installed: %v", err)
	}
	if got := does(t, e, out, errb, "new", "cc2", "--folder", folder, "--claude"); !strings.Contains(got, "Claude Code 9.9.9 is here already; carrying on.") ||
		strings.Contains(got, "Fetching Claude Code 9.9.9, about") {
		t.Errorf("a second agent:\n%s", got)
	}
	if got := does(t, e, out, errb, "status"); !strings.Contains(got, "cc                   running   "+folder+" (Claude Code 9.9.9 with --continue)\n") ||
		!strings.Contains(got, "cc2                  running   "+folder+" (Claude Code 9.9.9)\n") {
		t.Errorf("status:\n%s", got)
	}
	if got := does(t, e, out, errb, "creds", "cc"); !strings.Contains(got, "claude-login=true") || !strings.Contains(got, "missing") ||
		!strings.Contains(got, "no login yet: attach a terminal to the agent and log in to Claude Code there") {
		t.Errorf("creds before a login:\n%s", got)
	}
	run(e, "doctor")
	if !strings.Contains(out.String(), "PROBLEM  cc: claude-login=true is missing: no login yet") {
		t.Errorf("the doctor before a login:\n%s", out)
	}
	// The owner logs in inside the box: Claude Code writes its login into
	// its own folder, in the agent's record.
	const login = "made-up-login-93ab"
	for _, agent := range []string{"cc", "cc2"} {
		os.MkdirAll(e.claudeDir(agent), 0o700)
		os.WriteFile(filepath.Join(e.claudeDir(agent), ".credentials.json"), []byte(login), 0o600)
	}
	if got := does(t, e, out, errb, "creds", "cc"); !strings.Contains(got, "logged in, with a login of its own") || strings.Contains(got, login) {
		t.Errorf("creds after a login:\n%s", got)
	}
	if got := does(t, e, out, errb, "doctor"); !strings.Contains(got, "ok       cc: running Claude Code 9.9.9 with --continue") || !strings.Contains(got, "No problems.") {
		t.Errorf("the doctor after a login:\n%s", got)
	}
	// A profile that replaces the agent's grants keeps the login's grant,
	// as it keeps the agent's folder: making the agent gave it both.
	home, _ := os.UserHomeDir()
	profile := filepath.Join(home, "cc.profile")
	os.WriteFile(profile, []byte("memory=2G\n"), 0o600)
	does(t, e, out, errb, "grant", "cc", "cpus", "2")
	does(t, e, out, errb, "profile", "cc", profile, "--replace")
	if got := does(t, e, out, errb, "grants", "cc"); !strings.Contains(got, "claude-login=true") || !strings.Contains(got, "memory=2G") ||
		!strings.Contains(got, "bind="+folder) || strings.Contains(got, "cpus=") {
		t.Errorf("after a profile that replaces:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(e.claudeDir("cc"), ".credentials.json")); err != nil {
		t.Error("the profile took the login away")
	}
	// Revoked, the login is deleted, and the owner is told that the
	// Claude Code that runs goes on until it is restarted.
	does(t, e, out, errb, "revoke", "cc", "claude-login", "true")
	if !strings.Contains(out.String(), "it applies from the agent's next start") || !strings.Contains(errb.String(), "restart cc") {
		t.Errorf("the revoke: %s%s", out, errb)
	}
	if _, err := os.Stat(filepath.Join(e.claudeDir("cc"), ".credentials.json")); err == nil {
		t.Error("the login outlived its revoke")
	}
	if _, err := os.Stat(filepath.Join(e.claudeDir("cc2"), ".credentials.json")); err != nil {
		t.Error("another agent's login was deleted too")
	}
	// A download that is not the pinned release is refused, with what to do.
	bad := *s.ClaudeCode
	bad.Version, bad.SHA256 = "9.9.10", strings.Repeat("0", 64)
	s.ClaudeCode = &bad
	if said := refuses(t, e, out, errb, "new", "cc3", "--folder", folder, "--claude"); !strings.Contains(said, "fetching Claude Code 9.9.10 failed") ||
		!strings.Contains(said, "checksum does not match the pinned one") || !strings.Contains(said, "To fix it: check this machine's network") {
		t.Errorf("a download with another checksum: %s", said)
	}
}

// The options that choose a program do not go with each other, nor with
// those of an agent that runs OpenCode; and words after the options belong
// to a program.
func TestTheOptionsOfNewThatChooseAProgram(t *testing.T) {
	e, out, errb, _ := programEnv(t)
	folder := t.TempDir()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--claude", "--program", "/usr/bin/sleep"}, "each choose what the agent runs"},
		{[]string{"--program", "/usr/bin/sleep", "--account", "@a:example.org"}, "--account is for an agent that " + name.Command() + " connects to Matrix"},
		{[]string{"--claude", "--account", "@a:example.org", "--model", "m"}, "leave --model out"},
		{[]string{"--program", "/usr/bin/sleep", "--model", "m"}, "--model is for an agent that"},
		{[]string{"--claude", "--registration-secret", "/x"}, "leave --registration-secret out"},
		{[]string{"--claude", "--owner", "@me:example.org"}, "leave --owner out"},
		{[]string{"--", "--continue"}, "there are words after the options: --continue"},
		{[]string{"--program", "sleep"}, "is not the whole path of a program"},
		{[]string{"--program", "/usr/bin/no-such-program"}, "is not a program on this machine"},
	} {
		said := refuses(t, e, out, errb, append([]string{"new", "job", "--folder", folder}, c.args...)...)
		if !strings.Contains(said, c.want) {
			t.Errorf("%v: %q lacks %q", c.args, said, c.want)
		}
	}
	if got := does(t, e, out, errb, "status"); !strings.Contains(got, "No agents yet.") {
		t.Errorf("something was made:\n%s", got)
	}
}

// After an upgrade, set-up fetches the newly pinned Claude Code on a
// machine that has one already, or has an agent that runs it, so that no
// Claude Code agent is left unable to start, and so that the advice a
// failed start gives is true; a machine that has neither is left without.
func TestSetUpKeepsClaudeCodeUpToDateOnlyWhereItIs(t *testing.T) {
	e, out, _, s := programEnv(t)
	state := t.TempDir()
	if err := keepClaudeCode(e, state, *s.ClaudeCode); err != nil || out.Len() != 0 {
		t.Fatalf("on a machine without Claude Code: %v %s", err, out)
	}
	if rootd.ClaudeInstalled(state) {
		t.Fatal("it was fetched for a machine that has no Claude Code agent")
	}
	older := filepath.Join(state, "claude-code", "9.9.8")
	os.MkdirAll(older, 0o755)
	os.WriteFile(filepath.Join(older, "claude"), []byte("older"), 0o755)
	if err := keepClaudeCode(e, state, *s.ClaudeCode); err != nil || !strings.Contains(out.String(), "Downloading Claude Code 9.9.9") {
		t.Fatalf("on a machine with an older one: %v %s", err, out)
	}
	if _, err := os.Stat(rootd.ClaudeBinary(state, *s.ClaudeCode)); err != nil {
		t.Fatal("the pinned release was not fetched")
	}
	if _, err := os.Stat(older); err == nil || !strings.Contains(out.String(), "Removed Claude Code 9.9.8, which 9.9.9 replaces.") {
		t.Fatalf("the release it replaces was kept: %s", out)
	}
	out.Reset()
	if err := keepClaudeCode(e, state, *s.ClaudeCode); err != nil || out.Len() != 0 {
		t.Fatalf("with the pinned release there: %v %s", err, out)
	}
	// A machine whose Claude Code is gone, but which has an agent that
	// runs it, is given it again; an agent that runs something else does
	// not bring it.
	lost := t.TempDir()
	record := func(agent, program string) {
		dir := filepath.Join(lost, "agents", agent)
		os.MkdirAll(dir, 0o711)
		os.WriteFile(filepath.Join(dir, "agent.json"), []byte(`{"name": "`+agent+`"`+program+`}`), 0o600)
	}
	record("plain", "")
	record("job", `, "program": {"kind": "own", "path": "/usr/bin/sleep"}`)
	if err := keepClaudeCode(e, lost, *s.ClaudeCode); err != nil || out.Len() != 0 || rootd.ClaudeInstalled(lost) {
		t.Fatalf("with no agent that runs Claude Code: %v %s", err, out)
	}
	record("cc", `, "program": {"kind": "claude"}`)
	if err := keepClaudeCode(e, lost, *s.ClaudeCode); err != nil || !strings.Contains(out.String(), "Downloading Claude Code 9.9.9") {
		t.Fatalf("with an agent that runs Claude Code: %v %s", err, out)
	}
	if _, err := os.Stat(rootd.ClaudeBinary(lost, *s.ClaudeCode)); err != nil {
		t.Fatal("the pinned release was not fetched for the agent that runs it")
	}
}

// The terminal of an agent's own program is left by Ctrl-] pressed three
// times within a second, with nothing typed between, as a container of
// systemd's own is left; anything else is passed on.
func TestLeavingTakesThreePressesWithinASecond(t *testing.T) {
	at := time.Unix(1000, 0)
	key := []byte{0x1d}
	l := &lasting{agent: "job"}
	if l.leaves([]byte{0x1d, 0x1d, 0x1d}, at) != true {
		t.Error("three presses at once did not leave")
	}
	if l.leaves(key, at) || l.leaves(key, at.Add(300*time.Millisecond)) {
		t.Error("two presses left")
	}
	if !l.leaves(key, at.Add(900*time.Millisecond)) {
		t.Error("the third press within the second did not leave")
	}
	// Too slow: the count begins again with the late press.
	if l.leaves(key, at) || l.leaves(key, at.Add(400*time.Millisecond)) || l.leaves(key, at.Add(1500*time.Millisecond)) {
		t.Error("three presses in a second and a half left")
	}
	if l.leaves(key, at.Add(1600*time.Millisecond)) || !l.leaves(key, at.Add(1700*time.Millisecond)) {
		t.Error("the count did not begin again with the late press")
	}
	// Something typed between: not a wish to leave.
	if l.leaves([]byte{0x1d, 0x1d, 'x', 0x1d}, at) || l.leaves(key, at) {
		t.Error("presses with something between them left")
	}
	if !l.leaves(key, at) {
		t.Error("three presses after the interruption did not leave")
	}
}

// When the terminal is left, the settings the program made in it are
// undone, so that the owner's own screen comes back; and the command says
// that the agent runs on. When the box goes instead, it says that.
func TestLeavingPutsTheTerminalBack(t *testing.T) {
	l := &lasting{agent: "job"}
	var hint bytes.Buffer
	l.hello("Claude Code 9.9.9", &hint)
	if !l.greeted.Load() || hint.String() != "Attached to job, which runs Claude Code 9.9.9. To leave it running, press Ctrl-] three times within a second.\r\n" {
		t.Errorf("the greeting: %q", hint.String())
	}
	l.shown([]byte("\x1b[?1049h\x1b[?25l\x1b[?1000hpicture"))
	if got := string(l.restore()); got != "\x1b[?25h\x1b[?1000l\x1b[0m\x1b[?1049l" {
		t.Errorf("the terminal is put back with %q", got)
	}
	var out bytes.Buffer
	if err := l.ended(&out); err == nil || !strings.Contains(err.Error(), "the box closed the terminal of job") || !strings.Contains(err.Error(), "start job") {
		t.Errorf("when the box goes: %v", err)
	}
	l.left.Store(true)
	if err := l.ended(&out); err != nil || !strings.Contains(out.String(), "Left job running. To return to it: "+name.Command()+" attach job") {
		t.Errorf("when the owner leaves: %v %q", err, out.String())
	}
}

// aTerminal serves a lasting terminal on a socket of its own, as a box's
// supervisor does.
func aTerminal(t *testing.T, what string) (*attach.Terminal, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "trm-")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	// The server may still see a terminal leave when the test is over, and
	// a test that is over must not be written to.
	var mu sync.Mutex
	over := false
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !over {
			t.Logf(format, args...)
		}
	}
	term := attach.NewTerminal(what, logf)
	go (&attach.Server{Terminal: term, Log: logf}).Serve(l)
	t.Cleanup(func() {
		term.Signal(syscall.SIGKILL)
		term.Ended()
		l.Close()
		os.RemoveAll(dir)
		mu.Lock()
		over = true
		mu.Unlock()
	})
	return term, sock
}

// watcher is this test at a terminal: it types, and reads what is drawn.
type watcher struct {
	t    *testing.T
	c    net.Conn
	seen bytes.Buffer
}

func watch(t *testing.T, sock string) *watcher {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	attach.WriteFrame(c, attach.Resize, attach.ResizePayload(30, 100))
	return &watcher{t: t, c: c}
}

func (w *watcher) types(keys string) { attach.WriteFrame(w.c, attach.Data, []byte(keys)) }

func (w *watcher) until(want string) {
	w.t.Helper()
	w.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	for !strings.Contains(w.seen.String(), want) {
		kind, p, err := attach.ReadFrame(w.c)
		if err != nil {
			w.t.Fatalf("waiting for %q: %v, after:\n%s", want, err, w.seen.String())
		}
		if kind == attach.Data {
			w.seen.Write(p)
		}
	}
}

// The attach command, at a real terminal, joins the terminal of an agent's
// own program: it says what runs there and how to leave, passes on what is
// typed and what is drawn, and at the third press of Ctrl-] puts the
// owner's terminal back, says that the agent runs on, and ends well. The
// program is told nothing, and answers the next terminal.
func TestAttachJoinsTheProgramsTerminalAndLeavesItRunning(t *testing.T) {
	program, programSock := aTerminal(t, "a test program")
	// Once it has heard something, the program takes the alternate screen
	// and the mouse, as one that draws the whole screen does.
	sh := exec.Command("sh", "-c", `trap 'echo hung-up' HUP; echo ready; while read line; do printf '\033[?1049h\033[?1000h'; echo "heard $line"; done`)
	sh.Env = []string{"PATH=/usr/bin:/bin"}
	if err := program.Start(sh); err != nil {
		t.Fatal(err)
	}
	defer func() { sh.Process.Kill(); sh.Wait() }()

	// The owner's own terminal, in which the attach command runs.
	owners, ownersSock := aTerminal(t, "")
	command := exec.Command(os.Args[0], "-test.run=^TestAttachAsTheOwner$")
	command.Env = append(os.Environ(), "ATTACH_AS_THE_OWNER="+programSock, "TERM=xterm-256color")
	if err := owners.Start(command); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- command.Wait() }()
	me := watch(t, ownersSock)
	me.until("Attached to job, which runs a test program. To leave it running, press Ctrl-] three times within a second.")
	me.until("ready")
	me.types("hello\r")
	me.until("heard hello")
	// One press, then something else, is passed on, and leaves nothing.
	me.types("\x1dx\r")
	me.until("heard \x1dx")
	me.types("\x1d\x1d\x1d")
	me.until("Left job running. To return to it: " + name.Command() + " attach job")
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("the attach command ended with %v:\n%s", err, me.seen.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the attach command did not end")
	}
	// The owner's terminal was put back: the mouse off, and the program's
	// screen left for the owner's own.
	if drawn := me.seen.String(); !strings.Contains(drawn, "\x1b[?1000l") || !strings.Contains(drawn, "\x1b[?1049l") {
		t.Errorf("the owner's terminal was not put back:\n%q", drawn)
	}
	next := watch(t, programSock)
	next.types("again\n")
	next.until("heard again")
	if strings.Contains(next.seen.String(), "hung-up") {
		t.Errorf("the program was told that a terminal had left:\n%s", next.seen.String())
	}
}

// TestAttachAsTheOwner is not a test: it is the attach command, run at the
// terminal the test above gives it.
func TestAttachAsTheOwner(t *testing.T) {
	sock := os.Getenv("ATTACH_AS_THE_OWNER")
	if sock == "" {
		t.Skip("run only at a test's terminal")
	}
	e := DefaultEnv()
	e.AttachSocket = func(string) string { return sock }
	e.PeerCheck = func(*net.UnixConn, string) error { return nil }
	os.Exit(Run([]string{"attach", "job"}, e))
}

// A download of Claude Code that ends too soon, or a server that has not got
// it, is said with its reason and what to do, and leaves nothing behind; the
// same command, run again, goes on from there.
func TestADownloadThatIsCutShortIsSaid(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, out, errb, s := programEnv(t)
	whole, size := s.ClaudeCode.URL, s.ClaudeCode.Size
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch asked.Add(1) {
		case 1:
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			w.Write([]byte("#!/b"))
		case 2:
			http.NotFound(w, r)
		default:
			http.Redirect(w, r, whole, http.StatusFound)
		}
	}))
	defer srv.Close()
	s.ClaudeCode.URL = srv.URL + "/claude"
	folder := t.TempDir()
	for _, want := range []string{"fetching Claude Code 9.9.9 failed: the download was cut short after 4 bytes",
		"fetching Claude Code 9.9.9 failed: " + srv.URL + "/claude answered 404"} {
		out.Reset()
		errb.Reset()
		if code := run(e, "new", "cc", "--folder", folder, "--claude"); code == 0 || !strings.Contains(errb.String(), want) ||
			!strings.Contains(errb.String(), "run the same command again") {
			t.Errorf("%d, want %q:\n%s%s", code, want, out, errb)
		}
		if rootd.ClaudeInstalled(s.StateDir) {
			t.Fatal("what came of it was kept")
		}
	}
	if got := does(t, e, out, errb, "new", "cc", "--folder", folder, "--claude"); !strings.Contains(got, "Fetched, and its checksum is the pinned one.") {
		t.Errorf("run again:\n%s", got)
	}
}

// A Claude Code agent that is there already is joined to Matrix by the same
// command with --account. Without the homeserver's registration secret, the
// account is one that was made before, and its password is asked for.
func TestAClaudeCodeAgentIsJoinedWithAPassword(t *testing.T) {
	e, out, errb := env(t, "y\n")
	doctorConfig(t, e)
	asked := ""
	e.Password = func(prompt string) (string, error) { asked = prompt; return "the password", nil }
	e.Socket = filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", e.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var mu sync.Mutex
	var did []string
	given := ""
	var program *rootd.Program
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
			resp := rootd.Response{OK: true, Changed: true}
			switch r.Op {
			case "new":
				resp = rootd.Response{Error: "there is already an agent called claude-trial"}
			case "program":
				program, resp.Program = r.Program, "Claude Code"
			case "install":
				resp.Installed, resp.Program = true, "Claude Code"
			case "status":
				resp.Agents = []rootd.AgentStatus{{Name: "claude-trial", Running: true, Program: "Claude Code"}}
			case "keyholder":
				switch r.Args[0] {
				case "whoami":
					fmt.Fprintln(conn, `{"logged_in":false,"owner":"@owner:example.org"}`)
				case "login":
					b, _ := in.ReadBytes('\n')
					given = strings.TrimSpace(string(b))
					fmt.Fprintln(conn, `{"user_id":"@agent.claude-trial:example.org","device_id":"D","recovery_key":"the key"}`)
				case "invites":
					fmt.Fprintln(conn, `{"room":"!r:example.org","from_owner":true,"encrypted":"yes"}`)
				}
				fmt.Fprintln(conn, `{"type":"exit","code":0}`)
				did = append(did, "keyholder "+r.Args[0])
				mu.Unlock()
				conn.Close()
				continue
			}
			did = append(did, strings.TrimSpace(r.Op+" "+r.Kind))
			mu.Unlock()
			json.NewEncoder(conn).Encode(resp)
			conn.Close()
		}
	}()
	said := does(t, e, out, errb, "new", "claude-trial", "--folder", t.TempDir(), "--claude", "--account", "@agent.claude-trial:example.org",
		"--", "--permission-mode", "default")
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(asked, "The agent's Matrix password") || given != "the password" {
		t.Errorf("asked %q, and the key holder was given %q", asked, given)
	}
	if program == nil || !program.Matrix || strings.Join(program.Args, " ") != "--permission-mode default" {
		t.Errorf("it is to run %+v", program)
	}
	order := strings.Join(did, "; ")
	for _, want := range []string{"keyholder login", "account set", "stop", "keyholder invites", "grant room", "start"} {
		_, rest, ok := strings.Cut(order, want)
		if !ok {
			t.Fatalf("%q was not done in its turn: %s", want, strings.Join(did, "; "))
		}
		order = rest
	}
	for _, want := range []string{"the key", "Waiting for the invitation", "claude-trial is ready."} {
		if !strings.Contains(said, want) {
			t.Errorf("it does not say %q:\n%s", want, said)
		}
	}
}

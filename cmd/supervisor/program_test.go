package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/internal/name"
	"smith/internal/restrict"
)

// These tests start the real supervisor with a program of the test's in
// place of OpenCode. Where a test attaches a terminal, the supervisor is
// the first process of a process namespace of its own, as it nearly is in a
// box: it serves a terminal only to a process outside its box, which the
// kernel shows it as process 0, and this test is then outside.

var (
	built    sync.Once
	builtDir string
	builtErr error
)

// supervisorProgram builds the supervisor once for all these tests.
func supervisorProgram(t *testing.T) string {
	t.Helper()
	built.Do(func() {
		if builtDir, builtErr = os.MkdirTemp("", "sup-"); builtErr != nil {
			return
		}
		if out, err := exec.Command("go", "build", "-o", filepath.Join(builtDir, "supervisor"), ".").CombinedOutput(); err != nil {
			builtErr = fmt.Errorf("build: %v\n%s", err, out)
		}
	})
	if builtErr != nil {
		t.Fatal(builtErr)
	}
	return filepath.Join(builtDir, "supervisor")
}

func TestMain(m *testing.M) {
	// Started under a shell's name, this program stands in for the
	// restricting program that a box mounts over its shells.
	if filepath.Base(os.Args[0]) == "bash" {
		asWrappedShell()
	}
	// Started under the name "sealed", it seals the real Claude Code off
	// from the home folder of whoever runs the tests (sealed_test.go).
	if base := filepath.Base(os.Args[0]); base == "sealed" || base == "sealed-as-if" {
		asSealed(base == "sealed-as-if")
	}
	code := m.Run()
	if builtDir != "" {
		os.RemoveAll(builtDir)
	}
	os.Exit(code)
}

// script writes a shell script as the program of a test, and returns it.
func script(t *testing.T, dir, text string) string {
	t.Helper()
	p := filepath.Join(dir, "program")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+text), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// aBox is a supervisor started for a test, in place of a box.
type aBox struct {
	cmd  *exec.Cmd
	logs *lockedBuilder
	sock string
}

// namespaces are a process namespace of a test's own, and the user namespace
// without which an account that is not root cannot make one.
func namespaces() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}},
	}
}

// needsTopFolder skips a test of the real restriction in such a namespace
// where a program in one may not list the top folder, which the restriction
// must do. Ubuntu keeps it from that, unless the setting
// kernel.apparmor_restrict_unprivileged_userns is 0. A real box is started by
// root, and is not kept from it.
func needsTopFolder(t *testing.T) {
	t.Helper()
	cmd := exec.Command("ls", "/")
	cmd.SysProcAttr = namespaces()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("this machine does not let a program in a namespace of a test's own list /: %v: %s", err, out)
	}
}

// startBox starts the supervisor with a program of the owner's. With
// apart, it is the first process of a process namespace of its own, and
// the test is skipped where the machine does not let a test make one.
func startBox(t *testing.T, dir string, spec box.ProgramSpec, restrictBin string, apart bool, env ...string) *aBox {
	t.Helper()
	b, _ := json.Marshal(spec)
	file := filepath.Join(dir, "program.json")
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	x := &aBox{cmd: exec.Command(supervisorProgram(t)), logs: &lockedBuilder{}, sock: filepath.Join(dir, "a")}
	x.cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + dir, "SUPERVISOR_PROGRAM=" + file, "SUPERVISOR_RESTRICT=" + restrictBin,
		"SUPERVISOR_WORKDIR=" + dir, "SUPERVISOR_ATTACH_SOCKET=" + x.sock, "SUPERVISOR_AGENT=tester"}, env...)
	x.cmd.Stderr = x.logs
	if apart {
		x.cmd.SysProcAttr = namespaces()
	}
	if err := x.cmd.Start(); err != nil {
		if apart && (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOSPC)) {
			t.Skipf("this machine does not let a test make a process namespace: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { x.cmd.Process.Kill(); x.cmd.Wait() })
	return x
}

// eventually waits for something to become true.
func eventually(t *testing.T, x *aBox, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !is(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen; the supervisor said:\n%s", what, x.logs.String())
		}
	}
}

func lines(path string) []string {
	b, _ := os.ReadFile(path)
	return strings.Fields(string(b))
}

func processRuns(pid string) bool {
	b, err := os.ReadFile("/proc/" + pid + "/stat")
	i := bytes.LastIndexByte(b, ')')
	return err == nil && i >= 0 && len(b) > i+2 && b[i+2] != 'Z'
}

// A program of the owner's is started with nobody attached and keeps
// running; when it ends by itself it is started again, and the log says
// how it ended; asked to stop, the supervisor hangs up the program's
// terminal, which ends it, and ends cleanly itself.
func TestTheProgramRunsWithNobodyAttachedAndIsStartedAgain(t *testing.T) {
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts")
	prog := script(t, dir, `echo $$ >> `+starts+`
[ "$(wc -l < `+starts+`)" -eq 1 ] && { sleep 0.2; exit 3; }
while :; do sleep 0.1; done
`)
	x := startBox(t, dir, box.ProgramSpec{What: "a test program", Path: prog}, fakeRestrict(t, dir, true), false)
	eventually(t, x, "a second start", func() bool { return len(lines(starts)) >= 2 })
	logs := x.logs.String()
	for _, want := range []string{"the restriction is in force", "started the program: a test program",
		"the program stopped (it ended with exit status 3); starting it again in 1s"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the supervisor did not say %q:\n%s", want, logs)
		}
	}
	second := lines(starts)[1]
	time.Sleep(time.Second)
	if !processRuns(second) || len(lines(starts)) != 2 {
		t.Fatalf("the second run did not stay, with nobody attached:\n%s", x.logs.String())
	}
	x.cmd.Process.Signal(syscall.SIGTERM)
	if err := x.cmd.Wait(); err != nil {
		t.Fatalf("did not stop cleanly: %v\n%s", err, x.logs.String())
	}
	eventually(t, x, "the program's end", func() bool { return !processRuns(second) })
}

// A Claude Code that is joined to Matrix goes on with its conversation if it
// has one; and if that ends it at once, the next start begins afresh, and
// does not end in the same way for ever.
func TestAConversationIsGoneOnWithWhereItCanBe(t *testing.T) {
	dir := t.TempDir()
	said, talks := filepath.Join(dir, "said"), filepath.Join(dir, "talks [1]")
	prog := script(t, dir, `echo "$*" | tr ' ' + >> `+said+`
case "$*" in *--continue*) exit 1;; esac
while :; do sleep 0.1; done
`)
	spec := box.ProgramSpec{What: "a test program", Path: prog, Args: []string{"one"}, Conversations: talks}
	x := startBox(t, dir, spec, fakeRestrict(t, dir, true), false)
	eventually(t, x, "a first start", func() bool { return len(lines(said)) >= 1 })
	x.cmd.Process.Signal(syscall.SIGTERM)
	x.cmd.Wait()
	os.MkdirAll(talks, 0o755)
	os.WriteFile(filepath.Join(talks, "a.jsonl"), []byte("{}\n"), 0o644)
	x = startBox(t, dir, spec, fakeRestrict(t, dir, true), false)
	eventually(t, x, "two more starts", func() bool { return len(lines(said)) >= 3 })
	if got := strings.Join(lines(said), "; "); got != "one; one+--continue; one" {
		t.Errorf("it was started thus: %s", got)
	}
}

// Before the program first starts, the supervisor runs the restriction's
// check as a command; if the check fails it refuses to start the program,
// and says why.
func TestTheProgramIsNotStartedUnrestricted(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	prog := script(t, dir, "touch "+started+"\nsleep 60\n")
	x := startBox(t, dir, box.ProgramSpec{What: "a test program", Path: prog}, fakeRestrict(t, dir, false), false)
	err := x.cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 78 {
		t.Fatalf("want exit status 78, got %v\n%s", err, x.logs.String())
	}
	if !strings.Contains(x.logs.String(), "refusing to start the program") {
		t.Fatalf("the supervisor said:\n%s", x.logs.String())
	}
	if _, err := os.Stat(started); err == nil {
		t.Fatal("the program was started")
	}
}

// A program that cannot be started at all ends the box at once, with the
// reason, and no terminal is offered, which would pass for a good start.
func TestAProgramThatCannotBeStartedEndsTheBox(t *testing.T) {
	dir := t.TempDir()
	x := startBox(t, dir, box.ProgramSpec{What: "nothing", Path: filepath.Join(dir, "not-there")}, fakeRestrict(t, dir, true), false)
	if err := x.cmd.Wait(); err == nil {
		t.Fatalf("the supervisor ended well:\n%s", x.logs.String())
	}
	logs := x.logs.String()
	if !strings.Contains(logs, "the program cannot be started") || !strings.Contains(logs, "not-there") ||
		!strings.Contains(logs, "is the folder granted to the agent?") {
		t.Fatalf("the supervisor said:\n%s", logs)
	}
	if _, err := os.Lstat(x.sock); err == nil {
		t.Error("terminals were offered")
	}
}

// The program is given the variables granted to the agent, which nothing
// else would load for a program that is not a shell; the settings that go
// with the program win over them; its own folders come first on the search
// path; and nothing of the supervisor's own settings is passed on.
func TestTheProgramIsGivenTheGrantedVariables(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	granted := filepath.Join(dir, "env")
	os.WriteFile(granted, []byte("# as the root service writes it\nexport GRANTED='it'\\''s here'\nexport SETTING='from a grant'\n"), 0o600)
	prog := script(t, dir, `echo "GRANTED=$GRANTED|SETTING=$SETTING|PATH=$PATH|TERM=$TERM|OWN=${SUPERVISOR_PROGRAM-none}" > `+out+".new\nmv "+out+".new "+out+"\nsleep 60\n")
	x := startBox(t, dir, box.ProgramSpec{What: "a test program", Path: prog, Env: []string{"SETTING=from the box"},
		SearchPath: []string{"/first/of/all"}}, fakeRestrict(t, dir, true), false, "BASH_ENV="+granted)
	eventually(t, x, "the program's report", func() bool { _, err := os.Stat(out); return err == nil })
	b, _ := os.ReadFile(out)
	if got, want := strings.TrimSpace(string(b)), "GRANTED=it's here|SETTING=from the box|PATH=/first/of/all:/usr/bin:/bin|TERM=xterm-256color|OWN=none"; got != want {
		t.Fatalf("the program's environment:\n%s\nwant:\n%s", got, want)
	}
}

// reader reads what an attached terminal is sent.
type reader struct {
	t    *testing.T
	c    net.Conn
	what string
	seen bytes.Buffer
}

// attachTo joins the box's terminal, as the attach command does.
func attachTo(t *testing.T, x *aBox) *reader {
	t.Helper()
	eventually(t, x, "the socket for terminals", func() bool { _, err := os.Lstat(x.sock); return err == nil })
	c, err := net.Dial("unix", x.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	attach.WriteFrame(c, attach.Term, []byte("xterm-256color"))
	attach.WriteFrame(c, attach.Resize, attach.ResizePayload(40, 120))
	c.SetReadDeadline(time.Now().Add(20 * time.Second))
	kind, p, err := attach.ReadFrame(c)
	if err != nil || kind != attach.Hello {
		t.Fatalf("no greeting from the box's terminal (kind %d, %v); the supervisor said:\n%s", kind, err, x.logs.String())
	}
	return &reader{t: t, c: c, what: string(p)}
}

func (r *reader) until(want string, within time.Duration) {
	r.t.Helper()
	r.c.SetReadDeadline(time.Now().Add(within))
	for !strings.Contains(r.seen.String(), want) {
		kind, p, err := attach.ReadFrame(r.c)
		if err != nil {
			r.t.Fatalf("waiting for %q: %v, after:\n%s", want, err, r.seen.String())
		}
		if kind == attach.Data {
			r.seen.Write(p)
		}
	}
}

// The program survives an attach and a detach: the owner's terminal joins
// the program's own, is told what runs there, types to it and leaves; the
// program is not started again and is not told; the next terminal finds
// the same run, with what was said before. From inside the box, no
// terminal is served.
func TestTheProgramSurvivesAnAttachAndADetach(t *testing.T) {
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts")
	prog := script(t, dir, `echo started >> `+starts+`
trap 'echo hung-up >> `+starts+`' HUP
echo "ready as $$"
while read line; do
	case "$line" in
	dial) echo "from inside: $(ATTACH_FROM_INSIDE=`+filepath.Join(dir, "a")+` `+os.Args[0]+` -test.run='^TestDialFromInsideTheBox$' | head -1)" ;;
	*) echo "heard $line" ;;
	esac
done
`)
	x := startBox(t, dir, box.ProgramSpec{What: "a test program", Path: prog}, fakeRestrict(t, dir, true), true)
	first := attachTo(t, x)
	if first.what != "a test program" {
		t.Errorf("greeted with %q", first.what)
	}
	first.until("ready as ", 20*time.Second)
	attach.WriteFrame(first.c, attach.Data, []byte("one\n"))
	first.until("heard one", 20*time.Second)
	first.c.Close()
	time.Sleep(500 * time.Millisecond)

	second := attachTo(t, x)
	second.until("heard one", 20*time.Second)
	attach.WriteFrame(second.c, attach.Data, []byte("two\n"))
	second.until("heard two", 20*time.Second)
	attach.WriteFrame(second.c, attach.Data, []byte("dial\n"))
	second.until("from inside: ", 20*time.Second)
	second.until("\n", 20*time.Second)
	if !strings.Contains(second.seen.String(), "from inside: refused") {
		t.Errorf("a terminal was served inside the box:\n%s", second.seen.String())
	}
	if got := lines(starts); len(got) != 1 || got[0] != "started" {
		t.Fatalf("the program was started again, or told that a terminal left: %q\n%s", got, x.logs.String())
	}
	if logs := x.logs.String(); strings.Contains(logs, "the program stopped") || !strings.Contains(logs, "refused a terminal from inside the box") {
		t.Fatalf("the supervisor said:\n%s", logs)
	}
}

// TestDialFromInsideTheBox is not a test: started by the program of the
// test above, inside the supervisor's box, it asks for a terminal and says
// whether it was served.
func TestDialFromInsideTheBox(t *testing.T) {
	sock := os.Getenv("ATTACH_FROM_INSIDE")
	if sock == "" {
		t.Skip("run only from inside a test's box")
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		fmt.Println("refused:", err)
		os.Exit(0)
	}
	attach.WriteFrame(c, attach.Term, []byte("xterm-256color"))
	attach.WriteFrame(c, attach.Resize, attach.ResizePayload(24, 80))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if kind, _, err := attach.ReadFrame(c); err == nil {
		fmt.Println("served, with a frame of kind", kind)
	} else {
		fmt.Println("refused")
	}
	os.Exit(0)
}

// A program that ends again and again is started again each time, a little
// later each time; whoever is attached is told how it ended and when it
// starts again, and may start it at once by pressing a key.
func TestAProgramThatKeepsEndingIsStartedAgainAndSaysSo(t *testing.T) {
	dir := t.TempDir()
	starts := filepath.Join(dir, "starts")
	prog := script(t, dir, "echo started >> "+starts+"\necho the program speaks\nexit 7\n")
	x := startBox(t, dir, box.ProgramSpec{What: "a test program", Path: prog}, fakeRestrict(t, dir, true), true)
	r := attachTo(t, x)
	r.until("It starts again in 2 seconds, or at once if you press a key.", 20*time.Second)
	seen := r.seen.String()
	for _, want := range []string{"the program speaks", "[" + name.Command() + "] The program stopped: it ended with exit status 7. It starts again in a second"} {
		if !strings.Contains(seen, want) {
			t.Errorf("the terminal was not shown %q:\n%s", want, seen)
		}
	}
	// The third wait is four seconds: a key ends it at once.
	r.until("It starts again in 4 seconds", 20*time.Second)
	before := len(lines(starts))
	typed := time.Now()
	attach.WriteFrame(r.c, attach.Data, []byte(" "))
	eventually(t, x, "a start at the press of a key", func() bool { return len(lines(starts)) > before })
	if took := time.Since(typed); took > 2*time.Second {
		t.Errorf("the key did not start the program at once: it took %s", took)
	}
	if !strings.Contains(x.logs.String(), "the program stopped (it ended with exit status 7); starting it again in 2s") {
		t.Errorf("the supervisor said:\n%s", x.logs.String())
	}
}

// Asked to stop, the supervisor hangs up the program's terminal, which is
// enough for a program that minds it; one that does not is asked to end,
// and one that still runs is killed.
func TestStoppingHangsUpThenAsksThenKills(t *testing.T) {
	defer func(a, b time.Duration) { termWait, killWait = a, b }(termWait, killWait)
	termWait, killWait = 500*time.Millisecond, 500*time.Millisecond
	for _, c := range []struct {
		name, script, want string
		code               int
	}{
		{"a program that minds the hang-up", `trap 'echo hup >> "$MARKS"; exit 0' HUP; echo ready >> "$MARKS"; while :; do sleep 0.05; done`, "ready hup", 0},
		{"a program that minds only being asked", `trap 'echo hup >> "$MARKS"' HUP; trap 'echo term >> "$MARKS"; exit 0' TERM; echo ready >> "$MARKS"; while :; do sleep 0.05; done`, "ready hup term", 0},
		{"a program that minds nothing", `trap 'echo hup >> "$MARKS"' HUP; trap 'echo term >> "$MARKS"' TERM; echo ready >> "$MARKS"; while :; do sleep 0.05; done`, "ready hup term", 1},
	} {
		marks := filepath.Join(t.TempDir(), "marks")
		term := attach.NewTerminal("", t.Logf)
		cmd := exec.Command("sh", "-c", c.script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "MARKS=" + marks}
		if err := term.Start(cmd); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		for deadline := time.Now().Add(10 * time.Second); len(lines(marks)) == 0 && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		began := time.Now()
		if code := stopProgram(term, done); code != c.code {
			t.Errorf("%s: stopping answered %d, want %d", c.name, code, c.code)
		}
		if got := strings.Join(lines(marks), " "); got != c.want {
			t.Errorf("%s: it was sent %q, want %q", c.name, got, c.want)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("%s: stopping took %s", c.name, took)
		}
		if processRuns(strconv.Itoa(cmd.Process.Pid)) {
			t.Errorf("%s: it still runs", c.name)
		}
	}
}

// realRestrict builds the real restricting program, under its own name,
// which it looks for.
func realRestrict(t *testing.T, dir string) string {
	t.Helper()
	if restrict.ABI() < restrict.NetABI {
		t.Skipf("the kernel's Landlock is version %d; this test needs %d", restrict.ABI(), restrict.NetABI)
	}
	p := filepath.Join(dir, name.Restrict())
	if out, err := exec.Command("go", "build", "-o", p, "../restrict").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return p
}

// ordinaryPort listens on a port of this machine that is not one of the
// agents', and returns the listener.
func ordinaryPort(t *testing.T) net.Listener {
	t.Helper()
	for range 50 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if p := l.Addr().(*net.TCPAddr).Port; p < restrict.FirstPort || p > restrict.LastPort {
			t.Cleanup(func() { l.Close() })
			return l
		}
		l.Close()
	}
	t.Fatal("no ordinary port")
	return nil
}

// A program of the owner's carries the box's restrictions, with the real
// restricting program: it cannot connect to an agent's port or listen on
// one, cannot use multipath TCP or io_uring, which would pass the rules
// on ports by, and, on a kernel that can refuse it, cannot reach an
// abstract socket outside the box; an ordinary port it can reach.
func TestAProgramCarriesTheBoxsRestrictions(t *testing.T) {
	dir := t.TempDir()
	program := realRestrict(t, dir)
	open := ordinaryPort(t)
	go func() {
		for {
			c, err := open.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	abstract := fmt.Sprintf("@program-test-%d", os.Getpid())
	outside, err := net.Listen("unix", abstract)
	if err != nil {
		t.Fatal(err)
	}
	defer outside.Close()
	cmd := exec.Command(program, "program", "--", os.Args[0], "-test.run=^TestProbeAsAProgram$")
	cmd.Env = append(os.Environ(), "PROBE_OPEN="+open.Addr().String(), "PROBE_ABSTRACT="+abstract)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := []string{"an agent's port: refused", "listening on an agent's port: refused", "an ordinary port: reached",
		"multipath TCP: refused", "io_uring: refused"}
	if restrict.ABI() >= 6 {
		want = append(want, "an abstract socket outside: refused")
	} else {
		t.Logf("the kernel's Landlock is version %d, which cannot refuse abstract sockets", restrict.ABI())
	}
	for _, w := range want {
		if !strings.Contains(string(out), w+"\n") {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
}

// TestProbeAsAProgram is not a test: run as a box's program, under the
// real restriction, it tries what the restriction takes away.
func TestProbeAsAProgram(t *testing.T) {
	open := os.Getenv("PROBE_OPEN")
	if open == "" {
		t.Skip("run only as a restricted program")
	}
	say := func(what string, err error) {
		switch {
		case err == nil:
			fmt.Println(what + ": reached")
		case errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EPROTONOSUPPORT) || errors.Is(err, syscall.ENOSYS):
			fmt.Println(what + ": refused")
		default:
			fmt.Printf("%s: %v\n", what, err)
		}
	}
	dial := func(network, address string) error {
		c, err := net.DialTimeout(network, address, 5*time.Second)
		if err == nil {
			c.Close()
		}
		return err
	}
	say("an agent's port", dial("tcp", "127.0.0.1:"+strconv.Itoa(restrict.FirstPort)))
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(restrict.LastPort))
	if err == nil {
		l.Close()
	}
	say("listening on an agent's port", err)
	say("an ordinary port", dial("tcp", open))
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.IPPROTO_MPTCP)
	if err == nil {
		unix.Close(fd)
	}
	say("multipath TCP", err)
	_, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, 0, 0)
	if errno == unix.EFAULT {
		// The call was let through, and only its arguments were wrong.
		say("io_uring", nil)
	} else {
		say("io_uring", errno)
	}
	say("an abstract socket outside", dial("unix", os.Getenv("PROBE_ABSTRACT")))
	os.Exit(0)
}

// asWrappedShell is this program run under a shell's name: as the
// restricting program does when it is mounted over a box's shell, it
// restricts itself as the commands of the box's program are restricted,
// and becomes the real shell. The box's record of its program is where
// the test put it.
func asWrappedShell() {
	policy, found, err := restrict.OwnProgram(os.Getenv("TEST_PROGRAM_FILE"))
	if err == nil && found == restrict.Secrets {
		runtime.LockOSThread()
		err = policy.Apply()
	}
	if err != nil || found == restrict.NoProgram {
		fmt.Fprintln(os.Stderr, "the stand-in for a wrapped shell:", found, err)
		os.Exit(126)
	}
	err = syscall.Exec("/usr/bin/bash", os.Args, os.Environ())
	fmt.Fprintln(os.Stderr, "the stand-in for a wrapped shell:", err)
	os.Exit(126)
}

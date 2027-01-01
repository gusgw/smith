package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"smith/internal/box"
)

// When OpenCode stops by itself the supervisor starts it again; asked to
// stop, it closes OpenCode's input and ends cleanly.
func TestOpenCodeIsStartedAgain(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "supervisor")
	if out, err := exec.Command("go", "build", "-o", prog, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	starts := filepath.Join(dir, "starts")
	// A stand-in for OpenCode: the first time it fails at once; then it
	// serves until its input closes.
	fake := fakeOpenCode(t, dir, "echo start >> "+starts+"\n[ \"$(wc -l < "+starts+")\" -eq 1 ] && exit 3\n")
	pw := filepath.Join(dir, "pw")
	os.WriteFile(pw, []byte("secret\n"), 0o600)
	cmd := exec.Command(prog)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "SUPERVISOR_OPENCODE=" + fake, "SUPERVISOR_PORT=" + freePort(t),
		"SUPERVISOR_PASSWORD_FILE=" + pw, "SUPERVISOR_WORKDIR=" + dir,
		"SUPERVISOR_RESTRICT=" + fakeRestrict(t, dir, true)}
	logs := &lockedBuilder{}
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(starts)
		if strings.Count(string(b), "start") >= 2 && strings.Contains(logs.String(), "OpenCode is serving") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not started again:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("did not stop cleanly: %v\n%s", err, logs.String())
	}
	if !strings.Contains(logs.String(), "starting it again in 1s") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

// Before OpenCode first starts, the supervisor runs the restriction's
// check as a command; if the check fails it refuses to start OpenCode, and
// says why.
func TestOpenCodeIsNotStartedUnrestricted(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "supervisor")
	if out, err := exec.Command("go", "build", "-o", prog, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	started := filepath.Join(dir, "started")
	fake := filepath.Join(dir, "opencode")
	os.WriteFile(fake, []byte("#!/bin/sh\ntouch "+started+"\ncat > /dev/null\n"), 0o755)
	pw := filepath.Join(dir, "pw")
	os.WriteFile(pw, []byte("secret\n"), 0o600)
	cmd := exec.Command(prog)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "SUPERVISOR_OPENCODE=" + fake, "SUPERVISOR_PORT=1",
		"SUPERVISOR_PASSWORD_FILE=" + pw, "SUPERVISOR_WORKDIR=" + dir,
		"SUPERVISOR_RESTRICT=" + fakeRestrict(t, dir, false)}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 78 {
		t.Fatalf("want exit status 78, got %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "refusing to start OpenCode") || !strings.Contains(string(out), "OpenCode's password can be read") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(started); err == nil {
		t.Fatal("OpenCode was started")
	}
}

// fakeRestrict writes a stand-in for the restricting program: it runs
// "opencode -- PROGRAM ARGS" and "program -- PROGRAM ARGS" unrestricted,
// and its checks pass or fail.
func fakeRestrict(t *testing.T, dir string, pass bool) string {
	t.Helper()
	check := `echo "the restriction is in force"`
	if !pass {
		check = `echo "the restriction is not in force: OpenCode's password can be read" >&2; exit 1`
	}
	p := filepath.Join(dir, "restrict")
	os.WriteFile(p, []byte(`#!/bin/sh
case "$1" in
opencode|program) while [ "$1" != "--" ]; do shift; done; shift; exec "$@" ;;
check|check-program) `+check+` ;;
esac
`), 0o755)
	return p
}

type lockedBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuilder) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The owner's shell runs as the agent's commands run: bash, by its name in
// the box, under OpenCode's restriction, in the agent's folder, loading the
// granted variables, with the environment it is given and a prompt that
// names the agent's box.
func TestTheShellRunsAsTheAgentsCommandsDo(t *testing.T) {
	env := []string{"PATH=/usr/bin:/bin", "HOME=/home/o"}
	cmd := shellCommand("/usr/lib/x/restrict", "/home/o/work", "alice", env)("xterm-256color")
	if cmd.Path != "/usr/lib/x/restrict" || strings.Join(cmd.Args[1:], " ") != "opencode -- bash --rcfile "+box.EnvFile+" -i" {
		t.Fatalf("command %s %q", cmd.Path, cmd.Args)
	}
	if cmd.Dir != "/home/o/work" {
		t.Fatalf("folder %q", cmd.Dir)
	}
	want := []string{"PATH=/usr/bin:/bin", "HOME=/home/o", "TERM=xterm-256color", `PS1=[alice's box] \w \$ `}
	if strings.Join(cmd.Env, "|") != strings.Join(want, "|") {
		t.Fatalf("environment %q", cmd.Env)
	}
	// Each terminal gets its own command, and the environment given is not
	// changed.
	shellCommand("/r", "/w", "alice", env)("vt100")
	if len(env) != 2 {
		t.Fatalf("the given environment changed: %q", env)
	}
}

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
	fake := filepath.Join(dir, "opencode")
	os.WriteFile(fake, []byte(`#!/bin/sh
echo start >> `+starts+`
[ "$(wc -l < `+starts+`)" -eq 1 ] && exit 3
echo '{"url":"http://127.0.0.1:1"}'
cat > /dev/null
`), 0o755)
	pw := filepath.Join(dir, "pw")
	os.WriteFile(pw, []byte("secret\n"), 0o600)
	cmd := exec.Command(prog)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "SUPERVISOR_OPENCODE=" + fake, "SUPERVISOR_PORT=1",
		"SUPERVISOR_PASSWORD_FILE=" + pw, "SUPERVISOR_WORKDIR=" + dir}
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

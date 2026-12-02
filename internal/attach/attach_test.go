package attach

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A command started for a connection gets a terminal of the client's size,
// reads the client's keystrokes, follows a resize, and reports its exit.
func TestAttachRelaysATerminal(t *testing.T) {
	dir, _ := os.MkdirTemp("", "att-")
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := &Server{Command: func(term string) *exec.Cmd {
		cmd := exec.Command("sh", "-c", `echo "term=$TERM"; stty size; read line; echo "got $line"; sleep 0.3; stty size; exit 3`)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "TERM=" + term}
		return cmd
	}, Log: t.Logf}
	go s.Serve(l)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	WriteFrame(c, Term, []byte("vt100"))
	WriteFrame(c, Resize, ResizePayload(24, 80))
	var out bytes.Buffer
	code := -1
	sent := false
	c.SetDeadline(time.Now().Add(10 * time.Second))
	for code < 0 {
		kind, p, err := ReadFrame(c)
		if err != nil {
			t.Fatalf("%v after %q", err, out.String())
		}
		switch kind {
		case Data:
			out.Write(p)
			if !sent && strings.Contains(out.String(), "24 80") {
				sent = true
				WriteFrame(c, Data, []byte("hello\n"))
				WriteFrame(c, Resize, ResizePayload(50, 132))
			}
		case Exit:
			code = int(int32(binary.BigEndian.Uint32(p)))
		}
	}
	for _, want := range []string{"term=vt100", "24 80", "got hello", "50 132"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in %q", want, out.String())
		}
	}
	if code != 3 {
		t.Fatalf("exit status %d", code)
	}
}

// With RefuseInside, a connection from a process the server can see, that
// is from inside its own box, is closed without starting anything; the
// kernel reports processes outside the box as 0, which a test cannot make.
func TestAttachRefusesAConnectionFromInside(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	started := filepath.Join(dir, "started")
	s := &Server{Command: func(term string) *exec.Cmd {
		return exec.Command("touch", started)
	}, Log: t.Logf, RefuseInside: true}
	go s.Serve(l)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	WriteFrame(c, Term, []byte("vt100"))
	WriteFrame(c, Resize, ResizePayload(24, 80))
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if kind, _, err := ReadFrame(c); err == nil {
		t.Fatalf("the server answered (frame kind %d)", kind)
	}
	if _, err := os.Stat(started); err == nil {
		t.Fatal("a command was started")
	}
}

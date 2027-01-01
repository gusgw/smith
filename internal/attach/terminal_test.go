package attach

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// served is a lasting terminal behind a server, as a box's supervisor
// offers it.
func served(t *testing.T, what string) (*Terminal, string) {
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
	term := NewTerminal(what, logf)
	go (&Server{Terminal: term, Log: logf}).Serve(l)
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

// start runs a shell script on the terminal, and ends it with the test.
func start(t *testing.T, term *Terminal, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "TERM=xterm-256color"}
	if err := term.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

// owner is an attached terminal, as the attach command is.
type owner struct {
	t     *testing.T
	c     net.Conn
	hello string
	seen  bytes.Buffer
}

func join(t *testing.T, sock string, rows, cols uint16) *owner {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	WriteFrame(c, Term, []byte("xterm-256color"))
	WriteFrame(c, Resize, ResizePayload(rows, cols))
	o := &owner{t: t, c: c}
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, p, err := ReadFrame(c)
	if err != nil || kind != Hello {
		t.Fatalf("the first frame is of kind %d (%v), not the greeting", kind, err)
	}
	o.hello = string(p)
	return o
}

// until reads what the terminal is sent until it holds want.
func (o *owner) until(want string) {
	o.t.Helper()
	o.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for !strings.Contains(o.seen.String(), want) {
		kind, p, err := ReadFrame(o.c)
		if err != nil {
			o.t.Fatalf("waiting for %q: %v, after %q", want, err, o.seen.String())
		}
		if kind == Data {
			o.seen.Write(p)
		}
	}
}

func (o *owner) types(keys string) { WriteFrame(o.c, Data, []byte(keys)) }

// alive reports whether a command's process still runs: it is there, and
// is not merely waiting to be reaped.
func alive(cmd *exec.Cmd) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
	i := bytes.LastIndexByte(b, ')')
	return err == nil && i >= 0 && len(b) > i+2 && b[i+2] != 'Z'
}

// A program started with nobody attached runs on, and a terminal that
// arrives later is told what runs there and shown the last lines it wrote.
func TestATerminalThatArrivesSeesTheLastLines(t *testing.T) {
	term, sock := served(t, "a test program")
	cmd := start(t, term, `echo first line; echo second line; sleep 60`)
	time.Sleep(300 * time.Millisecond)
	o := join(t, sock, 24, 80)
	if o.hello != "a test program" {
		t.Errorf("greeted with %q", o.hello)
	}
	o.until("second line")
	if !strings.Contains(o.seen.String(), "first line") {
		t.Errorf("shown %q", o.seen.String())
	}
	if !alive(cmd) {
		t.Fatal("the program ended")
	}
}

// What an attached terminal types reaches the program; when the terminal
// leaves, the program runs on, and the next terminal finds it where the
// first left it.
func TestLeavingDoesNotEndTheProgram(t *testing.T) {
	term, sock := served(t, "")
	cmd := start(t, term, `trap 'echo hung-up; exit 9' HUP; while read line; do echo "got $line"; done`)
	first := join(t, sock, 24, 80)
	first.types("one\n")
	first.until("got one")
	first.c.Close()
	time.Sleep(300 * time.Millisecond)
	if !alive(cmd) {
		t.Fatal("the program ended when the terminal left")
	}
	second := join(t, sock, 24, 80)
	second.until("got one")
	second.types("two\n")
	second.until("got two")
	if strings.Contains(second.seen.String(), "hung-up") {
		t.Fatalf("the program was told that its terminal had gone: %q", second.seen.String())
	}
}

// Two terminals attached at once share the program: both see what it
// writes, and either may type.
func TestTwoTerminalsShareOneProgram(t *testing.T) {
	term, sock := served(t, "")
	start(t, term, `while read line; do echo "got $line"; done`)
	a, b := join(t, sock, 24, 80), join(t, sock, 24, 80)
	a.types("from a\n")
	a.until("got from a")
	b.until("got from a")
	b.types("from b\n")
	a.until("got from b")
	b.until("got from b")
}

// A terminal that arrives makes the program draw again: with a window of
// another size, because the size changes, and with a window of the same
// size, because the size is changed for a moment. The window is as large
// as the terminal that was attached or resized last.
func TestAnArrivingTerminalMakesTheProgramDrawAgain(t *testing.T) {
	term, sock := served(t, "")
	// The signal is only noted where it arrives: the shell can miss one that
	// comes while it still deals with the last.
	start(t, term, `trap 'changed=1' WINCH; echo ready
while :; do [ -n "$changed" ] && { changed=; echo "drawn for $(stty size)"; }; sleep 0.05; done`)
	time.Sleep(300 * time.Millisecond)
	same := join(t, sock, 24, 80)
	same.until("drawn for 24 80")
	other := join(t, sock, 50, 132)
	other.until("drawn for 50 132")
	same.until("drawn for 50 132")
	WriteFrame(same.c, Resize, ResizePayload(30, 100))
	other.until("drawn for 30 100")
}

// A program on the alternate screen draws the whole of it again, so a
// terminal that arrives is put on that screen and shown nothing old; one
// that leaves can be put back, because it was told the settings.
func TestAnArrivingTerminalIsPutOnTheProgramsScreen(t *testing.T) {
	term, sock := served(t, "")
	start(t, term, `printf 'old words\n\033[?1049h\033[?1000hpicture'; sleep 60`)
	time.Sleep(300 * time.Millisecond)
	o := join(t, sock, 24, 80)
	o.until("\x1b[?1000h")
	if got := o.seen.String(); !strings.HasPrefix(got, "\x1b[?1049h") || strings.Contains(got, "old words") {
		t.Errorf("shown %q", got)
	}
}

// When the program ends, what it wrote last is kept, the settings it made
// are undone for the terminals attached, and the next run is shown after
// it, with whatever the box said in between.
func TestTheNextRunFollowsTheLast(t *testing.T) {
	term, sock := served(t, "")
	o := join(t, sock, 24, 80)
	cmd := start(t, term, `printf '\033[?1049hlast words of the first'; exit 3`)
	cmd.Wait()
	term.Ended()
	term.Say("[box] it ended")
	o.until("[box] it ended")
	if got := o.seen.String(); !strings.Contains(got, "last words of the first") || !strings.Contains(got, "\x1b[?1049l") {
		t.Errorf("the attached terminal was shown %q", got)
	}
	// Typing with no run alive is a sign, and reaches nothing.
	o.types("x")
	select {
	case <-term.Typed():
	case <-time.After(5 * time.Second):
		t.Fatal("no sign that somebody typed")
	}
	start(t, term, `echo the second run; sleep 60`)
	o.until("the second run")
	late := join(t, sock, 24, 80)
	late.until("the second run")
	if got := late.seen.String(); !strings.Contains(got, "last words of the first") || !strings.Contains(got, "[box] it ended") {
		t.Errorf("a terminal that arrived later was shown %q", got)
	}
}

// A program that has ended, but left something running that holds its
// terminal open and ignores its hanging up, does not hold up the box: the
// run's end closes the terminal all the same.
func TestWhatAProgramLeavesBehindDoesNotHoldUpItsEnd(t *testing.T) {
	term, _ := served(t, "")
	cmd := start(t, term, `(trap '' HUP; sleep 60) & sleep 0.3`)
	cmd.Wait()
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	done := make(chan struct{})
	go func() { term.Ended(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the run waits for what the program left behind")
	}
}

// flood is a script that writes n numbered lines of 8 KiB, and then the
// words "the end". A few hundred are more than a connection and a queue can
// hold unread.
func flood(n int) string {
	return fmt.Sprintf(`i=0; while [ $i -lt %d ]; do printf '%%08192d\n' $i; i=$((i+1)); done; echo the end`, n)
}

// lines reads what a terminal is sent until the end of a flood, waiting a
// little before each frame, and returns how many of the flood's lines came
// whole and in their order.
func (o *owner) lines(wait time.Duration) int {
	o.t.Helper()
	o.c.SetReadDeadline(time.Now().Add(60 * time.Second))
	n := 0
	var rest []byte
	for {
		time.Sleep(wait)
		kind, p, err := ReadFrame(o.c)
		if err != nil {
			o.t.Fatalf("after %d lines: %v", n, err)
		}
		if kind != Data {
			continue
		}
		rest = append(rest, p...)
		for {
			line, after, whole := bytes.Cut(rest, []byte("\r\n"))
			if !whole {
				break
			}
			rest = after
			if bytes.HasSuffix(line, []byte("the end")) {
				return n
			}
			if bytes.HasSuffix(line, fmt.Appendf(nil, "%08192d", n)) {
				n++
			}
		}
	}
}

// A terminal that takes nothing of what it is sent is let go, and the
// program is not held up by it for longer than that takes: a terminal that
// does read sees the whole of what the program writes.
func TestAStuckTerminalIsLetGo(t *testing.T) {
	term, sock := served(t, "")
	term.patience = 2 * time.Second
	stuck := join(t, sock, 24, 80)
	reads := join(t, sock, 24, 80)
	start(t, term, flood(4000))
	if n := reads.lines(0); n != 4000 {
		t.Errorf("the reading terminal saw %d lines of 4000", n)
	}
	// The stuck one finds its connection closed, once it has read what was
	// already on its way.
	stuck.c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		if _, _, err := ReadFrame(stuck.c); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatal("the stuck terminal was never let go")
			}
			break
		}
	}
}

// A terminal that is slower than the program, as at the end of a slow
// network, is not let go: the program waits for it, and it misses nothing.
func TestASlowTerminalMissesNothing(t *testing.T) {
	term, sock := served(t, "")
	slow := join(t, sock, 24, 80)
	start(t, term, flood(800))
	if n := slow.lines(200 * time.Microsecond); n != 800 {
		t.Errorf("the slow terminal saw %d lines of 800", n)
	}
}

// What is typed reaches a program that writes faster than the terminal can
// show, so that a flood can be interrupted.
func TestAFloodCanBeInterrupted(t *testing.T) {
	// A test that a shell started in the background is told to ignore an
	// interrupt, and so would its program be. Listening for one undoes that.
	heard := make(chan os.Signal, 1)
	signal.Notify(heard, syscall.SIGINT)
	defer signal.Stop(heard)
	term, sock := served(t, "")
	o := join(t, sock, 24, 80)
	start(t, term, `trap 'echo; echo interrupted; exit' INT; while :; do printf '%08192d\n' 0; done`)
	o.c.SetReadDeadline(time.Now().Add(20 * time.Second))
	var tail []byte
	for n := 0; !bytes.Contains(tail, []byte("interrupted")); n++ {
		time.Sleep(200 * time.Microsecond)
		kind, p, err := ReadFrame(o.c)
		if err != nil {
			t.Fatalf("after %d frames: %v", n, err)
		}
		if n == 500 {
			o.types("\x03")
		}
		if kind == Data {
			tail = append(tail, p...)
			tail = tail[max(0, len(tail)-64):]
		}
	}
}

// A terminal that is stuck in both directions, having pasted more than a
// program that does not read will take, is waited for once and no more.
func TestATerminalStuckBothWaysIsWaitedForOnce(t *testing.T) {
	term, sock := served(t, "")
	term.patience = 2 * time.Second
	cmd := start(t, term, `stty raw -echo; echo ready; sleep 1; `+flood(4000)+`; sleep 60`)
	stuck := join(t, sock, 24, 80)
	stuck.until("ready")
	stuck.c.SetDeadline(time.Time{})
	go func() {
		for WriteFrame(stuck.c, Data, bytes.Repeat([]byte("pasted "), 1<<10)) == nil {
		}
	}()
	reads := join(t, sock, 24, 80)
	began := time.Now()
	reads.c.SetReadDeadline(time.Now().Add(40 * time.Second))
	var tail []byte
	for !bytes.Contains(tail, []byte("the end")) {
		kind, p, err := ReadFrame(reads.c)
		if err != nil {
			t.Fatalf("the reading terminal, after %s: %v", time.Since(began).Round(time.Second), err)
		}
		if kind == Data {
			tail = append(tail, p...)
			tail = tail[max(0, len(tail)-64):]
		}
	}
	if !alive(cmd) {
		t.Error("the program ended")
	}
}

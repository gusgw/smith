package attach

import (
	"bytes"
	"encoding/binary"
	"errors"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A box that runs a program of the owner's, in place of OpenCode, gives
// the program one terminal for as long as the box runs: the program is
// started on it with nobody watching, and the owner's terminals join it and
// leave it, as with screen or tmux, without the program's knowing more than
// that its window changed size. Terminal is that terminal.
//
// A terminal that arrives is shown the last of what the program wrote, and
// the program is told the window's size, which makes one that draws the
// whole screen draw it again. Several terminals may be attached at once:
// all see the same, any may type, and the window is as large as the one
// that was attached or resized last. One that leaves is simply forgotten.

// Hello is the server's first frame to a terminal that joins a box's
// lasting terminal: the words for what runs there. A terminal that is given
// a command of its own never gets one.
const Hello = 8

const (
	// historyBytes is how much of the program's output is kept for a
	// terminal that arrives.
	historyBytes = 256 << 10
	// viewerQueue is how many pieces of output, each of 4 KiB at most, may
	// wait for one attached terminal. When as many wait, the program is
	// made to wait too, as it would for any terminal it writes to faster
	// than the terminal can show it.
	viewerQueue = 64
	// patience is how long the program waits for an attached terminal that
	// takes nothing at all, as when its output is paused or the network
	// before it is gone. Then that terminal is let go.
	patience = 5 * time.Second
	// drain is how long the last output of a program that has ended is
	// waited for.
	drain = 500 * time.Millisecond
	// nudge is how long the window is kept one column narrower, to make a
	// program draw again for a terminal whose size is the window's own.
	nudge = 80 * time.Millisecond
	// resume is how long after Ctrl-Z the program is told to go on.
	resume = 500 * time.Millisecond
)

// Terminal is one lasting terminal. Make it with NewTerminal.
type Terminal struct {
	what     string
	log      func(format string, args ...any)
	patience time.Duration

	// passing is held while a piece of output is passed on, so that the
	// pieces keep their order. It is not held with mu, or an attached
	// terminal that is waited for would hold up what its owner types.
	passing sync.Mutex

	mu         sync.Mutex
	run        *run
	rows, cols uint16
	history    []byte
	cut        bool // the history has lost its beginning
	modes      Modes
	viewers    map[*viewer]struct{}
	typed      chan struct{}
}

// run is one run of the program on a pseudo-terminal of its own.
type run struct {
	master *os.File
	pid    int
	read   chan struct{} // closed when its output has been read to the end
}

type frame struct {
	kind byte
	b    []byte
}

// viewer is one attached terminal.
type viewer struct {
	c    net.Conn
	out  chan frame
	gone chan struct{} // closed once it has left
}

func (v *viewer) write() {
	defer v.c.Close()
	for {
		select {
		case f := <-v.out:
			if WriteFrame(v.c, f.kind, f.b) != nil {
				return
			}
		case <-v.gone:
			return
		}
	}
}

// take gives an attached terminal a piece of output, waiting for room if it
// must. It reports false for one that took nothing for all that time.
func (v *viewer) take(f frame, patience time.Duration) bool {
	select {
	case v.out <- f:
		return true
	default:
	}
	late := time.NewTimer(patience)
	defer late.Stop()
	select {
	case v.out <- f:
	case <-v.gone:
	case <-late.C:
		return false
	}
	return true
}

// NewTerminal makes a terminal of the usual size, 24 lines of 80 columns,
// until a terminal that attaches says otherwise. what names the program
// for the owner, and log reports each attachment.
func NewTerminal(what string, log func(format string, args ...any)) *Terminal {
	return &Terminal{what: what, log: log, patience: patience, rows: 24, cols: 80,
		viewers: map[*viewer]struct{}{}, typed: make(chan struct{}, 1)}
}

// control does something with a file's descriptor without taking the file
// out of the runtime's care, as Fd does: a read of the terminal can then be
// ended by closing it.
func control(f *os.File, do func(fd int) error) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var done error
	if err := raw.Control(func(fd uintptr) { done = do(int(fd)) }); err != nil {
		return err
	}
	return done
}

func resize(master *os.File, rows, cols uint16) {
	control(master, func(fd int) error {
		return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	})
}

// Start starts cmd on a new pseudo-terminal of the window's present size,
// as the leader of a session of its own. The run before must have ended.
func (t *Terminal) Start(cmd *exec.Cmd) error {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	var number int
	err = control(master, func(fd int) error {
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
			return err
		}
		var err error
		number, err = unix.IoctlGetInt(fd, unix.TIOCGPTN)
		return err
	})
	var slave *os.File
	if err == nil {
		slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|syscall.O_NOCTTY, 0)
	}
	if err != nil {
		master.Close()
		return err
	}
	t.mu.Lock()
	resize(master, t.rows, t.cols)
	t.mu.Unlock()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	err = cmd.Start()
	slave.Close()
	if err != nil {
		master.Close()
		return err
	}
	r := &run{master: master, pid: cmd.Process.Pid, read: make(chan struct{})}
	t.mu.Lock()
	old := t.run
	t.run = r
	// A terminal may have attached in the moment between.
	resize(master, t.rows, t.cols)
	t.mu.Unlock()
	if old != nil {
		old.master.Close()
	}
	go func() {
		defer close(r.read)
		buf := make([]byte, 32*1024)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				t.output(append([]byte(nil), buf[:n]...))
			}
			if err != nil {
				return
			}
		}
	}()
	return nil
}

// Ended says that the program of the present run has ended. What it wrote
// last is read; its terminal is closed, which hangs up whatever it left
// running there; and the settings it made are undone for every attached
// terminal, since the next run starts on a terminal that is new.
func (t *Terminal) Ended() {
	t.mu.Lock()
	r := t.run
	t.run = nil
	t.mu.Unlock()
	if r == nil {
		return
	}
	select {
	case <-r.read:
	case <-time.After(drain):
	}
	r.master.Close()
	<-r.read
	t.mu.Lock()
	reset := t.modes.Reset()
	t.mu.Unlock()
	t.output(reset)
}

// Say writes a line of the box's own to the terminal, for whoever is
// attached and whoever attaches later.
func (t *Terminal) Say(line string) {
	t.output([]byte("\r\n" + line + "\r\n"))
}

// Signal sends a signal to the program of the present run and to whatever
// runs in the foreground of its terminal.
func (t *Terminal) Signal(sig syscall.Signal) {
	t.mu.Lock()
	r := t.run
	t.mu.Unlock()
	if r == nil {
		return
	}
	// The program leads a session and a process group of its own.
	syscall.Kill(-r.pid, sig)
	var front int
	if control(r.master, func(fd int) (err error) {
		front, err = unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		return err
	}) == nil && front > 1 && front != r.pid {
		syscall.Kill(-front, sig)
	}
}

// Typed gives a sign when somebody attached types while no run is alive,
// which a supervisor may take as a wish to start the program at once.
func (t *Terminal) Typed() <-chan struct{} { return t.typed }

// Close ends every attachment.
func (t *Terminal) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for v := range t.viewers {
		v.c.Close()
	}
}

// output takes a piece of what was written to the terminal: it is kept
// for terminals that arrive later, and passed to those attached.
func (t *Terminal) output(b []byte) {
	if len(b) == 0 {
		return
	}
	t.passing.Lock()
	defer t.passing.Unlock()
	t.mu.Lock()
	t.modes.Write(b)
	t.history = append(t.history, b...)
	if len(t.history) > 2*historyBytes {
		t.history = append([]byte(nil), t.history[len(t.history)-historyBytes:]...)
		t.cut = true
	}
	// A terminal that joins from here on finds this piece in the history.
	viewers := slices.Collect(maps.Keys(t.viewers))
	t.mu.Unlock()
	for _, v := range viewers {
		if v.take(frame{Data, b}, t.patience) {
			continue
		}
		// Forgotten at once, so that the program waits for it no second
		// time, and closed, which ends its own reading.
		t.mu.Lock()
		delete(t.viewers, v)
		t.mu.Unlock()
		v.c.Close()
		t.log("a terminal that took nothing for %s was let go", t.patience)
	}
}

// past is the last of the program's output, as it can be shown again.
func (t *Terminal) past() []byte {
	h, cut := t.history, t.cut
	if len(h) > historyBytes {
		h, cut = h[len(h)-historyBytes:], true
	}
	if cut {
		// From the start of a line, and so, most likely, not from the
		// middle of a control sequence.
		i := bytes.IndexByte(h, '\n')
		if i < 0 {
			return nil
		}
		h = h[i+1:]
	}
	return replayable(h)
}

// window sets the window's size. With again, the program is made to draw
// again even if the size is the one it has: the window is made a column
// narrower for a moment, since a program hears only of a size that changes.
// The caller holds the lock.
func (t *Terminal) window(rows, cols uint16, again bool) {
	if rows == 0 || cols == 0 {
		return
	}
	same := rows == t.rows && cols == t.cols
	t.rows, t.cols = rows, cols
	r := t.run
	if r == nil {
		return
	}
	if !same || !again || cols < 2 {
		resize(r.master, rows, cols)
		return
	}
	resize(r.master, rows, cols-1)
	time.AfterFunc(nudge, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.run == r {
			resize(r.master, t.rows, t.cols)
		}
	})
}

// join attaches a terminal of the given size, and returns when it leaves.
// Its leaving tells the program nothing.
func (t *Terminal) join(c net.Conn, rows, cols uint16) {
	v := &viewer{c: c, out: make(chan frame, viewerQueue), gone: make(chan struct{})}
	go v.write()
	t.mu.Lock()
	v.out <- frame{Hello, []byte(t.what)}
	// A program on the alternate screen draws the whole of it again when
	// it is told the size; any other is shown its last lines.
	if !t.modes.AltScreen() {
		if past := t.past(); len(past) > 0 {
			v.out <- frame{Data, past}
		}
	}
	if state := t.modes.State(); len(state) > 0 {
		v.out <- frame{Data, state}
	}
	t.viewers[v] = struct{}{}
	n := len(t.viewers)
	t.window(rows, cols, true)
	t.mu.Unlock()
	// A program that has suspended itself, as Claude Code does at Ctrl-Z,
	// waits to be told to go on, which a shell's fg would do. No shell is
	// here to do it, so whoever arrives finds the program going on.
	t.Signal(syscall.SIGCONT)
	t.log("a terminal joined the program's: %d attached", n)
	var keys Keys
	for {
		kind, p, err := ReadFrame(c)
		if err != nil {
			break
		}
		switch kind {
		case Data:
			t.input(p)
			if slices.Contains(keys.Presses(p), Press('Z')) {
				// The same, once the program has had time to suspend
				// itself. It does nothing to one that has not, nor to a
				// job that a shell has suspended, which is no longer in
				// front.
				time.AfterFunc(resume, func() { t.Signal(syscall.SIGCONT) })
			}
		case Resize:
			if len(p) == 4 {
				t.mu.Lock()
				t.window(binary.BigEndian.Uint16(p), binary.BigEndian.Uint16(p[2:]), false)
				t.mu.Unlock()
			}
		}
	}
	t.mu.Lock()
	delete(t.viewers, v)
	n = len(t.viewers)
	t.mu.Unlock()
	close(v.gone)
	t.log("a terminal left the program's: %d attached", n)
}

// Type types something into the program, as an attached terminal would.
func (t *Terminal) Type(p []byte) error {
	t.mu.Lock()
	r := t.run
	t.mu.Unlock()
	if r == nil {
		return errors.New("the program does not run")
	}
	_, err := r.master.Write(p)
	return err
}

// input passes on what an attached terminal typed. With no run alive, it
// is only a sign that somebody is there.
func (t *Terminal) input(p []byte) {
	t.mu.Lock()
	r := t.run
	t.mu.Unlock()
	if r == nil {
		select {
		case t.typed <- struct{}{}:
		default:
		}
		return
	}
	r.master.Write(p)
}

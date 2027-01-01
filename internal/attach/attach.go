// Package attach lets the owner attach a terminal to an agent: OpenCode's
// terminal interface, or another program the box offers by name, such as a
// shell, started inside the box by the supervisor, so that it carries the
// same restrictions as the agent.
//
// The supervisor listens on a socket in a folder the root service binds
// into the box. For each connection it opens a pseudo-terminal in the box,
// starts the command on it, and relays: the client's keystrokes and window
// sizes in, the terminal's output back, and finally the command's exit
// status. Every message is a frame: one byte of kind, four bytes of length,
// then the payload.
package attach

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Frame kinds.
const (
	Data   = 0 // bytes for, or from, the terminal
	Resize = 1 // the client's window: rows and columns, two bytes each
	Exit   = 2 // the command ended: its exit status, four bytes
	Term   = 3 // the client's terminal type, such as xterm-256color
	// Program names the program the client wants, when not the box's
	// usual one. It comes before every other frame. A server of a release
	// before it closes the connection at once.
	Program = 4
	// Args, after Program, asks the program to run one command, its words
	// separated by zero bytes, without a terminal: Data frames then carry
	// its input and output, Stderr its errors, and EOF the end of its
	// input.
	Args   = 5
	Stderr = 6
	EOF    = 7
)

const maxFrame = 1 << 20

var termName = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	head := make([]byte, 5, 5+len(payload))
	head[0] = kind
	binary.BigEndian.PutUint32(head[1:], uint32(len(payload)))
	_, err := w.Write(append(head, payload...))
	return err
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("a frame of %d bytes", n)
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	return head[0], p, err
}

// ResizePayload encodes a window size.
func ResizePayload(rows, cols uint16) []byte {
	return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, rows), cols)
}

// openPTY opens a new pseudo-terminal pair.
func openPTY() (master, slave *os.File, err error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		m.Close()
		return nil, nil, err
	}
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		m.Close()
		return nil, nil, err
	}
	s, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return nil, nil, err
	}
	return m, s, nil
}

func setSize(f *os.File, rows, cols uint16) error {
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
}

// Server starts Command for each connection, or the program in Programs
// that the client names.
type Server struct {
	// Command returns the command to start for a terminal of the given
	// type, without the terminal itself.
	Command func(term string) *exec.Cmd
	// Programs are the other commands a client may ask for by name.
	Programs map[string]func(term string) *exec.Cmd
	// Runs are the programs that can also run one command without a
	// terminal, by name.
	Runs map[string]func(args []string) *exec.Cmd
	// Terminal, if set, is the box's lasting terminal, which a client that
	// names no program joins, in place of being given Command on a
	// terminal of its own.
	Terminal *Terminal
	// Log reports each attachment.
	Log func(format string, args ...any)
	// RefuseInside refuses connections from inside the server's own box,
	// so that only `attach` on the host can open a terminal, never the
	// agent's commands. The kernel reports a connecting process's id as
	// seen from the server's box, and as 0 for a process outside it.
	RefuseInside bool
}

// Serve answers connections on l until it is closed.
func (s *Server) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.serve(c)
	}
}

func (s *Server) serve(c net.Conn) {
	defer c.Close()
	if s.RefuseInside {
		peer, err := Peer(c)
		if err != nil {
			s.Log("attach: refused a terminal: %v", err)
			return
		}
		if peer.Pid != 0 {
			s.Log("attach: refused a terminal from inside the box (process %d)", peer.Pid)
			return
		}
	}
	// The client may name a program and give its terminal's type, then
	// gives its window's size.
	command := s.Command
	termType := "xterm-256color"
	named := ""
	kind, p, err := ReadFrame(c)
	if err == nil && kind == Program {
		named = string(p)
		program, ok := s.Programs[named]
		if !ok {
			s.Log("attach: refused a terminal for %q, which this box does not offer", named)
			WriteFrame(c, Data, []byte(fmt.Sprintf("this box does not offer %q\r\n", named)))
			WriteFrame(c, Exit, binary.BigEndian.AppendUint32(nil, 1))
			return
		}
		command = program
		kind, p, err = ReadFrame(c)
		if err == nil && kind == Args {
			run, ok := s.Runs[named]
			if !ok || len(p) == 0 {
				s.Log("attach: refused a command for %q, which cannot run one", named)
				WriteFrame(c, Stderr, []byte(fmt.Sprintf("%q in this box cannot run a command\n", named)))
				WriteFrame(c, Exit, binary.BigEndian.AppendUint32(nil, 1))
				return
			}
			s.runCommand(c, run(strings.Split(string(p), "\x00")))
			return
		}
	}
	if err == nil && kind == Term {
		if t := string(p); termName.MatchString(t) {
			termType = t
		}
		kind, p, err = ReadFrame(c)
	}
	if err != nil || kind != Resize || len(p) != 4 {
		return
	}
	if named == "" && s.Terminal != nil {
		s.Terminal.join(c, binary.BigEndian.Uint16(p), binary.BigEndian.Uint16(p[2:]))
		return
	}
	master, slave, err := openPTY()
	if err != nil {
		s.Log("attach: no terminal: %v", err)
		WriteFrame(c, Data, []byte("could not open a terminal in the box: "+err.Error()+"\r\n"))
		WriteFrame(c, Exit, binary.BigEndian.AppendUint32(nil, 1))
		return
	}
	defer master.Close()
	setSize(master, binary.BigEndian.Uint16(p), binary.BigEndian.Uint16(p[2:]))
	cmd := command(termType)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		s.Log("attach: %v", err)
		WriteFrame(c, Data, []byte("could not start: "+err.Error()+"\r\n"))
		WriteFrame(c, Exit, binary.BigEndian.AppendUint32(nil, 1))
		return
	}
	slave.Close()
	s.Log("attached a terminal: process %d", cmd.Process.Pid)

	var wmu sync.Mutex
	send := func(kind byte, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return WriteFrame(c, kind, b)
	}
	// Keystrokes and window sizes in.
	go func() {
		for {
			kind, p, err := ReadFrame(c)
			if err != nil {
				// The client went away: end the command.
				cmd.Process.Signal(syscall.SIGHUP)
				return
			}
			switch kind {
			case Data:
				master.Write(p)
			case Resize:
				if len(p) == 4 {
					setSize(master, binary.BigEndian.Uint16(p), binary.BigEndian.Uint16(p[2:]))
				}
			}
		}
	}()
	// Output back, until the terminal closes.
	buf := make([]byte, 32*1024)
	for {
		n, err := master.Read(buf)
		if n > 0 {
			if send(Data, buf[:n]) != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	err = cmd.Wait()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	s.Log("detached process %d: exit status %d", cmd.Process.Pid, code)
	send(Exit, binary.BigEndian.AppendUint32(nil, uint32(int32(code))))
}

// runCommand runs one command without a terminal for a client: its input
// from Data frames until EOF, its output and errors back as Data and Stderr
// frames, and its exit status last.
func (s *Server) runCommand(c net.Conn, cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := cmd.StdinPipe()
	var stdout, stderr io.ReadCloser
	if err == nil {
		stdout, err = cmd.StdoutPipe()
	}
	if err == nil {
		stderr, err = cmd.StderrPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		s.Log("attach: %v", err)
		WriteFrame(c, Stderr, []byte("could not start: "+err.Error()+"\n"))
		WriteFrame(c, Exit, binary.BigEndian.AppendUint32(nil, 1))
		return
	}
	s.Log("ran a command: process %d", cmd.Process.Pid)
	var wmu sync.Mutex
	send := func(kind byte, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return WriteFrame(c, kind, b)
	}
	go func() {
		for {
			kind, p, err := ReadFrame(c)
			if err != nil {
				// The client went away: end the command.
				stdin.Close()
				cmd.Process.Signal(syscall.SIGHUP)
				return
			}
			switch kind {
			case Data:
				stdin.Write(p)
			case EOF:
				stdin.Close()
			}
		}
	}()
	var wg sync.WaitGroup
	relay := func(r io.Reader, kind byte) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 && send(kind, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}
	wg.Add(2)
	go relay(stdout, Data)
	go relay(stderr, Stderr)
	wg.Wait()
	err = cmd.Wait()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code = exit.ExitCode(); code < 0 {
			code = 128 + int(exit.Sys().(syscall.WaitStatus).Signal())
		}
	}
	s.Log("ran process %d: exit status %d", cmd.Process.Pid, code)
	send(Exit, binary.BigEndian.AppendUint32(nil, uint32(int32(code))))
}

// Peer is the process that connected to c, as seen from this process's box:
// its id is 0 if it is outside the box.
func Peer(c net.Conn) (*unix.Ucred, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return nil, errors.New("not a Unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	return cred, credErr
}

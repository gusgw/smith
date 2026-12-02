// Package attach lets the owner attach a terminal to an agent: OpenCode's
// terminal interface, started inside the box by the supervisor, so that it
// carries the same restrictions as the agent.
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

// Server starts Command for each connection.
type Server struct {
	// Command returns the command to start for a terminal of the given
	// type, without the terminal itself.
	Command func(term string) *exec.Cmd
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
		if pid, err := peerPID(c); err != nil || pid != 0 {
			s.Log("attach: refused a terminal from inside the box (process %d)", pid)
			return
		}
	}
	// The client may give its terminal's type, then gives its window's
	// size.
	termType := "xterm-256color"
	kind, p, err := ReadFrame(c)
	if err == nil && kind == Term {
		if t := string(p); termName.MatchString(t) {
			termType = t
		}
		kind, p, err = ReadFrame(c)
	}
	if err != nil || kind != Resize || len(p) != 4 {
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
	cmd := s.Command(termType)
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

// peerPID is the id of the process that connected to c, as seen from this
// process's box: 0 if it is outside the box.
func peerPID(c net.Conn) (int32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return -1, errors.New("not a Unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if credErr != nil {
		return -1, credErr
	}
	return cred.Pid, nil
}

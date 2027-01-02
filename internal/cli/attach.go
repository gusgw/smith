package cli

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"smith/internal/attach"
	"smith/internal/name"
)

// attachTo attaches the terminal to an agent: OpenCode's terminal
// interface, started in the box by its supervisor, on the agent's own
// session. Quitting the interface detaches; the agent goes on. For an agent
// that runs a program of its owner's, it joins the program's own terminal,
// which is left with a key of its own (terminal.go).
func attachTo(args []string, e *Env) error { return terminalIn(args, "attach", "", e) }

// shellIn opens a shell in an agent's box for the owner, started by its
// supervisor and restricted as the agent's commands are. Leaving the shell
// leaves the agent running. With -- and a command, it runs that command
// there instead, without a terminal, and ends with its exit status.
func shellIn(args []string, e *Env) error {
	if len(args) > 1 {
		if args[1] != "--" || len(args) < 3 {
			return fail("a command for the box comes after --", "run "+name.Command()+" shell AGENT -- COMMAND [ARGS...]")
		}
		if e.looking() {
			return wouldOpen(args[0], "shell", args[2:], e)
		}
		return runIn(args[0], args[2:], e)
	}
	return terminalIn(args, "shell", "shell", e)
}

// ExitStatus is a command's exit status, which the command line ends with
// and says nothing more about.
type ExitStatus int

func (s ExitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }

// terminalService connects to the agent's terminal service, checking that
// the other end is the agent's box.
func terminalService(agent, verb string, e *Env) (*net.UnixConn, error) {
	if err := ownersTerminal(agent, verb, e); err != nil {
		return nil, err
	}
	conn, err := net.Dial("unix", e.attachSocket(agent))
	if err != nil {
		return nil, notRunning(agent, err)
	}
	c := conn.(*net.UnixConn)
	// The folder is shared with the box, so check, before sending anything,
	// that the other end is the agent's box and not something planted there.
	if err := e.peerCheck(c, agent); err != nil {
		c.Close()
		return nil, fail("refused to "+verb+": "+err.Error(), "restart the agent: "+name.Command()+" stop "+agent+", then start")
	}
	return c, nil
}

// ownersTerminal refuses root, whose terminal is not the owner's.
func ownersTerminal(agent, verb string, e *Env) error {
	if e.Root() {
		return fail(verb+" as the owner, not as root", "run "+name.Command()+" "+verb+" "+agent+" without sudo")
	}
	return nil
}

// notRunning says that an agent's terminal service does not answer.
func notRunning(agent string, err error) error {
	return fail(fmt.Sprintf("%s is not running, or its box has no terminal service (%v)", agent, err),
		"start it with "+name.Command()+" start "+agent)
}

// runIn runs one command in an agent's box without a terminal: this
// command's input goes to it, its output and errors come back apart, and
// this command ends with its exit status.
func runIn(agent string, words []string, e *Env) error {
	for _, w := range words {
		if strings.ContainsRune(w, 0) {
			return fail("a command's words cannot hold a zero byte", "")
		}
	}
	c, err := terminalService(agent, "shell", e)
	if err != nil {
		return err
	}
	defer c.Close()
	attach.WriteFrame(c, attach.Program, []byte("shell"))
	if err := attach.WriteFrame(c, attach.Args, []byte(strings.Join(words, "\x00"))); err != nil {
		return err
	}
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := e.stdin().Read(buf)
			if n > 0 && attach.WriteFrame(c, attach.Data, buf[:n]) != nil {
				return
			}
			if err != nil {
				attach.WriteFrame(c, attach.EOF, nil)
				return
			}
		}
	}()
	heard := false
	for {
		kind, p, err := attach.ReadFrame(c)
		if err != nil {
			if !heard {
				return fail(agent+"'s box was started by an older release, which cannot run a command", "restart the agent: "+name.Command()+" restart "+agent)
			}
			return errors.New("the connection to the box ended")
		}
		heard = true
		switch kind {
		case attach.Data:
			e.Out.Write(p)
		case attach.Stderr:
			e.Err.Write(p)
		case attach.Exit:
			if code := int32(binary.BigEndian.Uint32(p)); code != 0 {
				return ExitStatus(code)
			}
			return nil
		}
	}
}

// terminalIn connects the terminal to a program in an agent's box: the
// box's usual one, OpenCode's interface, or the one named by program. verb
// is the command the owner typed.
func terminalIn(args []string, verb, program string, e *Env) error {
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	agent := args[0]
	if e.looking() {
		return wouldOpen(agent, verb, nil, e)
	}
	// Whether the agent runs is said before whether there is a terminal.
	c, err := terminalService(agent, verb, e)
	if err != nil {
		return err
	}
	defer c.Close()
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		return fail(verb+" needs a terminal", "run it in a terminal, not with its input or output redirected, or run one command with "+
			name.Command()+" shell "+agent+" -- COMMAND")
	}
	if program != "" {
		attach.WriteFrame(c, attach.Program, []byte(program))
	}
	if t := os.Getenv("TERM"); t != "" {
		attach.WriteFrame(c, attach.Term, []byte(t))
	}
	cols, rows, err := term.GetSize(out)
	if err != nil {
		cols, rows = 80, 24
	}
	if err := attach.WriteFrame(c, attach.Resize, attach.ResizePayload(uint16(rows), uint16(cols))); err != nil {
		return err
	}
	saved, err := term.MakeRaw(in)
	if err != nil {
		return err
	}
	defer term.Restore(in, saved)

	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			if cols, rows, err := term.GetSize(out); err == nil {
				attach.WriteFrame(c, attach.Resize, attach.ResizePayload(uint16(rows), uint16(cols)))
			}
		}
	}()
	joined := &lasting{agent: agent}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 && joined.greeted.Load() && joined.leaves(buf[:n], time.Now()) {
				// Closing the connection is all that leaving takes: the
				// program is told nothing.
				joined.left.Store(true)
				c.Close()
				return
			}
			if n > 0 && attach.WriteFrame(c, attach.Data, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	heard := false
	for {
		kind, p, err := attach.ReadFrame(c)
		if err != nil && joined.greeted.Load() {
			os.Stdout.Write(joined.restore())
			term.Restore(in, saved)
			return joined.ended(e.Out)
		}
		if err != nil {
			// A supervisor of a release before named programs closes the
			// connection without a word when it is asked for one.
			if program != "" && !heard {
				return fail(agent+"'s box was started by an older release, which cannot "+verb, "restart the agent: "+name.Command()+" restart "+agent)
			}
			return errors.New("the connection to the box ended")
		}
		heard = true
		switch kind {
		case attach.Hello:
			joined.hello(string(p), os.Stdout)
		case attach.Data:
			if joined.greeted.Load() {
				joined.shown(p)
			}
			os.Stdout.Write(p)
		case attach.Exit:
			// A shell ends with its last command's status, which says
			// nothing about the shell itself.
			if code := int32(binary.BigEndian.Uint32(p)); code != 0 && program == "" {
				term.Restore(in, saved)
				fmt.Fprintf(e.Err, "\nOpenCode's interface ended with status %d; %s goes on.\n", code, agent)
			}
			return nil
		}
	}
}

// peerInBox checks that the process at the other end of the socket runs as
// this user inside the agent's box.
func peerInBox(c *net.UnixConn, agent string) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if int(cred.Uid) != os.Getuid() {
		return fmt.Errorf("the socket's other end runs as user %d, not as you", cred.Uid)
	}
	cg, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", cred.Pid))
	if err != nil {
		return err
	}
	if !strings.Contains(string(cg), "/"+name.BoxUnit(agent)+"/") {
		return fmt.Errorf("the socket's other end, process %d, is not in %s's box", cred.Pid, agent)
	}
	return nil
}

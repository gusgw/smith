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

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"smith/internal/attach"
	"smith/internal/name"
	"smith/internal/units"
)

// attachTo attaches the terminal to an agent: OpenCode's terminal
// interface, started in the box by its supervisor, on the agent's own
// session. Quitting the interface detaches; the agent goes on.
func attachTo(args []string, e *Env) error {
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	agent := args[0]
	if e.Root() {
		return fail("attach as the owner, not as root", "run "+name.Command()+" attach "+agent+" without sudo")
	}
	in, out := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(in) || !term.IsTerminal(out) {
		return fail("attach needs a terminal", "run it in a terminal, not with its input or output redirected")
	}
	conn, err := net.Dial("unix", units.AttachSocket(agent))
	if err != nil {
		return fail(fmt.Sprintf("%s is not running, or its box has no terminal service (%v)", agent, err),
			"start it with "+name.Command()+" start "+agent)
	}
	c := conn.(*net.UnixConn)
	defer c.Close()
	// The folder is shared with the box, so check, before sending anything,
	// that the other end is the agent's box and not something planted there.
	if err := peerInBox(c, agent); err != nil {
		return fail("refused to attach: "+err.Error(), "restart the agent: "+name.Command()+" stop "+agent+", then start")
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
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 && attach.WriteFrame(c, attach.Data, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		kind, p, err := attach.ReadFrame(c)
		if err != nil {
			return errors.New("the connection to the box ended")
		}
		switch kind {
		case attach.Data:
			os.Stdout.Write(p)
		case attach.Exit:
			if code := int32(binary.BigEndian.Uint32(p)); code != 0 {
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

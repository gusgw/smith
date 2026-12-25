package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/attach"
	"smith/internal/restrict"
)

// child is one run of OpenCode's server.
//
// OpenCode can serve only on a port, and any program on the machine may
// listen on a port that nothing uses. So whatever answers there while
// OpenCode is not running could be anyone, and would be given the owner's
// messages and OpenCode's password by whoever took it for OpenCode. The
// supervisor therefore passes a connection on only when this very process
// holds the port (dial), and nobody else connects to the port directly.
type child struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	port  string
	// serving is closed once the process listens on the port, and done
	// receives its end.
	serving chan struct{}
	done    chan error
	// fd is the process's listening socket, as a link in /proc, and socket
	// what it leads to. Both are set before serving is closed.
	fd, socket string
}

// startOpenCode starts OpenCode's server, under its restriction, with its
// input held open.
func startOpenCode(restrictBin, bin, port, dir string, env []string) (*child, error) {
	cmd := exec.Command(restrictBin, "opencode", port, "--", bin, "serve", "--stdio", "--hostname", "127.0.0.1", "--port", port)
	cmd.Dir = dir
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &child{cmd: cmd, stdin: stdin, port: port, serving: make(chan struct{}), done: make(chan error, 1)}
	go func() {
		r := bufio.NewReader(stdout)
		if line, err := r.ReadString('\n'); err == nil {
			if c.fd, c.socket, err = listening(cmd.Process.Pid, port); err != nil {
				log.Printf("OpenCode says that it serves, but it does not: %v", err)
			} else {
				log.Printf("OpenCode is serving: %s", strings.TrimSpace(line))
				close(c.serving)
			}
		}
		io.Copy(os.Stderr, r)
	}()
	go func() { c.done <- cmd.Wait() }()
	return c, nil
}

// listening finds the socket by which a process listens on a port of
// 127.0.0.1: its link among the process's open files, and what that link
// leads to.
func listening(pid int, port string) (fd, socket string, err error) {
	table, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return "", "", err
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return "", "", err
	}
	const listen = "0A"
	held := map[string]bool{}
	for _, line := range bytes.Split(table, []byte("\n")) {
		// The entry's number, the two addresses, the state, and further on
		// the number of the socket.
		f := strings.Fields(string(line))
		if len(f) > 9 && f[3] == listen && strings.HasSuffix(f[1], fmt.Sprintf(":%04X", n)) {
			held["socket:["+f[9]+"]"] = true
		}
	}
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, err := os.ReadDir(dir)
	if err != nil {
		return "", "", err
	}
	for _, e := range fds {
		link := filepath.Join(dir, e.Name())
		if to, err := os.Readlink(link); err == nil && held[to] {
			return link, to, nil
		}
	}
	return "", "", fmt.Errorf("its process does not hold port %s", port)
}

var errNotServing = errors.New("OpenCode is not serving")

// dial connects to OpenCode's server, and to nothing else. While a process
// holds a listening socket nobody else can listen on its port, and it opens
// that socket once; so if it still holds the socket after the connection
// is made, the connection is to it.
func (c *child) dial() (net.Conn, error) {
	select {
	case <-c.serving:
	default:
		return nil, errNotServing
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+c.port, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if to, err := os.Readlink(c.fd); err != nil || to != c.socket {
		conn.Close()
		return nil, errNotServing
	}
	return conn, nil
}

// portTaken reports whether another program listens on the port, which is
// asked only when OpenCode does not run.
func portTaken(port string) bool {
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		return errors.Is(err, unix.EADDRINUSE)
	}
	l.Close()
	return false
}

// server is OpenCode's server as the supervisor offers it: the run of now,
// whichever that is.
type server struct {
	mu  sync.Mutex
	now *child
}

func (s *server) set(c *child) {
	s.mu.Lock()
	s.now = c
	s.mu.Unlock()
}

// relay passes every connection made to l on to OpenCode, until l is
// closed. A connection that allowed refuses, or that comes while OpenCode
// is not serving, is closed at once: the bridge and the terminal interface
// try again by themselves.
func (s *server) relay(l net.Listener, allowed func(net.Conn) error) {
	for {
		in, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("taking a connection to OpenCode: %v", err)
			time.Sleep(time.Second)
			continue
		}
		go func() {
			defer in.Close()
			if allowed != nil {
				if err := allowed(in); err != nil {
					log.Printf("refused a connection to OpenCode: %v", err)
					return
				}
			}
			s.mu.Lock()
			c := s.now
			s.mu.Unlock()
			if c == nil {
				return
			}
			out, err := c.dial()
			if err != nil {
				return
			}
			defer out.Close()
			join(in, out)
		}()
	}
}

// join copies between two connections until either ends. Nothing that
// speaks to OpenCode closes only one half of a connection.
func join(a, b net.Conn) {
	ended := make(chan struct{}, 2)
	oneWay := func(to, from net.Conn) {
		io.Copy(to, from)
		ended <- struct{}{}
	}
	go oneWay(a, b)
	go oneWay(b, a)
	<-ended
}

// forBridge serves OpenCode to the agent's bridge on a socket in a folder
// that only the owner and the bridge's account can enter. Of those, only
// the bridge's account is served, and only from outside the box.
func (s *server) forBridge(sock string, bridge uint32) error {
	os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	// Any account may connect that can reach it, which the folder decides.
	if err := os.Chmod(sock, 0o666); err != nil {
		return err
	}
	go s.relay(l, func(c net.Conn) error {
		peer, err := attach.Peer(c)
		if err != nil {
			return err
		}
		if peer.Uid != bridge || peer.Pid != 0 {
			return fmt.Errorf("it came from process %d of the account %d, which is not the bridge", peer.Pid, peer.Uid)
		}
		return nil
	})
	return nil
}

// forTerminal serves OpenCode to the terminal interface, which knows a
// server only by a port, and returns that port. The supervisor holds it as
// long as the box runs, so that nobody can take it. It is one of the
// agents' ports, which the agent's commands cannot reach, from the end of
// the range that no agent has been given.
func (s *server) forTerminal() (string, error) {
	for p := restrict.LastPort; p >= restrict.FirstPort; p-- {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		go s.relay(l, nil)
		return strconv.Itoa(p), nil
	}
	return "", fmt.Errorf("no port between %d and %d is free", restrict.FirstPort, restrict.LastPort)
}

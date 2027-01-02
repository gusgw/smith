package judge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/judgeproto"
)

// Listen makes the judge's socket at path, for the account that owns the
// folder and its group. The folder is the bridge's to enter and no one
// else's, so only the bridge can reach the socket.
func Listen(path string) (*net.UnixListener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Serve answers the bridge on l until ctx ends. only, unless it is
// negative, is the one user id that is answered: the bridge's. Each
// connection carries one message and its answer.
func (j *Judge) Serve(ctx context.Context, l *net.UnixListener, only int) error {
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			j.serve(ctx, conn, only)
		}()
	}
}

func (j *Judge) serve(ctx context.Context, conn *net.UnixConn, only int) {
	say := func(a judgeproto.Answer) {
		b, _ := json.Marshal(a)
		conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		conn.Write(append(b, '\n'))
	}
	if uid, err := peerUID(conn); err != nil || only >= 0 && uid != only {
		j.s.Log("refused a connection that is not the bridge's")
		say(judgeproto.Answer{Error: "only the agent's bridge is answered"})
		return
	}
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := judgeproto.ReadLine(bufio.NewReaderSize(conn, 64<<10), judgeproto.MaxLine)
	if err != nil {
		say(judgeproto.Answer{Error: fmt.Sprintf("the message could not be read: %v", err)})
		return
	}
	var m judgeproto.Message
	if err := json.Unmarshal(line, &m); err != nil {
		say(judgeproto.Answer{Error: "the message is not in its form"})
		return
	}
	switch m.Op {
	case judgeproto.Consider:
		// The request is judged to its end even if the bridge goes away
		// meanwhile, so that the record has it; only the judge's own end
		// cuts it short.
		say(j.Consider(ctx, &m))
	case judgeproto.Answered:
		say(j.Answered(&m))
	default:
		say(judgeproto.Answer{Error: "the message asks for nothing that is known"})
	}
}

// peerUID is the user id of the process at the other end of a connection.
func peerUID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) { cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, err
	}
	if cerr != nil {
		return 0, cerr
	}
	return int(cred.Uid), nil
}

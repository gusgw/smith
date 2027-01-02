package rootd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"smith/internal/name"
	"smith/internal/units"
)

// The key holder commands the command line may run through the root
// service, with the number of arguments each takes.
var keyholderCommands = map[string]int{"login": 2, "invites": 1, "verify": 1, "devices": 0, "whoami": 0, "recover": 3, "logout": 0,
	"others": 0, "seal": 1, "rooms": 0, "adopt": 0}

var argRe = regexp.MustCompile(`^[A-Za-z0-9@:._ ()=+-]{1,200}$`)

// keyholderArgv is the systemd-run command that runs a key holder command
// as the agent's key holder account, with the same credential and settings
// as its service, and its input and output piped to the caller.
func (s *Server) keyholderArgv(agent string, args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New("no key holder command")
	}
	n, ok := keyholderCommands[args[0]]
	if !ok || len(args)-1 != n {
		return nil, fmt.Errorf("%q is not a key holder command the command line may run", strings.Join(args, " "))
	}
	for _, a := range args[1:] {
		if !argRe.MatchString(a) {
			return nil, fmt.Errorf("the argument %q is not allowed", a)
		}
	}
	dir := s.agentDir(agent)
	k := units.KeyHolderUser(agent)
	argv := []string{"systemd-run", "--pipe", "--wait", "--quiet", "--collect",
		"--uid=" + k, "--gid=" + k,
		"--property=LoadCredential=passphrase:" + filepath.Join(dir, "passphrase"),
		"--property=EnvironmentFile=" + filepath.Join(dir, "keyholder.env"),
		"--property=NoNewPrivileges=yes", "--property=ProtectSystem=strict", "--property=ProtectHome=yes",
		"--property=ReadWritePaths=" + filepath.Join(dir, "keyholder"),
		"--", filepath.Join(s.LibDir, name.KeyHolder())}
	return append(argv, args...), nil
}

// streamKeyholder runs a key holder command for a caller: the caller's
// lines go to its input; its output lines come back as they are, its log
// lines as {"type":"log"}, and a last line {"type":"exit"} gives its exit
// code.
func (s *Server) streamKeyholder(ctx context.Context, conn net.Conn, rest *bufio.Reader, r Request) {
	send := func(v any) {
		b, _ := json.Marshal(v)
		conn.Write(append(b, '\n'))
	}
	fail := func(msg string) { send(map[string]any{"type": "exit", "code": -1, "error": msg}) }
	a, err := s.readAgent(r.Agent)
	if err != nil {
		fail(err.Error())
		return
	}
	if !a.inMatrix() {
		fail(noMatrix(a, "it has no key holder to ask"))
		return
	}
	if why := noDevice(a, r.Args); why != "" {
		fail(why)
		return
	}
	if r.Look != nil {
		if len(r.Args) != 1 || r.Args[0] != "whoami" {
			fail("a key holder command cannot be asked only what it would do; nothing was done")
			return
		}
		s.whoamiByRecord(a, send)
		return
	}
	// Repairs the agent's accounts and folders, as after an upgrade.
	if err := s.setUpServices(ctx, *a); err != nil {
		fail(err.Error())
		return
	}
	// Only whoami, which only reads the store, may run beside the key
	// holder's service; the others would use its Matrix device at once.
	readOnly := len(r.Args) > 0 && r.Args[0] == "whoami"
	if s.Units != nil && !readOnly {
		if out, _ := s.Units.Run(ctx, "systemctl", "is-active", name.KeyHolder()+"@"+r.Agent+".service"); strings.TrimSpace(string(out)) == "active" {
			fail(fmt.Sprintf("the key holder of %s is running; stop the agent first", r.Agent))
			return
		}
	}
	argv, err := s.keyholderArgv(r.Agent, r.Args)
	if err != nil {
		fail(err.Error())
		return
	}
	if !readOnly {
		// Nor may the agent be started until the command has ended.
		if _, busy := s.atKeys.LoadOrStore(r.Agent, r.Args[0]); busy {
			fail(fmt.Sprintf("another command is at work on the keys of %s; let it finish first", r.Agent))
			return
		}
		defer s.atKeys.Delete(r.Agent)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		fail(err.Error())
		return
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	forward := func(r io.Reader, wrap bool) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			mu.Lock()
			if wrap {
				send(map[string]any{"type": "log", "text": sc.Text()})
			} else {
				conn.Write(append(sc.Bytes(), '\n'))
			}
			mu.Unlock()
		}
	}
	wg.Add(2)
	go forward(stdout, false)
	go forward(stderr, true)
	go func() {
		io.Copy(stdin, rest)
		stdin.Close()
	}()
	wg.Wait()
	err = cmd.Wait()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		code = -1
	}
	mu.Lock()
	send(map[string]any{"type": "exit", "code": code})
	mu.Unlock()
}

// identity is what an agent's key holder says of itself.
type identity struct {
	LoggedIn bool   `json:"logged_in"`
	Owner    string `json:"owner"`
	// Identity is the public key of the owner's Matrix identity that the
	// agent has confirmed.
	Identity string `json:"identity"`
	// UserID is the agent's own Matrix id, and Self the public key of its
	// own Matrix identity, which the agents that share a room with it are
	// given (shared.go).
	UserID string `json:"user_id"`
	Self   string `json:"self"`
}

// whoami asks an agent's key holder about itself, running or not.
func (s *Server) whoami(ctx context.Context, agent string) (identity, error) {
	var id identity
	argv, err := s.keyholderArgv(agent, []string{"whoami"})
	if err != nil {
		return id, err
	}
	if s.Units == nil {
		return id, errors.New("units are not managed here")
	}
	out, err := s.Units.Run(ctx, argv...)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, `"logged_in"`) && json.Unmarshal([]byte(line), &id) == nil {
			return id, nil
		}
	}
	return id, fmt.Errorf("its key holder could not be asked (%v: %s)", err, strings.TrimSpace(string(out)))
}

// notReady says why an agent's key holder cannot run yet, or "" if it can:
// it must be logged in and must have compared emoji with the owner.
func (s *Server) notReady(ctx context.Context, agent string) string {
	id, err := s.whoami(ctx, agent)
	switch {
	case err != nil:
		return err.Error()
	case !id.LoggedIn:
		return "it is not logged in to Matrix"
	case id.Owner == "":
		return "it has not compared emoji with you"
	}
	return ""
}

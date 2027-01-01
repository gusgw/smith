// Command supervisor runs first inside an agent's box (after nspawn's stub
// init) and starts OpenCode's server, or, in a box that runs a program of
// the owner's in its place, that program (program.go). OpenCode in its
// --stdio mode stops when its standard input closes, and inside a service
// the box's input is empty, so the supervisor holds that input open, and
// closes it to stop OpenCode cleanly when it is asked to stop.
//
// Its settings come from the environment the root service sets; none of
// them is secret. The server's password is read from a file.
//
//	SUPERVISOR_OPENCODE        the OpenCode program
//	SUPERVISOR_RESTRICT        the program that restricts OpenCode and the
//	                           agent's commands (cmd/restrict)
//	SUPERVISOR_PORT            the port on 127.0.0.1 chosen for the agent
//	SUPERVISOR_SERVER_SOCKET   where to serve OpenCode to the bridge
//	SUPERVISOR_BRIDGE_UID      the bridge's account, the only one served there
//	SUPERVISOR_PASSWORD_FILE   the server password
//	SUPERVISOR_WORKDIR         the agent's working folder
//	SUPERVISOR_ATTACH_SOCKET   where to serve attached terminals (optional)
//	SUPERVISOR_SESSION         the agent's OpenCode session, for them
//
// Every attached terminal runs OpenCode's interface on the agent's session,
// started here so that it carries the box's restrictions. The interface and
// the bridge reach OpenCode only through the supervisor, which makes sure
// that it is OpenCode that answers (see child.go).
//
// OpenCode runs under its own restriction, and every command it runs for
// the agent under the commands' restriction. Before OpenCode first starts,
// the supervisor proves with a test command that both are in force, and
// refuses to start OpenCode if they are not.
package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/version"
)

// slowStart is how long OpenCode may take to serve before attached
// terminals are offered without it.
const slowStart = 30 * time.Second

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("%s %s\n", name.Supervisor(), version.Version)
		return
	}
	log.SetFlags(0)
	log.SetPrefix(name.Supervisor() + ": ")
	if len(os.Args) == 2 && os.Args[1] == "channel" {
		os.Exit(runChannel(os.Stdin, os.Stdout))
	}
	if len(os.Args) == 2 && os.Args[1] == "hook" {
		os.Exit(runHook(os.Stdin, os.Stdout))
	}
	os.Exit(run())
}

// bridgeUID is the account of the agent's bridge.
func bridgeUID() (uint32, error) {
	uid, err := strconv.ParseUint(os.Getenv("SUPERVISOR_BRIDGE_UID"), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("SUPERVISOR_BRIDGE_UID is not an account's number: %v", err)
	}
	return uint32(uid), nil
}

func run() int {
	// A box that runs a program of the owner's has no OpenCode (program.go).
	if file := os.Getenv("SUPERVISOR_PROGRAM"); file != "" {
		return runProgram(file)
	}
	get := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			log.Printf("%s is not set", k)
			os.Exit(78)
		}
		return v
	}
	bin, port, pwFile, dir := get("SUPERVISOR_OPENCODE"), get("SUPERVISOR_PORT"), get("SUPERVISOR_PASSWORD_FILE"), get("SUPERVISOR_WORKDIR")
	restrictBin := get("SUPERVISOR_RESTRICT")
	pw, err := os.ReadFile(pwFile)
	if err != nil {
		log.Printf("reading the server password: %v", err)
		return 78
	}
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SUPERVISOR_") {
			env = append(env, e)
		}
	}
	env = append(env, opencode.Env()...)
	if err := prove(restrictBin, port, dir, env); err != nil {
		log.Printf("refusing to start OpenCode: %v", err)
		return 78
	}
	// The owner's shell has what the agent's commands have, and so not the
	// password, which OpenCode removes from the environment its tools
	// inherit.
	shell := shellCommand(restrictBin, dir, os.Getenv("SUPERVISOR_AGENT"), env)
	run := shellRun(restrictBin, dir, env)
	env = append(env, "OPENCODE_PASSWORD="+strings.TrimSpace(string(pw)))
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	srv := &server{}
	if sock := os.Getenv("SUPERVISOR_SERVER_SOCKET"); sock != "" {
		uid, err := bridgeUID()
		if err != nil {
			log.Print(err)
			return 78
		}
		if err := srv.forBridge(sock, uid); err != nil {
			log.Printf("serving OpenCode to the bridge: %v", err)
			return 1
		}
	}
	// The root service takes the socket for attached terminals as the sign
	// that the box stays up, so it is opened once OpenCode serves, or is
	// seen to fail for a reason that another try may mend, or is slow.
	var open sync.Once
	up := func() {
		open.Do(func() {
			sock := os.Getenv("SUPERVISOR_ATTACH_SOCKET")
			if sock == "" {
				return
			}
			terminalPort, err := srv.forTerminal()
			if err == nil {
				err = serveAttach(sock, bin, terminalPort, os.Getenv("SUPERVISOR_SESSION"),
					os.Getenv("SUPERVISOR_TERMINAL_DIR"), os.Getenv("SUPERVISOR_TERMINAL_RUN"), env, shell, run)
			}
			if err != nil {
				log.Printf("attached terminals are not available: %v", err)
			}
		})
	}

	// OpenCode is started again if it stops by itself, after a delay that
	// doubles up to a minute and starts again from a second once it has
	// run for a minute; the bridge reconnects.
	delay := time.Second
	for first := true; ; first = false {
		started := time.Now()
		c, err := startOpenCode(restrictBin, bin, port, dir, env)
		if err != nil {
			log.Printf("starting OpenCode: %v", err)
			return 1
		}
		srv.set(c)
		ended := make(chan struct{})
		go func() {
			select {
			case <-c.serving:
				up()
			case <-time.After(slowStart):
				up()
			case <-ended:
			}
		}()
		select {
		case err := <-c.done:
			close(ended)
			if time.Since(started) > time.Minute {
				delay = time.Second
			}
			why := fmt.Sprint(err)
			if portTaken(port) {
				why = "another program listens on its port " + port
				if first {
					log.Printf("OpenCode cannot start: %s", why)
					return 1
				}
			}
			up()
			log.Printf("OpenCode stopped (%s); starting it again in %s", why, delay)
			select {
			case <-time.After(delay):
			case s := <-sig:
				log.Printf("stopping (%s)", s)
				return 0
			}
			delay = min(2*delay, time.Minute)
			continue
		case s := <-sig:
			log.Printf("stopping OpenCode (%s)", s)
			c.stdin.Close()
		}
		select {
		case err := <-c.done:
			return exitCode(err)
		case <-time.After(20 * time.Second):
			log.Print("OpenCode did not stop within 20 seconds; killing it")
			c.cmd.Process.Kill()
			<-c.done
			return 1
		}
	}
}

// serveAttach serves attached terminals on sock, each running OpenCode's
// interface connected to the agent's server and session, or, when the
// client asks for it, the owner's shell. The interface is not restricted
// and holds OpenCode's password, so it never runs in the agent's folder,
// from which it would load whatever the agent had put there as a plugin:
// it keeps its settings in terminal and runs in runsIn, both its own.
func serveAttach(sock, bin, port, session, terminal, runsIn string, env []string,
	shell func(term string) *exec.Cmd, run func(args []string) *exec.Cmd) error {
	if terminal == "" || runsIn == "" {
		return errors.New("SUPERVISOR_TERMINAL_DIR and SUPERVISOR_TERMINAL_RUN are not both set")
	}
	os.Remove(sock)
	old := syscall.Umask(0o077)
	l, err := net.Listen("unix", sock)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	s := &attach.Server{
		Command: func(term string) *exec.Cmd {
			// Not to be listed: OpenCode's server then tells the interface
			// that it is in the agent's folder, where the server runs.
			os.Chmod(runsIn, box.TerminalRunMode)
			cmd := exec.Command(bin, opencode.TerminalArgs(port, session)...)
			cmd.Dir = runsIn
			cmd.Env = opencode.TerminalEnv(env, terminal, runsIn, term)
			return cmd
		},
		Programs:     map[string]func(term string) *exec.Cmd{"shell": shell},
		Runs:         map[string]func(args []string) *exec.Cmd{"shell": run},
		Log:          log.Printf,
		RefuseInside: true,
	}
	go s.Serve(l)
	log.Printf("serving attached terminals on %s", sock)
	return nil
}

// shellCommand returns the owner's shell in the box, for a terminal of the
// given type: bash run as OpenCode runs the agent's commands, under
// OpenCode's restriction and then, as bash, the commands' own, in the
// agent's folder. It loads the granted variables, which a command gets
// through BASH_ENV, and its prompt names the agent's box.
func shellCommand(restrictBin, dir, agent string, env []string) func(term string) *exec.Cmd {
	if agent == "" {
		agent = "the agent"
	}
	return func(term string) *exec.Cmd {
		cmd := exec.Command(restrictBin, "opencode", "--", "bash", "--rcfile", box.EnvFile, "-i")
		cmd.Dir = dir
		cmd.Env = append(append([]string{}, env...), "TERM="+term, `PS1=[`+agent+`'s box] \w \$ `)
		return cmd
	}
}

// shellRun returns one command of the owner's, run in the box as the agent's
// commands are run: by bash, under OpenCode's restriction and then the
// commands' own, in the agent's folder, with the granted variables, which a
// shell that is not interactive loads through BASH_ENV.
func shellRun(restrictBin, dir string, env []string) func(args []string) *exec.Cmd {
	return func(args []string) *exec.Cmd {
		cmd := exec.Command(restrictBin, append([]string{"opencode", "--", "bash", "-c", `exec "$@"`, "bash"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append([]string{}, env...)
		return cmd
	}
}

// prove runs a command as OpenCode runs the agent's, with bash under
// OpenCode's restriction, and has it check from inside that the
// restriction takes away what it should, including OpenCode's port and
// this process's environment.
func prove(restrictBin, port, dir string, env []string) error {
	check := fmt.Sprintf("'%s' check %s %d", restrictBin, port, os.Getpid())
	cmd := exec.Command(restrictBin, "opencode", "--", "bash", "-c", check)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	log.Print(strings.TrimSpace(string(out)))
	return nil
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := err.(*exec.ExitError); ok && e.ExitCode() > 0 {
		return e.ExitCode()
	}
	return 1
}

// Command supervisor runs first inside an agent's box (after nspawn's stub
// init) and starts OpenCode's server. OpenCode in its --stdio mode stops
// when its standard input closes, and inside a service the box's input is
// empty, so the supervisor holds that input open, and closes it to stop
// OpenCode cleanly when it is asked to stop.
//
// Its settings come from the environment the root service sets; none of
// them is secret. The server's password is read from a file.
//
//	SUPERVISOR_OPENCODE        the OpenCode program
//	SUPERVISOR_RESTRICT        the program that restricts OpenCode and the
//	                           agent's commands (cmd/restrict)
//	SUPERVISOR_PORT            the port on 127.0.0.1 chosen for the agent
//	SUPERVISOR_PASSWORD_FILE   the server password
//	SUPERVISOR_WORKDIR         the agent's working folder
//	SUPERVISOR_ATTACH_SOCKET   where to serve attached terminals (optional)
//	SUPERVISOR_SESSION         the agent's OpenCode session, for them
//
// Every attached terminal runs OpenCode's interface on the agent's session,
// started here so that it carries the box's restrictions.
//
// OpenCode runs under its own restriction, and every command it runs for
// the agent under the commands' restriction. Before OpenCode first starts,
// the supervisor proves with a test command that both are in force, and
// refuses to start OpenCode if they are not.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("%s %s\n", name.Supervisor(), version.Version)
		return
	}
	log.SetFlags(0)
	log.SetPrefix(name.Supervisor() + ": ")
	os.Exit(run())
}

func run() int {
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
	// OpenCode removes the password from the environment its tools inherit.
	env = append(env, "OPENCODE_PASSWORD="+strings.TrimSpace(string(pw)))
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	if sock := os.Getenv("SUPERVISOR_ATTACH_SOCKET"); sock != "" {
		if err := serveAttach(sock, bin, port, os.Getenv("SUPERVISOR_SESSION"),
			os.Getenv("SUPERVISOR_TERMINAL_DIR"), os.Getenv("SUPERVISOR_TERMINAL_RUN"), env); err != nil {
			log.Printf("attached terminals are not available: %v", err)
		}
	}

	// OpenCode is started again if it stops by itself, after a delay that
	// doubles up to a minute and starts again from a second once it has
	// run for a minute; the bridge reconnects.
	delay := time.Second
	for {
		started := time.Now()
		cmd, stdin, done, err := startOpenCode(restrictBin, bin, port, dir, env)
		if err != nil {
			log.Printf("starting OpenCode: %v", err)
			return 1
		}
		select {
		case err := <-done:
			if time.Since(started) > time.Minute {
				delay = time.Second
			}
			log.Printf("OpenCode stopped (%v); starting it again in %s", err, delay)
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
			stdin.Close()
		}
		select {
		case err := <-done:
			return exitCode(err)
		case <-time.After(20 * time.Second):
			log.Print("OpenCode did not stop within 20 seconds; killing it")
			cmd.Process.Kill()
			<-done
			return 1
		}
	}
}

// serveAttach serves attached terminals on sock, each running OpenCode's
// interface connected to the agent's server and session. The interface is
// not restricted and holds OpenCode's password, so it never runs in the
// agent's folder, from which it would load whatever the agent had put there
// as a plugin: it keeps its settings in terminal and runs in runsIn, both
// its own.
func serveAttach(sock, bin, port, session, terminal, runsIn string, env []string) error {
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
		Log:          log.Printf,
		RefuseInside: true,
	}
	go s.Serve(l)
	log.Printf("serving attached terminals on %s", sock)
	return nil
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

// startOpenCode starts OpenCode's server, under its restriction, with its
// input held open, and returns that input and a channel that receives its
// end.
func startOpenCode(restrictBin, bin, port, dir string, env []string) (*exec.Cmd, io.WriteCloser, chan error, error) {
	cmd := exec.Command(restrictBin, "opencode", "--", bin, "serve", "--stdio", "--hostname", "127.0.0.1", "--port", port)
	cmd.Dir = dir
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, err
	}
	go func() {
		r := bufio.NewReader(stdout)
		if line, err := r.ReadString('\n'); err == nil {
			log.Printf("OpenCode is serving: %s", strings.TrimSpace(line))
		}
		io.Copy(os.Stderr, r)
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd, stdin, done, nil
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

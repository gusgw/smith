package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/internal/name"
)

// A box may run a program of the owner's in place of OpenCode: Claude
// Code, or any other. The supervisor then starts no OpenCode, and serves a
// bridge only for a Claude Code that is joined to Matrix (channel.go). It
// keeps the program running in one lasting terminal
// (attach.Terminal): started with nobody attached, started again whenever
// it ends, and joined and left by the owner's terminals without its
// knowing. Its settings come from the environment, as OpenCode's do, and
// from a file that says what to run:
//
//	SUPERVISOR_PROGRAM         the file that says what to run, written by
//	                           the root service (box.ProgramSpec)
//	SUPERVISOR_RESTRICT        the program that restricts the program and
//	                           its commands (cmd/restrict)
//	SUPERVISOR_WORKDIR         the agent's working folder
//	SUPERVISOR_ATTACH_SOCKET   where to serve attached terminals
//	SUPERVISOR_AGENT           the agent's name, for the shell's prompt
//	BASH_ENV                   the file of granted variables, which the
//	                           program is given as its shells are
//
// The program runs under its restriction, and its commands under theirs.
// Before the program first starts, the supervisor proves with a test
// command that both are in force, and refuses to start it if they are not.
//
// A program that cannot be started at all ends the box, and the start is
// told why. One that ends is started again, however it ended: after a
// second at first, then after twice as long each time, up to a minute, and
// after a second again once it has run for a minute, as OpenCode is.
// Whoever is attached may start it at once by pressing a key.

// The times given to a program that is asked to stop: its terminal is
// hung up; after termWait it is asked to end; after killWait more it is
// killed.
var (
	termWait = 10 * time.Second
	killWait = 10 * time.Second
	// endsAtOnce is how soon a Claude Code ends that cannot go on with its
	// conversation, at most.
	endsAtOnce = 10 * time.Second
)

func runProgram(file string) int {
	need := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			log.Printf("%s is not set", k)
			os.Exit(78)
		}
		return v
	}
	restrictBin, dir := need("SUPERVISOR_RESTRICT"), need("SUPERVISOR_WORKDIR")
	spec, err := box.ReadProgram(file)
	if err != nil {
		log.Printf("reading what to run: %v", err)
		return 78
	}
	var base []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SUPERVISOR_") && !strings.HasPrefix(e, "TERM=") {
			base = append(base, e)
		}
	}
	if err := proveProgram(restrictBin, dir, programEnv(base, nil, spec, ""), spec.Secrets); err != nil {
		log.Printf("refusing to start the program: %v", err)
		return 78
	}
	granted, err := grantedVariables()
	if err != nil {
		log.Print(err)
		return 1
	}
	if why := pluginsProblem(spec, programEnv(base, granted, spec, "")); why != "" {
		log.Print(why)
		return 1
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	term := attach.NewTerminal(spec.What, log.Printf)
	defer term.Close()
	if err := serveChannel(term); err != nil {
		log.Printf("joining Claude Code to the bridge: %v", err)
		return 1
	}
	// The root service takes the socket for attached terminals as the
	// sign that the box stays up, so it is opened once the program has
	// been started.
	var open sync.Once
	up := func() {
		open.Do(func() {
			sock := os.Getenv("SUPERVISOR_ATTACH_SOCKET")
			if sock == "" {
				return
			}
			agent := os.Getenv("SUPERVISOR_AGENT")
			if err := serveProgram(sock, term, programShell(restrictBin, dir, agent, base, spec),
				programShellRun(restrictBin, dir, base, spec)); err != nil {
				log.Printf("attached terminals are not available: %v", err)
			}
		})
	}
	notice := func(format string, args ...any) {
		term.Say("[" + name.Command() + "] " + fmt.Sprintf(format, args...))
	}

	delay := time.Second
	afresh := false
	for first := true; ; first = false {
		started := time.Now()
		goOn := !afresh && goesOn(spec)
		cmd, err := startProgram(term, restrictBin, dir, base, spec, goOn)
		if err != nil && first {
			log.Printf("the program cannot be started: %v", err)
			return 1
		}
		why := ""
		if err != nil {
			why = "it could not be started: " + err.Error()
		} else {
			if first {
				log.Printf("started the program: %s", spec.What)
			}
			up()
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				term.Ended()
				why = "it ended with " + ending(err)
			case s := <-sig:
				log.Printf("stopping the program (%s)", s)
				return stopProgram(term, done)
			}
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		// A conversation that cannot be gone on with ends Claude Code at
		// once, and would at every start.
		afresh = goOn && time.Since(started) < endsAtOnce
		log.Printf("the program stopped (%s); starting it again in %s", why, delay)
		notice("The program stopped: %s. It starts again in %s, or at once if you press a key.", why, inWords(delay))
		// A key pressed before this was said was not an answer to it.
		select {
		case <-term.Typed():
		default:
		}
		select {
		case <-time.After(delay):
		case <-term.Typed():
		case s := <-sig:
			log.Printf("stopping (%s)", s)
			return 0
		}
		delay = min(2*delay, time.Minute)
	}
}

// inWords is a wait of whole seconds, in words.
func inWords(d time.Duration) string {
	switch n := int(d / time.Second); {
	case n == 1:
		return "a second"
	case n == 60:
		return "a minute"
	default:
		return fmt.Sprintf("%d seconds", n)
	}
}

// startProgram starts the program on the terminal, under its restriction,
// with the box's environment, the variables granted to the agent and the
// settings that go with the program. With goOn, a Claude Code is to go on
// with its last conversation.
func startProgram(term *attach.Terminal, restrictBin, dir string, base []string, spec box.ProgramSpec, goOn bool) (*exec.Cmd, error) {
	// Said here, with the reason, because the restricting program would
	// only say it into the terminal, where nobody may be looking.
	if _, err := exec.LookPath(spec.Path); err != nil {
		return nil, fmt.Errorf("%w (if it lies in a folder, is the folder granted to the agent?)", err)
	}
	granted, err := grantedVariables()
	if err != nil {
		return nil, err
	}
	args := append([]string{"program", "--", spec.Path}, spec.Args...)
	if goOn {
		args = append(args, "--continue")
	}
	cmd := exec.Command(restrictBin, args...)
	cmd.Dir = dir
	cmd.Env = programEnv(base, granted, spec, "xterm-256color")
	return cmd, term.Start(cmd)
}

// grantedVariables reads the variables granted to the agent, which its
// shells load from the file that BASH_ENV names. A program that is not a
// shell loads nothing, so the supervisor gives them to it.
func grantedVariables() ([]string, error) {
	file := os.Getenv("BASH_ENV")
	if file == "" {
		return nil, nil
	}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the granted variables: %w", err)
	}
	return box.ParseEnv(string(b))
}

// programEnv is the environment of the program, or of a shell beside it:
// the box's own, then the granted variables, then the settings that go
// with the program, which therefore win, and the program's folders put
// first on the search path.
func programEnv(base, granted []string, spec box.ProgramSpec, term string) []string {
	env := append(append(append([]string{}, base...), granted...), spec.Env...)
	if term != "" {
		env = append(env, "TERM="+term)
	}
	if len(spec.SearchPath) > 0 {
		path := ""
		for _, e := range env {
			if v, ok := strings.CutPrefix(e, "PATH="); ok {
				path = v
			}
		}
		env = append(env, "PATH="+strings.Join(append(append([]string{}, spec.SearchPath...), path), ":"))
	}
	return env
}

// ending says how a program ended, from what waiting for it returned.
func ending(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// stopProgram ends the program because the box is to stop: its terminal is
// hung up, as when a terminal's window is closed, which ends a shell and
// most programs that live in a terminal; then it is asked to end; then it
// is killed.
func stopProgram(term *attach.Terminal, done chan error) int {
	term.Signal(syscall.SIGHUP)
	term.Signal(syscall.SIGCONT)
	select {
	case <-done:
		term.Ended()
		return 0
	case <-time.After(termWait):
	}
	term.Signal(syscall.SIGTERM)
	select {
	case <-done:
		term.Ended()
		return 0
	case <-time.After(killWait):
	}
	log.Printf("the program did not stop within %s; killing it", termWait+killWait)
	term.Signal(syscall.SIGKILL)
	<-done
	term.Ended()
	return 1
}

// serveProgram serves attached terminals on sock: each joins the program's
// own terminal, or, when the client asks for it, gets the owner's shell.
func serveProgram(sock string, term *attach.Terminal, shell func(term string) *exec.Cmd, run func(args []string) *exec.Cmd) error {
	os.Remove(sock)
	old := syscall.Umask(0o077)
	l, err := net.Listen("unix", sock)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	s := &attach.Server{
		Terminal:     term,
		Programs:     map[string]func(term string) *exec.Cmd{"shell": shell},
		Runs:         map[string]func(args []string) *exec.Cmd{"shell": run},
		Log:          log.Printf,
		RefuseInside: true,
	}
	go s.Serve(l)
	log.Printf("serving attached terminals on %s", sock)
	return nil
}

// programShell returns the owner's shell in such a box, for a terminal of
// the given type: bash, under the program's restriction and then, as bash,
// its commands' own, in the agent's folder. It loads the granted
// variables, and its prompt names the agent's box.
func programShell(restrictBin, dir, agent string, base []string, spec box.ProgramSpec) func(term string) *exec.Cmd {
	if agent == "" {
		agent = "the agent"
	}
	return func(term string) *exec.Cmd {
		cmd := exec.Command(restrictBin, "program", "--", "bash", "--rcfile", box.EnvFile, "-i")
		cmd.Dir = dir
		cmd.Env = append(programEnv(base, nil, spec, term), `PS1=[`+agent+`'s box] \w \$ `)
		return cmd
	}
}

// programShellRun returns one command of the owner's, run in such a box as
// the program's commands are run: by bash, in the agent's folder, with the
// granted variables, which a shell that is not interactive loads through
// BASH_ENV.
func programShellRun(restrictBin, dir string, base []string, spec box.ProgramSpec) func(args []string) *exec.Cmd {
	return func(args []string) *exec.Cmd {
		cmd := exec.Command(restrictBin, append([]string{"program", "--", "bash", "-c", `exec "$@"`, "bash"}, args...)...)
		cmd.Dir = dir
		cmd.Env = programEnv(base, nil, spec, "")
		return cmd
	}
}

// proveProgram runs a command as the program runs one, with bash under the
// program's restriction, and has it check from inside that the restriction
// takes away what it should, the program's own secrets among it.
func proveProgram(restrictBin, dir string, env, secrets []string) error {
	args := append([]string{"program", "--", "bash", "-c", `exec "$0" "$@"`, restrictBin, "check-program", fmt.Sprint(os.Getpid())}, secrets...)
	cmd := exec.Command(restrictBin, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	log.Print(strings.TrimSpace(string(out)))
	return nil
}

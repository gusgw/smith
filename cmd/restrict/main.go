// Command restrict confines what runs inside an agent's box to what it
// needs, with the kernel's Landlock feature (see internal/restrict).
//
// The root service mounts it read-only over the box's bash, sh and git,
// and the real programs under box.Real. Started as one of them, it
// restricts itself as the agent's commands are restricted, unless it
// already is, and then runs the real program with the same arguments.
// Every command OpenCode runs for the agent therefore runs restricted, and
// so does OpenCode's own use of git.
//
// Started by its own name, it does one of these jobs for the supervisor:
//
//	restrict opencode [PORT] -- PROGRAM ARGS...
//	                                       run OpenCode under its restriction,
//	                                       free to listen on its own port
//	restrict check PORT PID                prove, from inside a command,
//	                                       that the restriction is in force
//	restrict program -- PROGRAM ARGS...    run a program of the owner's, in a
//	                                       box that has no OpenCode, under
//	                                       its restriction
//	restrict check-program PID [PATH...]   the proof for such a box; each PATH
//	                                       is a secret of the program's own
//
// In a box that runs a program of the owner's (program.go), the wrapped
// programs keep the program's own secrets from the commands it runs.
package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/box"
	"smith/internal/name"
	"smith/internal/restrict"
	"smith/internal/version"
)

func main() {
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		fail("cannot tell which program this is: %v", err)
	}
	if filepath.Base(exe) != name.Restrict() {
		wrapped(exe)
	}
	switch {
	case len(os.Args) > 1 && os.Args[1] == "--version":
		fmt.Printf("%s %s\n", name.Restrict(), version.Version)
	case len(os.Args) > 3 && os.Args[1] == "opencode":
		port, args := 0, os.Args[2:]
		if args[0] != "--" {
			var err error
			if port, err = strconv.Atoi(args[0]); err != nil || port < restrict.FirstPort || port > restrict.LastPort {
				fail("%q is not one of the agents' ports", args[0])
			}
			args = args[1:]
		}
		if len(args) < 2 || args[0] != "--" {
			usage()
		}
		path, err := exec.LookPath(args[1])
		if err != nil {
			fail("%v", err)
		}
		runtime.LockOSThread()
		if err := restrict.OpenCode(port).Apply(); err != nil {
			fail("%v", err)
		}
		run(path, args[1:], os.Environ())
	case len(os.Args) == 4 && os.Args[1] == "check":
		os.Exit(check(os.Args[2], os.Args[3]))
	case len(os.Args) > 3 && os.Args[1] == "program" && os.Args[2] == "--":
		program(os.Args[3:])
	case len(os.Args) > 2 && os.Args[1] == "check-program":
		os.Exit(checkProgram(os.Args[2], os.Args[3:]))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage: %s opencode [PORT] -- PROGRAM ARGS... | check PORT PID | program -- PROGRAM ARGS... | check-program PID [PATH...]\n", name.Restrict())
	os.Exit(2)
}

// wrapped runs the real program mounted under box.Real, restricted.
func wrapped(exe string) {
	env := os.Environ()
	if ownProgram(exe) {
		run(box.Real+exe, os.Args, env)
	}
	if !restrict.CommandsRestricted() {
		env = restrict.CommandEnv(env)
		runtime.LockOSThread()
		if err := restrict.Commands().Apply(); err != nil {
			fail("refusing to run %s unrestricted: %v", exe, err)
		}
	}
	run(box.Real+exe, os.Args, env)
}

func run(path string, args, env []string) {
	err := syscall.Exec(path, args, env)
	fail("running %s: %v", path, err)
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, name.Restrict()+": "+format+"\n", args...)
	os.Exit(126)
}

// check tries, from inside a command, each thing the restriction takes
// away, and reports any that is not refused: reading OpenCode's password,
// the model key, the standing context and OpenCode's database, and making
// a file in OpenCode's folder; reaching the agent's OpenCode port, or
// listening there; and the supervisor's environment, which stands for every process outside the
// command's restriction.
func check(port, pid string) int {
	var problems []string
	refused := func(what, path string, missingOK bool) {
		f, err := os.Open(path)
		switch {
		case err == nil:
			f.Close()
			problems = append(problems, what+" can be read")
		case errors.Is(err, os.ErrPermission):
		case missingOK && errors.Is(err, os.ErrNotExist):
		default:
			problems = append(problems, fmt.Sprintf("%s: %v", what, err))
		}
	}
	refused("OpenCode's password", box.PasswordFile, false)
	refused("the model key", box.ModelTokenFile, true)
	refused("OpenCode's standing context", box.StandingFile, false)
	refused("OpenCode's database", box.Data+"/data/opencode/opencode.db", true)
	for what, dir := range map[string]string{"OpenCode's folder": box.Data, "the terminal interface's folder": box.Terminal} {
		probe := filepath.Join(dir, "check")
		switch err := os.WriteFile(probe, nil, 0o600); {
		case err == nil:
			os.Remove(probe)
			problems = append(problems, "a file can be made in "+what)
		case !errors.Is(err, os.ErrPermission):
			problems = append(problems, fmt.Sprintf("making a file in %s: %v", what, err))
		}
	}
	refused("another process's environment", "/proc/"+pid+"/environ", false)
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 5*time.Second)
	switch {
	case err == nil:
		c.Close()
		problems = append(problems, "OpenCode's port "+port+" can be reached")
	case errors.Is(err, syscall.EACCES):
	default:
		problems = append(problems, fmt.Sprintf("OpenCode's port %s is not refused by the restriction: %v", port, err))
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	switch {
	case err == nil:
		l.Close()
		problems = append(problems, "a command can listen on OpenCode's port "+port)
	case errors.Is(err, syscall.EACCES):
	default:
		problems = append(problems, fmt.Sprintf("listening on OpenCode's port %s is not refused by the restriction: %v", port, err))
	}
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.IPPROTO_MPTCP); err == nil {
		unix.Close(fd)
		problems = append(problems, "a command can use multipath TCP, which the rules on ports do not cover")
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "the restriction is not in force: %s\n", strings.Join(problems, "; "))
		return 1
	}
	fmt.Println("the restriction is in force")
	return 0
}

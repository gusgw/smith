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
	"smith/internal/restrict"
)

// program runs a program of the owner's under its restriction.
func program(args []string) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		fail("%v", err)
	}
	runtime.LockOSThread()
	if err := restrict.Program().Apply(); err != nil {
		fail("%v", err)
	}
	run(path, args, os.Environ())
}

// ownProgram reports whether this is a box that runs a program of the
// owner's, and if it is, restricts this process as that program's commands
// are restricted: kept from the program's own secrets, if it has any. Such
// a box has a record of what it runs, which the root service wrote and
// only root can change.
func ownProgram(exe string) bool {
	if f, err := os.Open(box.ProgramFile); err == nil {
		var st unix.Stat_t
		err := unix.Fstat(int(f.Fd()), &st)
		f.Close()
		if err != nil || st.Uid != 0 || st.Mode&0o022 != 0 {
			fail("refusing to run %s unrestricted: %s is not root's alone to write", exe, box.ProgramFile)
		}
	}
	policy, found, err := restrict.OwnProgram(box.ProgramFile)
	switch {
	case err != nil:
		fail("refusing to run %s unrestricted: %v", exe, err)
	case found == restrict.NoProgram:
		return false
	case found == restrict.Secrets:
		runtime.LockOSThread()
		if err := policy.Apply(); err != nil {
			fail("refusing to run %s unrestricted: %v", exe, err)
		}
	}
	return true
}

// checkProgram tries, from inside a command of a box that runs a program
// of the owner's, each thing the restriction takes away, and reports any
// that is not refused.
func checkProgram(pid string, secrets []string) int {
	problems := programProblems(pid, secrets, box.ProgramFile, box.Attach)
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "the restriction is not in force: %s\n", strings.Join(problems, "; "))
		return 1
	}
	fmt.Println("the restriction is in force")
	return 0
}

// mostFiles is how many files of a secret folder the check tries.
const mostFiles = 64

// programProblems is what checkProgram finds: the program's own secrets,
// where they exist, and with them the box's record of what it runs, which
// is at record; the folder of the supervisor's socket, sockets; the first
// and last of the agents' ports, for connecting and for listening;
// multipath TCP; and the environment of the process pid, the supervisor,
// which stands for every process outside the restriction.
func programProblems(pid string, secrets []string, record, sockets string) []string {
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
	// Nothing can be made in a hidden folder, or in the folder of a hidden
	// path: where a secret does not exist yet, as before a first login,
	// only this shows that it is kept from the commands.
	closed := func(what, dir string, missingOK bool) {
		probe := filepath.Join(dir, ".check-"+pid)
		switch err := os.WriteFile(probe, nil, 0o600); {
		case err == nil:
			os.Remove(probe)
			problems = append(problems, "a file can be made in "+what)
		case errors.Is(err, os.ErrPermission):
		case missingOK && errors.Is(err, os.ErrNotExist):
		default:
			problems = append(problems, fmt.Sprintf("making a file in %s: %v", what, err))
		}
	}
	for _, s := range secrets {
		what := "the program's secret " + s
		if fi, err := os.Lstat(s); err == nil && fi.IsDir() {
			// A folder's names can be listed under any restriction; what
			// is kept from the commands is every file in it.
			tried := 0
			filepath.WalkDir(s, func(path string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() && tried < mostFiles {
					tried++
					refused("the program's secret "+path, path, true)
				}
				return nil
			})
			closed(what, s, true)
		} else {
			refused(what, s, true)
		}
		closed("the folder of "+what, filepath.Dir(s), true)
	}
	if len(secrets) > 0 {
		refused("the box's record of its program", record, false)
	}
	closed("the folder of the supervisor's socket", sockets, false)
	refused("another process's environment", "/proc/"+pid+"/environ", false)
	for _, n := range []int{restrict.FirstPort, restrict.LastPort} {
		port := strconv.Itoa(n)
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 5*time.Second)
		switch {
		case err == nil:
			c.Close()
			problems = append(problems, "the agents' port "+port+" can be reached")
		case errors.Is(err, syscall.EACCES):
		default:
			problems = append(problems, fmt.Sprintf("the agents' port %s is not refused by the restriction: %v", port, err))
		}
		l, err := net.Listen("tcp", "127.0.0.1:"+port)
		switch {
		case err == nil:
			l.Close()
			problems = append(problems, "a command can listen on the agents' port "+port)
		case errors.Is(err, syscall.EACCES):
		default:
			problems = append(problems, fmt.Sprintf("listening on the agents' port %s is not refused by the restriction: %v", port, err))
		}
	}
	if fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.IPPROTO_MPTCP); err == nil {
		unix.Close(fd)
		problems = append(problems, "a command can use multipath TCP, which the rules on ports do not cover")
	}
	return problems
}

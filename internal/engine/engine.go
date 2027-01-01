// Package engine starts, changes and stops boxes. The Engine interface is
// all the rest of the program knows, so that another engine, such as one for
// macOS, can be added later without changing the rest. Nspawn is the
// Linux engine, with the settings that test/boxexp tries on a real machine.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/box"
)

// Engine runs boxes.
type Engine interface {
	Start(ctx context.Context, s box.Spec) error
	Stop(ctx context.Context, unit string) error
	Running(ctx context.Context, machine string) (bool, error)
	Bind(ctx context.Context, machine, source, target string, readOnly bool) error
	// BindExact is Bind for a source that has no links in it, and makes
	// sure that it is what was bound: it returns ErrSwapped if the source
	// was exchanged for something else meanwhile.
	BindExact(ctx context.Context, machine, source, target string, readOnly bool) error
	Unbind(ctx context.Context, machine, target string) error
	// Mounted reports whether something is mounted at exactly this path in
	// a running box.
	Mounted(ctx context.Context, machine, target string) (bool, error)
}

// Runner runs a command and returns its combined output. Tests use a fake
// that stands in for systemd.
type Runner interface {
	Run(ctx context.Context, argv ...string) ([]byte, error)
}

// Exec runs real commands.
type Exec struct{}

func (Exec) Run(ctx context.Context, argv ...string) ([]byte, error) {
	return exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
}

// Nspawn runs boxes with systemd-nspawn as temporary systemd services.
type Nspawn struct {
	R Runner
	// Graceful names the process in a box that stops it cleanly on
	// SIGTERM: the supervisor. nspawn itself ends a box with SIGKILL.
	Graceful string
	// Self is the program that InBox runs in; empty is this one.
	Self string
}

// ErrRunning means a box with that name is already running.
var ErrRunning = errors.New("already running")

func (n Nspawn) Start(ctx context.Context, s box.Spec) error {
	if running, err := n.Running(ctx, s.Machine); err != nil {
		return err
	} else if running {
		return fmt.Errorf("%s: %w", s.Machine, ErrRunning)
	}
	// Asks systemd-nspawn which of the newer options it has.
	help, _ := n.R.Run(ctx, "systemd-nspawn", "--help")
	if len(help) > 0 {
		s.NoAddressFamiliesOption = !strings.Contains(string(help), "--restrict-address-families")
		s.NoCleanupOption = !strings.Contains(string(help), "--cleanup")
	}
	args := s.RunArgs()
	if out, err := n.R.Run(ctx, args...); err != nil {
		return fmt.Errorf("starting %s: %v: %s", s.Machine, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Stop asks the box's supervisor to stop, so that OpenCode ends cleanly,
// and stops the service itself if that has not worked within 25 seconds.
func (n Nspawn) Stop(ctx context.Context, unit string) error {
	if n.Graceful != "" {
		if pid := n.find(ctx, unit, n.Graceful); pid != "" {
			n.R.Run(ctx, "kill", "-TERM", pid)
			for range 50 {
				if out, _ := n.R.Run(ctx, "systemctl", "is-active", unit); strings.TrimSpace(string(out)) != "active" {
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(500 * time.Millisecond):
				}
			}
		}
	}
	if out, err := n.R.Run(ctx, "systemctl", "stop", unit); err != nil {
		return fmt.Errorf("stopping %s: %v: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// find returns the process id of a named process in a unit's box: the first
// that was started there.
func (n Nspawn) find(ctx context.Context, unit, process string) string {
	out, err := n.R.Run(ctx, "systemctl", "show", unit, "-p", "ControlGroup", "--value")
	if err != nil {
		return ""
	}
	cg := strings.TrimSpace(string(out))
	if cg == "" {
		return ""
	}
	comm := process
	if len(comm) > 15 {
		comm = comm[:15] // the kernel keeps 15 characters of a process name
	}
	var pids []string
	filepath.WalkDir(filepath.Join("/sys/fs/cgroup", cg), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "cgroup.procs" {
			b, _ := os.ReadFile(p)
			pids = append(pids, strings.Fields(string(b))...)
		}
		return nil
	})
	return firstOf("/proc", comm, pids)
}

// firstOf returns which of some processes has a name and, of several that
// have it, the one with the lowest number in its box: the box's first program
// is also what Claude Code starts there to speak with it, later.
func firstOf(proc, comm string, pids []string) string {
	found, lowest := "", 0
	for _, pid := range pids {
		c, _ := os.ReadFile(filepath.Join(proc, pid, "comm"))
		if strings.TrimSpace(string(c)) != comm {
			continue
		}
		status, _ := os.ReadFile(filepath.Join(proc, pid, "status"))
		for l := range strings.Lines(string(status)) {
			if numbers, ok := strings.CutPrefix(l, "NSpid:"); ok {
				f := strings.Fields(numbers)
				if n, err := strconv.Atoi(f[len(f)-1]); err == nil && (found == "" || n < lowest) {
					found, lowest = pid, n
				}
			}
		}
	}
	return found
}

// Running reports whether systemd-machined knows a running machine of that
// name.
func (n Nspawn) Running(ctx context.Context, machine string) (bool, error) {
	out, err := n.R.Run(ctx, "machinectl", "show", machine, "-p", "State", "--value")
	if err != nil {
		return false, nil // machinectl fails for a machine it does not know
	}
	state := strings.TrimSpace(string(out))
	return state == "running" || state == "opening", nil
}

// Bind adds a folder to a running box through systemd-machined.
func (n Nspawn) Bind(ctx context.Context, machine, source, target string, readOnly bool) error {
	args := []string{"machinectl", "bind", "--mkdir"}
	if readOnly {
		args = append(args, "--read-only")
	}
	args = append(args, machine, source, target)
	if out, err := n.R.Run(ctx, args...); err != nil {
		return fmt.Errorf("adding %s to %s: %v: %s", source, machine, err, strings.TrimSpace(string(out)))
	}
	// What systemd-machined mounts is a twin of the host's own mount: what
	// is mounted inside it later, such as the cover of a hidden file, would
	// be mounted over the same path on the host too (found on the
	// installation machines). It is made to take from the host and give
	// nothing back, as nspawn makes what it mounts at a start.
	leader, err := n.leader(ctx, machine)
	if err != nil {
		return err
	}
	if err := n.inBox(ctx, leader, "part", target); err != nil {
		// Bound over its own cover, a path can take the cover's place and
		// leave no mount there.
		if there, merr := n.mountedIn(leader, target); merr == nil && !there {
			return nil
		}
		n.inBox(ctx, leader, "unmount", target)
		return fmt.Errorf("parting %s in %s from the host: %v", target, machine, err)
	}
	return nil
}

// ErrSwapped means that a path led somewhere else by the time it was bound.
var ErrSwapped = errors.New("the path was exchanged for another while it was being given")

func (n Nspawn) BindExact(ctx context.Context, machine, source, target string, readOnly bool) error {
	want, err := identityOf(unix.AT_FDCWD, source)
	if errors.Is(err, unix.ELOOP) {
		return fmt.Errorf("%s: %w", source, ErrSwapped)
	} else if err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	if err := n.Bind(ctx, machine, source, target, readOnly); err != nil {
		return err
	}
	leader, err := n.leader(ctx, machine)
	if err != nil {
		return err
	}
	root, err := unix.Open("/proc/"+leader+"/root", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil // the box has ended, or it is a test's
	}
	defer unix.Close(root)
	if got, err := identityOf(root, strings.TrimPrefix(target, "/")); err != nil {
		return fmt.Errorf("looking at %s in the box: %w", target, err)
	} else if got != want {
		n.Unbind(ctx, machine, target)
		return fmt.Errorf("%s: %w", source, ErrSwapped)
	}
	return nil
}

// identity tells one file or folder from every other on the machine.
type identity struct{ dev, ino uint64 }

// identityOf is the identity of what a path below a folder leads to,
// following no link.
func identityOf(dir int, path string) (identity, error) {
	fd, err := unix.Openat2(dir, path, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return identity{}, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return identity{}, err
	}
	return identity{uint64(st.Dev), st.Ino}, nil
}

// leader is the process id of a box's first process.
func (n Nspawn) leader(ctx context.Context, machine string) (string, error) {
	out, err := n.R.Run(ctx, "machinectl", "show", machine, "-p", "Leader", "--value")
	if err != nil {
		return "", fmt.Errorf("finding %s: %v", machine, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (n Nspawn) Mounted(ctx context.Context, machine, target string) (bool, error) {
	leader, err := n.leader(ctx, machine)
	if err != nil {
		return false, err
	}
	return n.mountedIn(leader, target)
}

func (n Nspawn) mountedIn(leader, target string) (bool, error) {
	table, err := os.ReadFile("/proc/" + leader + "/mountinfo")
	if err != nil {
		return false, err
	}
	return mountedAt(string(table), target), nil
}

// mountedAt looks for a mount point in a process's table of mounts, where
// it is the fifth word of a line, with its spaces and the like written as
// \040.
func mountedAt(table, target string) bool {
	written := strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace(target)
	for _, line := range strings.Split(table, "\n") {
		if f := strings.Fields(line); len(f) > 4 && f[4] == written {
			return true
		}
	}
	return false
}

// Unbind removes the topmost of what is mounted at a path in a running box:
// a folder, or a cover. systemd-machined has no way to do this, so it is
// unmounted from inside. What was mounted as the box started cannot be: the
// kernel locks it there.
func (n Nspawn) Unbind(ctx context.Context, machine, target string) error {
	leader, err := n.leader(ctx, machine)
	if err != nil {
		return err
	}
	if err := n.inBox(ctx, leader, "unmount", target); err != nil {
		return fmt.Errorf("removing %s from %s: %w", target, machine, err)
	}
	if under, err := n.mountedIn(leader, target); err == nil && under {
		return fmt.Errorf("removing %s from %s: another mount is under it", target, machine)
	}
	return nil
}

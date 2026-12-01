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
	"strings"
	"time"

	"smith/internal/box"
)

// Engine runs boxes.
type Engine interface {
	Start(ctx context.Context, s box.Spec) error
	Stop(ctx context.Context, unit string) error
	Running(ctx context.Context, machine string) (bool, error)
	Bind(ctx context.Context, machine, source, target string, readOnly bool) error
	Unbind(ctx context.Context, machine, target string) error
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

// find returns the process id of a named process in a unit's box.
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
	var found string
	filepath.WalkDir(filepath.Join("/sys/fs/cgroup", cg), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" || found != "" {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, pid := range strings.Fields(string(b)) {
			c, _ := os.ReadFile("/proc/" + pid + "/comm")
			if strings.TrimSpace(string(c)) == comm {
				found = pid
			}
		}
		return nil
	})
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
	return nil
}

// Unbind removes a folder from a running box. systemd-machined has no way
// to do this, so it unmounts inside the box's mount namespace.
func (n Nspawn) Unbind(ctx context.Context, machine, target string) error {
	out, err := n.R.Run(ctx, "machinectl", "show", machine, "-p", "Leader", "--value")
	if err != nil {
		return fmt.Errorf("finding %s: %v", machine, err)
	}
	leader := strings.TrimSpace(string(out))
	if out, err := n.R.Run(ctx, "nsenter", "-t", leader, "-m", "--", "umount", target); err != nil {
		return fmt.Errorf("removing %s from %s: %v: %s", target, machine, err, strings.TrimSpace(string(out)))
	}
	return nil
}

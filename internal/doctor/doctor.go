// Package doctor checks what an agent's box needs of the machine: systemd
// recent enough, systemd-nspawn, the unified control-group hierarchy with
// the controllers that limits use, user namespaces, system-call filtering,
// and the kernel's Landlock, which restricts OpenCode and the agent's
// commands inside each box. Set-up runs these checks before it asks anything, and the
// doctor command runs them with its checks of the installation. Every check
// runs, so that every problem is named at once, each with what fixes it.
package doctor

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"smith/internal/restrict"
)

// MinSystemd is the oldest systemd whose settings the boxes use: the box's
// service delegates a subgroup of its control group, which needs
// DelegateSubgroup=, new in 254.
const MinSystemd = 254

// A Finding is one check's result: what was found, and, for a problem,
// what fixes it. A warning is a problem that does not stop boxes running.
type Finding struct {
	OK   bool
	Warn bool
	What string
	Fix  string
}

func ok(what string) Finding           { return Finding{OK: true, What: what} }
func problem(what, fix string) Finding { return Finding{What: what, Fix: fix} }
func warning(what, fix string) Finding { return Finding{Warn: true, What: what, Fix: fix} }

// System is what the checks read, so that a test can stand in for a
// machine.
type System struct {
	ReadFile func(path string) ([]byte, error)
	Run      func(name string, args ...string) ([]byte, error)
	LookPath func(file string) (string, error)
	// Landlock is the kernel's Landlock version, 0 if it has none.
	Landlock func() int
}

// Local is this machine.
func Local() System {
	return System{
		ReadFile: os.ReadFile,
		Run:      func(name string, args ...string) ([]byte, error) { return exec.Command(name, args...).Output() },
		LookPath: exec.LookPath,
		Landlock: restrict.ABI,
	}
}

var systemdVersion = regexp.MustCompile(`(?m)^systemd (\d+)`)

// Machine checks the machine, and returns a finding for each check.
func Machine(s System) []Finding {
	var out []Finding
	if v, err := s.Run("systemctl", "--version"); err != nil {
		out = append(out, problem("systemd was not found", "the program needs a Linux system running systemd"))
	} else if m := systemdVersion.FindSubmatch(v); m == nil {
		out = append(out, problem("could not read systemd's version", "check that systemctl --version works"))
	} else if n, _ := strconv.Atoi(string(m[1])); n < MinSystemd {
		out = append(out, problem(fmt.Sprintf("systemd %d is too old; %d or later is needed", n, MinSystemd),
			"upgrade systemd, or the distribution"))
	} else {
		out = append(out, ok(fmt.Sprintf("systemd %d", n)))
	}

	if _, err := s.LookPath("systemd-nspawn"); err != nil {
		out = append(out, problem("systemd-nspawn is not installed",
			"install it: on Debian, Ubuntu and Fedora it is in the package systemd-container"))
	} else {
		out = append(out, ok("systemd-nspawn is installed"))
	}

	if c, err := s.ReadFile("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		out = append(out, problem("control groups are not the unified hierarchy (version 2), which the boxes need",
			"use a distribution that mounts it, as all current ones do, or boot with systemd.unified_cgroup_hierarchy=1"))
	} else {
		have := strings.Fields(string(c))
		var missing []string
		for _, want := range []string{"memory", "cpu", "pids"} {
			if !contains(have, want) {
				missing = append(missing, want)
			}
		}
		if len(missing) > 0 {
			out = append(out, warning("the control groups lack the "+strings.Join(missing, ", ")+" controller(s), which limits on memory and processors need",
				"enable them in the kernel or at boot; boxes still run, but memory and cpus grants will not hold"))
		} else {
			out = append(out, ok("control groups: the unified hierarchy, with the memory, cpu and pids controllers"))
		}
	}

	if b, err := s.ReadFile("/proc/sys/user/max_user_namespaces"); err != nil {
		out = append(out, problem("this kernel has no user namespaces, which the boxes run in",
			"use a kernel built with user namespaces, as distributions' kernels are"))
	} else if n, _ := strconv.Atoi(strings.TrimSpace(string(b))); n < 1 {
		out = append(out, problem("user namespaces are switched off (user.max_user_namespaces is 0)",
			"switch them on: sudo sysctl user.max_user_namespaces=15000, and the same in /etc/sysctl.d to keep it"))
	} else {
		out = append(out, ok("user namespaces are allowed"))
	}

	if b, err := s.ReadFile("/proc/self/status"); err == nil && strings.Contains(string(b), "\nSeccomp:") {
		out = append(out, ok("system-call filtering (seccomp) is available"))
	} else {
		out = append(out, problem("this kernel has no system-call filtering (seccomp), which every box uses",
			"use a kernel built with seccomp, as distributions' kernels are"))
	}

	switch v := s.Landlock(); {
	case v == 0:
		out = append(out, problem("the kernel's Landlock is missing or switched off; it restricts OpenCode and the agent's commands, and agents do not start without it",
			"use a kernel with Landlock among its security modules: /sys/kernel/security/lsm lists them, and the kernel's lsm= boot setting chooses them"))
	case v < restrict.NetABI:
		out = append(out, problem(fmt.Sprintf("the kernel's Landlock is version %d; version %d (Linux 6.7) or later is needed to keep the agent's commands away from OpenCode's port", v, restrict.NetABI),
			"upgrade the kernel"))
	default:
		out = append(out, ok(fmt.Sprintf("the kernel's Landlock, version %d", v)))
	}
	return out
}

func contains(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}
	return false
}

// Problems returns the findings that are problems, warnings among them.
func Problems(fs []Finding) []Finding {
	var out []Finding
	for _, f := range fs {
		if !f.OK {
			out = append(out, f)
		}
	}
	return out
}

// Blocking returns the problems that stop boxes running.
func Blocking(fs []Finding) []Finding {
	var out []Finding
	for _, f := range Problems(fs) {
		if !f.Warn {
			out = append(out, f)
		}
	}
	return out
}

package box

import "fmt"

// Bind is a host folder given to the box.
type Bind struct {
	Source   string
	Target   string
	ReadOnly bool
}

// Spec describes one start of a box.
type Spec struct {
	Machine string // the container's name, from name.Machine
	Unit    string // the temporary service, from name.BoxUnit
	Root    string // the fresh root folder
	Owner   Owner  // the account the agent runs as
	Workdir string // the working folder inside the box
	Binds   []Bind // granted folders, and host folders BuildRoot asked for
	// Hidden are paths inside the binds, each covered with an empty node
	// that nothing in the box may open. Each must exist.
	Hidden []string
	// SystemCalls are allowed besides nspawn's own list, such as the one
	// perf needs.
	SystemCalls []string
	Env         []string // extra environment, NAME=value
	Command     []string // what runs in the box
	// Properties are more settings for the box's service, such as the
	// owner's limits on memory and processors.
	Properties []string
	// Older systemd-nspawn programs, such as systemd 257's in Debian 13,
	// lack two options (found on Debian): without its own option for
	// socket families, the same restriction goes on the box's service,
	// which systemd has supported far longer; without --cleanup, the
	// optional tidying after a stop is left out.
	NoAddressFamiliesOption bool
	NoCleanupOption         bool
}

// The box's isolation settings: a user namespace mapping user ids one to
// one, no new privileges, a system-call filter, and a list of socket
// families.
const (
	SystemCallFilter = "~@mount @reboot @swap @raw-io @obsolete @cpu-emulation @keyring @module @clock"
	AddressFamilies  = "AF_UNIX AF_INET AF_INET6 AF_NETLINK"
	// LandlockCalls are the system calls the restriction inside the box
	// makes, added to nspawn's own list of allowed calls: systemd 255's
	// nspawn, in Ubuntu 24.04, leaves them out and refuses them (found on
	// Ubuntu), where later ones allow them.
	LandlockCalls = "landlock_create_ruleset landlock_add_rule landlock_restrict_self"
)

// NspawnArgs is the systemd-nspawn command line. The box shares the host's
// network.
func (s Spec) NspawnArgs() []string {
	args := []string{
		"systemd-nspawn",
		"--quiet",
		"--keep-unit",
		"--register=yes",
		"--directory=" + s.Root,
		"--machine=" + s.Machine,
		"--hostname=" + s.Machine,
		"--private-users=identity",
		"--no-new-privileges=yes",
		"--system-call-filter=" + SystemCallFilter,
		"--system-call-filter=" + LandlockCalls,
	}
	for _, c := range s.SystemCalls {
		args = append(args, "--system-call-filter="+c)
	}
	if !s.NoAddressFamiliesOption {
		args = append(args, "--restrict-address-families="+AddressFamilies)
	}
	args = append(args,
		"--resolv-conf=bind-stub",
		"--timezone=bind",
		"--link-journal=no",
		"--console=pipe",
		// A stub init runs first and reaps the processes the agent leaves
		// behind; the agent's command runs second. nspawn's manual
		// recommends this for any program that is not an init or a shell.
		"--as-pid2",
		"--bind-ro=/usr",
		// The short form, because systemd 257's nspawn calls it --user and
		// later ones --uid (found on Debian).
		"-u", s.Owner.Name,
		"--chdir="+s.Workdir,
		"--setenv=HOME="+s.Owner.Home,
		"--setenv=USER="+s.Owner.Name,
		"--setenv=LOGNAME="+s.Owner.Name,
		"--setenv=PATH=/usr/local/bin:/usr/bin:/bin",
		"--setenv=CONTAINER="+s.Machine,
	)
	for _, e := range s.Env {
		args = append(args, "--setenv="+e)
	}
	for _, b := range s.Binds {
		flag := "--bind="
		if b.ReadOnly {
			flag = "--bind-ro="
		}
		target := b.Target
		if target == "" {
			target = b.Source
		}
		args = append(args, flag+b.Source+":"+target)
	}
	// After the binds, which they lie inside.
	for _, h := range s.Hidden {
		args = append(args, "--inaccessible="+h)
	}
	args = append(args, "--")
	return append(args, s.Command...)
}

// RunArgs is the systemd-run command line that starts the box as a
// temporary service, with the settings of systemd's own
// systemd-nspawn@.service: it reports when it is ready, owns its control
// group, allows no devices beyond terminals, and cleans up after itself.
func (s Spec) RunArgs() []string {
	props := []string{
		"Type=notify",
		"KillMode=mixed",
		"Slice=machine.slice",
		"Delegate=yes",
		"DelegateSubgroup=supervisor",
		"TasksMax=16384",
		"TimeoutSec=2min",
		"DevicePolicy=closed",
		"DeviceAllow=char-pts rw",
	}
	if s.NoAddressFamiliesOption {
		props = append(props, "RestrictAddressFamilies="+AddressFamilies)
	}
	props = append(props, s.Properties...)
	if !s.NoCleanupOption {
		// --cleanup needs the root folder, or it looks for an image under
		// /var/lib/machines and fails.
		props = append(props, "ExecStopPost=systemd-nspawn --cleanup --directory="+s.Root+" --machine="+s.Machine)
	}
	args := []string{"systemd-run", "--unit=" + s.Unit, "--description=" + fmt.Sprintf("box %s", s.Machine), "--collect", "--quiet"}
	for _, p := range props {
		args = append(args, "--property="+p)
	}
	args = append(args, "--")
	return append(args, s.NspawnArgs()...)
}

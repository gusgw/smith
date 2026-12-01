// Command boxexp tries the box's settings on a real machine. Run as root on a
// test machine, it builds a box's root, starts the box as a temporary systemd
// service, adds and removes a folder through systemd-machined, opens shells
// inside and records their restrictions, stops the box and checks that
// nothing is left. It touches only the program's own folders and names, and
// removes them at the end. It prints a report.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"smith/internal/box"
	"smith/internal/name"
)

const check = `echo "id: $(id)"
grep -E '^(Uid|Gid|CapInh|CapPrm|CapEff|CapBnd|CapAmb|NoNewPrivs|Seccomp|Seccomp_filters):' /proc/self/status
touch /usr/probe-file 2>/dev/null && echo "write to /usr: allowed" || echo "write to /usr: refused"
mkdir -p /tmp/probe-mount && (mount -t tmpfs none /tmp/probe-mount 2>/dev/null && echo "mount: allowed" || echo "mount: refused")
(unshare -U true 2>/dev/null && echo "new user namespace: allowed" || echo "new user namespace: refused")
echo "root folder: $(ls / | tr '\n' ' ')"`

func main() {
	ownerName := flag.String("owner", "", "the account the agent runs as")
	agent := flag.String("agent", "exp", "the agent's name")
	keep := flag.Bool("keep", false, "leave the box running (for inspection)")
	flag.Parse()
	if os.Geteuid() != 0 {
		fail("run as root")
	}
	u, err := user.Lookup(*ownerName)
	if err != nil {
		fail("owner: %v", err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	owner := box.Owner{Name: u.Username, UID: uid, GID: gid, Home: u.HomeDir, Shell: shellOf(u.Username)}

	machine, unit := name.Machine(*agent), name.BoxUnit(*agent)
	runDir := filepath.Join(name.RuntimeDir(), "boxes", *agent)
	expDir := filepath.Join(name.StateDir(), "experiment")
	root := filepath.Join(runDir, "root")
	work := filepath.Join(expDir, "work")
	extra := filepath.Join(expDir, "extra")

	section("Before")
	if out, err := run("machinectl", "show", machine, "-p", "State", "--value"); err == nil {
		fail("a machine called %s already exists (%s); refusing to touch it", machine, strings.TrimSpace(out))
	}
	createdState := !exists(name.StateDir())
	createdRun := !exists(name.RuntimeDir())
	report("machine name %s and unit %s are free", machine, unit)

	cleanup := func() {
		section("Clean-up")
		run("systemctl", "stop", unit)
		os.RemoveAll(runDir)
		os.RemoveAll(expDir)
		os.Remove(filepath.Join(name.RuntimeDir(), "boxes"))
		if createdRun {
			os.Remove(name.RuntimeDir())
		}
		if createdState {
			os.Remove(name.StateDir())
		}
		report("removed the experiment's folders")
	}
	defer func() {
		if r := recover(); r != nil {
			cleanup()
			panic(r)
		}
	}()

	section("Root folder")
	os.RemoveAll(runDir)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		fail("%v", err)
	}
	hostBinds, err := box.BuildRoot(root, owner, "/")
	must(err)
	listing, _ := run("find", root, "-maxdepth", "1", "-printf", "%f%y ")
	report("built %s without distribution tools: %s", root, listing)
	report("host folders to bind read-only: %v", hostBinds)
	must(os.MkdirAll(work, 0o755))
	must(os.Chown(work, owner.UID, owner.GID))

	binds := []box.Bind{{Source: work, Target: filepath.Join(owner.Home, "work")}}
	for _, b := range hostBinds {
		binds = append(binds, box.Bind{Source: b, ReadOnly: true})
	}
	spec := box.Spec{Machine: machine, Unit: unit, Root: root, Owner: owner, Workdir: owner.Home,
		Binds: binds, Command: []string{"/usr/bin/sleep", "infinity"}}

	section("Start")
	report("command: %s", strings.Join(spec.RunArgs(), " "))
	start := time.Now()
	if out, err := run(spec.RunArgs()[0], spec.RunArgs()[1:]...); err != nil {
		report("start failed: %v\n%s", err, out)
		journal(unit)
		cleanup()
		os.Exit(1)
	}
	state, _ := run("machinectl", "show", machine, "-p", "State", "--value")
	report("started in %s; machine state %s", time.Since(start).Round(time.Millisecond), strings.TrimSpace(state))
	leaderText, _ := run("machinectl", "show", machine, "-p", "Leader", "--value")
	leader := strings.TrimSpace(leaderText)
	unitState, _ := run("systemctl", "show", unit, "-p", "ActiveState,SubState,ControlGroup,Slice", "--no-pager")
	report("unit:\n%s", unitState)

	section("Every process in the box's control group")
	cg, _ := run("systemctl", "show", unit, "-p", "ControlGroup", "--value")
	// systemd reports the service started once nspawn is ready, which is a
	// moment before the agent's command has replaced nspawn's child.
	payload := "/sys/fs/cgroup" + strings.TrimSpace(cg) + "/payload/cgroup.procs"
	for i := 0; ; i++ {
		b, _ := os.ReadFile(payload)
		running := false
		for _, pid := range strings.Fields(string(b)) {
			cmd, _ := os.ReadFile("/proc/" + pid + "/cmdline")
			running = running || strings.HasPrefix(string(cmd), spec.Command[0])
		}
		if running {
			report("the agent's command was running %s after the start began", time.Since(start).Round(time.Millisecond))
			break
		}
		if i == 100 {
			report("the agent's command had not started after 10 seconds")
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	report("machined's leader is process %s", leader)
	filepath.WalkDir("/sys/fs/cgroup"+strings.TrimSpace(cg), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, pid := range strings.Fields(string(b)) {
			comm, _ := os.ReadFile("/proc/" + pid + "/cmdline")
			report("process %s in %s: %s", pid, strings.TrimPrefix(filepath.Dir(p), "/sys/fs/cgroup"), strings.ReplaceAll(strings.TrimSpace(string(comm)), "\x00", " "))
			status, _ := os.ReadFile("/proc/" + pid + "/status")
			var fields []string
			for _, l := range strings.Split(string(status), "\n") {
				for _, k := range []string{"Uid:", "CapEff:", "CapBnd:", "NoNewPrivs:", "Seccomp:"} {
					if strings.HasPrefix(l, k) {
						fields = append(fields, strings.Join(strings.Fields(l), " "))
					}
				}
			}
			report("  %s", strings.Join(fields, "; "))
		}
		return nil
	})

	section("A folder added and removed through systemd-machined")
	must(os.MkdirAll(extra, 0o755))
	must(os.WriteFile(filepath.Join(extra, "note"), []byte("added while running\n"), 0o644))
	target := filepath.Join(owner.Home, "extra")
	if out, err := run("machinectl", "bind", "--read-only", "--mkdir", machine, extra, target); err != nil {
		report("bind failed: %v %s", err, out)
	} else {
		out, _ := attach(leader, owner, "cat "+target+"/note; touch "+target+"/x 2>/dev/null && echo writable || echo read-only")
		report("inside after adding: %s", strings.TrimSpace(out))
		if out, err := run("nsenter", "-t", leader, "-m", "--", "umount", target); err != nil {
			report("removing failed: %v %s", err, out)
		}
		out, _ = attach(leader, owner, "test -e "+target+"/note && echo still there || echo gone")
		report("inside after removing: %s", strings.TrimSpace(out))
	}

	section("A shell attached with nsenter, with the owner's ids")
	out, err := attach(leader, owner, check)
	report("%s(error: %v)", out, err)

	section("A shell attached with no new privileges and no capabilities (setpriv)")
	out, err = run("nsenter", "-t", leader, "-a", "-e", "-w", "--", "/usr/bin/setpriv",
		"--reuid="+strconv.Itoa(owner.UID), "--regid="+strconv.Itoa(owner.GID), "--clear-groups",
		"--no-new-privs", "--inh-caps=-all", "--bounding-set=-all", "--", "/bin/sh", "-c", check)
	report("%s(error: %v)", out, err)

	if *keep {
		report("left running; stop with: systemctl stop %s", unit)
		return
	}

	section("Stop")
	stopAt := time.Now()
	out, err = run("systemctl", "stop", unit)
	report("stopped in %s (%v %s)", time.Since(stopAt).Round(time.Millisecond), err, strings.TrimSpace(out))
	_, err = run("machinectl", "show", machine)
	report("machine registered after stop: %v", err == nil)
	out, _ = run("journalctl", "-u", unit, "-n", "6", "--no-pager", "-o", "cat")
	report("journal at stop:\n%s", out)
	out, _ = run("systemctl", "show", unit, "-p", "LoadState,ActiveState", "--no-pager")
	report("unit after stop: %s", strings.ReplaceAll(strings.TrimSpace(out), "\n", ", "))
	for _, p := range []string{"/run/systemd/nspawn/" + machine, "/run/systemd/nspawn/propagate/" + machine} {
		report("%s left behind: %v", p, exists(p))
	}
	mounts, _ := run("findmnt", "-rn", "-o", "TARGET")
	left := 0
	for _, m := range strings.Split(mounts, "\n") {
		if strings.HasPrefix(m, runDir) {
			left++
			report("mount left: %s", m)
		}
	}
	report("mounts left under %s: %d", runDir, left)

	section("The agent's own command, run as the box's command")
	spec.Command = []string{"/bin/sh", "-c", check}
	if out, err := run(spec.RunArgs()[0], spec.RunArgs()[1:]...); err != nil {
		report("start failed: %v %s", err, out)
	} else {
		for i := 0; i < 100; i++ {
			if _, err := run("machinectl", "show", machine); err != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		out, _ := run("journalctl", "-u", unit, "-n", "40", "--no-pager", "-o", "cat")
		lines := strings.Split(out, "\n")
		if i := len(lines) - 25; i > 0 {
			lines = lines[i:]
		}
		report("journal:\n%s", strings.Join(lines, "\n"))
		run("systemctl", "stop", unit)
	}
	cleanup()

	section("After")
	report("%s exists: %v; %s exists: %v", name.StateDir(), exists(name.StateDir()), name.RuntimeDir(), exists(name.RuntimeDir()))

	section("Machine names")
	for _, n := range []string{name.Machine("exp"), name.Name + "-exp", name.Name + "_exp"} {
		out, _ := run("systemd-nspawn", "--quiet", "--machine="+n, "--directory=/nonexistent-probe", "true")
		report("%s: %s", n, strings.TrimSpace(out))
	}
}

func attach(leader string, o box.Owner, script string) (string, error) {
	return run("nsenter", "-t", leader, "-a", "-S", strconv.Itoa(o.UID), "-G", strconv.Itoa(o.GID), "-e", "-w", "--", "/bin/sh", "-c", script)
}

func run(cmd string, args ...string) (string, error) {
	out, err := exec.Command(cmd, args...).CombinedOutput()
	return string(out), err
}

func journal(unit string) {
	out, _ := run("journalctl", "-u", unit, "-n", "30", "--no-pager")
	report("journal:\n%s", out)
}

func shellOf(user string) string {
	b, _ := os.ReadFile("/etc/passwd")
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Split(l, ":")
		if len(f) == 7 && f[0] == user {
			return f[6]
		}
	}
	return "/bin/sh"
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return !errors.Is(err, os.ErrNotExist)
}

func section(s string) { fmt.Printf("\n## %s\n", s) }

func report(f string, a ...any) { fmt.Printf("- "+f+"\n", a...) }

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "boxexp: "+f+"\n", a...)
	os.Exit(1)
}

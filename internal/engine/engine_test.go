package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/box"
)

// fakeSystemd stands in for systemd-run, systemctl, machinectl and the engine's own runs in a box.
type fakeSystemd struct {
	calls   [][]string
	running map[string]bool
	help    string // what systemd-nspawn --help prints
}

func (f *fakeSystemd) Run(_ context.Context, argv ...string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	switch {
	case argv[0] == "machinectl" && argv[1] == "show" && argv[3] == "-p" && argv[4] == "State":
		if f.running[argv[2]] {
			return []byte("running\n"), nil
		}
		return []byte("Could not get path to machine"), errors.New("exit status 1")
	case argv[0] == "machinectl" && argv[1] == "show":
		return []byte("4242\n"), nil
	case argv[0] == "systemd-nspawn" && argv[1] == "--help":
		return []byte(f.help), nil
	case argv[0] == "systemd-run":
		for _, a := range argv {
			if m, ok := strings.CutPrefix(a, "--machine="); ok {
				f.running[m] = true
			}
		}
	case argv[0] == "systemctl" && argv[1] == "stop":
		for m := range f.running {
			delete(f.running, m)
		}
	}
	return nil, nil
}

func TestStartRefusesABoxThatRuns(t *testing.T) {
	f := &fakeSystemd{running: map[string]bool{}}
	n := Nspawn{R: f}
	s := box.Spec{Machine: "m.alice", Unit: "m-box@alice.service", Root: "/run/m/boxes/alice/root",
		Owner: box.Owner{Name: "a", UID: 1000, GID: 1000, Home: "/home/a"}, Workdir: "/home/a", Command: []string{"/bin/true"}}
	ctx := context.Background()
	if err := n.Start(ctx, s); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls[2][:2], []string{"systemd-run", "--unit=m-box@alice.service"}) {
		t.Fatalf("start ran %v", f.calls[2])
	}
	if err := n.Start(ctx, s); !errors.Is(err, ErrRunning) {
		t.Fatalf("second start: %v", err)
	}
	if err := n.Stop(ctx, s.Unit); err != nil {
		t.Fatal(err)
	}
	if running, _ := n.Running(ctx, s.Machine); running {
		t.Fatal("still running after stop")
	}
}

func TestBindAndUnbind(t *testing.T) {
	f := &fakeSystemd{running: map[string]bool{"m.alice": true}}
	n := Nspawn{R: f, Self: "/lib/x"}
	ctx := context.Background()
	if err := n.Bind(ctx, "m.alice", "/srv/data", "/home/a/data", true); err != nil {
		t.Fatal(err)
	}
	if err := n.Unbind(ctx, "m.alice", "/home/a/data"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"machinectl", "bind", "--mkdir", "--read-only", "m.alice", "/srv/data", "/home/a/data"},
		// Parted from the host's own mount.
		{"machinectl", "show", "m.alice", "-p", "Leader", "--value"},
		{"/lib/x", InBoxCommand, "4242", "part", "/home/a/data"},
		{"machinectl", "show", "m.alice", "-p", "Leader", "--value"},
		{"/lib/x", InBoxCommand, "4242", "unmount", "/home/a/data"},
	}
	for i, w := range want {
		if !slices.Equal(f.calls[i], w) {
			t.Errorf("call %d: %v, want %v", i, f.calls[i], w)
		}
	}
}

// An older systemd-nspawn, such as systemd 257's in Debian 13, lacks two
// options: the box's service then carries the socket families itself, and
// the tidying after a stop is left out (found on Debian).
func TestAnOlderNspawnGetsTheSameRestrictions(t *testing.T) {
	s := box.Spec{Machine: "m.alice", Unit: "m-box@alice.service", Root: "/run/m/boxes/alice/root",
		Owner: box.Owner{Name: "a", UID: 1000, GID: 1000, Home: "/home/a"}, Workdir: "/home/a", Command: []string{"/bin/true"}}
	for _, c := range []struct {
		help        string
		inNspawn    bool
		inService   bool
		withCleanup bool
	}{
		{"  --restrict-address-families=LIST\n  --cleanup\n", true, false, true},
		{"  --system-call-filter=LIST\n", false, true, false},
	} {
		f := &fakeSystemd{running: map[string]bool{}, help: c.help}
		if err := (Nspawn{R: f}).Start(context.Background(), s); err != nil {
			t.Fatal(err)
		}
		run := strings.Join(f.calls[2], " ")
		if got := strings.Contains(run, " --restrict-address-families="); got != c.inNspawn {
			t.Errorf("%q: nspawn's own option %v", c.help, got)
		}
		if got := strings.Contains(run, "--property=RestrictAddressFamilies=AF_UNIX"); got != c.inService {
			t.Errorf("%q: the service's property %v", c.help, got)
		}
		if got := strings.Contains(run, "--cleanup"); got != c.withCleanup {
			t.Errorf("%q: cleanup %v", c.help, got)
		}
	}
}

// A machine machinectl does not know is not running, whatever it answers.
func TestAnUnknownMachineIsNotRunning(t *testing.T) {
	f := &fakeSystemd{running: map[string]bool{}}
	if running, err := (Nspawn{R: f}).Running(context.Background(), "m.nobody"); running || err != nil {
		t.Fatalf("running %v, %v", running, err)
	}
}

// Several processes in a box can have the first program's name, as what
// Claude Code starts to speak with it has. The one to stop is the first.
func TestTheBoxsFirstProgramIsTheOneStopped(t *testing.T) {
	proc := t.TempDir()
	for pid, x := range map[string][2]string{
		"900": {"tool-supervisor", "NSpid:\t900\t310\n"},
		"77":  {"bash", "NSpid:\t77\t1\n"},
		"801": {"tool-supervisor", "Name:\tx\nNSpid:\t801\t2\nThreads:\t1\n"},
		"100": {"tool-supervisor", "NSpid:\t100\t45\n"},
	} {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		os.WriteFile(filepath.Join(proc, pid, "comm"), []byte(x[0]+"\n"), 0o644)
		os.WriteFile(filepath.Join(proc, pid, "status"), []byte(x[1]), 0o644)
	}
	if got := firstOf(proc, "tool-supervisor", []string{"900", "77", "5", "801", "100"}); got != "801" {
		t.Errorf("found %q", got)
	}
	if got := firstOf(proc, "other", []string{"900", "801"}); got != "" {
		t.Errorf("found %q for a name that none has", got)
	}
}

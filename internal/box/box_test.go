package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildRootCopiesTheHostsLinksAndAddsTheOwner(t *testing.T) {
	host := t.TempDir()
	os.Symlink("usr/bin", filepath.Join(host, "bin"))
	os.Symlink("usr/lib", filepath.Join(host, "lib64"))
	os.Mkdir(filepath.Join(host, "lib"), 0o755) // a host that is not merged-/usr here
	root := filepath.Join(t.TempDir(), "root")
	o := Owner{Name: "alice", UID: os.Getuid(), GID: os.Getgid(), Home: "/home/alice", Shell: "/bin/zsh"}
	binds, err := BuildRoot(root, o, host)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(binds, []string{"/lib"}) {
		t.Fatalf("binds %v, want [/lib]", binds)
	}
	if target, _ := os.Readlink(filepath.Join(root, "bin")); target != "usr/bin" {
		t.Fatalf("bin links to %q", target)
	}
	if _, err := os.Lstat(filepath.Join(root, "sbin")); !os.IsNotExist(err) {
		t.Fatal("made a link the host does not have")
	}
	passwd, _ := os.ReadFile(filepath.Join(root, "etc/passwd"))
	if !strings.Contains(string(passwd), "alice:x:") || !strings.Contains(string(passwd), ":/home/alice:/bin/zsh") {
		t.Fatalf("passwd: %s", passwd)
	}
	fi, err := os.Stat(filepath.Join(root, "tmp"))
	if err != nil || fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0o777 {
		t.Fatalf("tmp: %v %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(filepath.Join(root, "home/alice")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("home: %v", err)
	}
}

func TestBuildRootRefusesRootAsOwner(t *testing.T) {
	if _, err := BuildRoot(t.TempDir(), Owner{Name: "root", UID: 0, Home: "/root"}, "/"); err == nil {
		t.Fatal("root accepted as the owner")
	}
}

func TestStartArgumentsCarryTheIsolation(t *testing.T) {
	s := Spec{Machine: "m-x", Unit: "m-box@x.service", Root: "/run/m/boxes/x/root",
		Owner: Owner{Name: "alice", UID: 1000, GID: 1000, Home: "/home/alice"}, Workdir: "/home/alice",
		Binds:   []Bind{{Source: "/srv/w", Target: "/home/alice/w"}, {Source: "/lib", ReadOnly: true}},
		Command: []string{"/usr/bin/sleep", "infinity"}}
	args := s.RunArgs()
	for _, want := range []string{
		"--unit=m-box@x.service", "--property=Type=notify", "--property=Delegate=yes", "--property=DevicePolicy=closed",
		"--property=ExecStopPost=systemd-nspawn --cleanup --directory=/run/m/boxes/x/root --machine=m-x", "--as-pid2",
		"systemd-nspawn", "--keep-unit", "--private-users=identity", "--no-new-privileges=yes",
		"--system-call-filter=" + SystemCallFilter, "--system-call-filter=" + LandlockCalls,
		"--restrict-address-families=" + AddressFamilies,
		"--bind-ro=/usr", "--bind=/srv/w:/home/alice/w", "--bind-ro=/lib:/lib",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %q", want)
		}
	}
	if i := slices.Index(args, "-u"); i < 0 || args[i+1] != "alice" {
		t.Errorf("no -u alice in %v", args)
	}
	if !slices.Equal(args[len(args)-3:], []string{"--", "/usr/bin/sleep", "infinity"}) {
		t.Errorf("command not last: %v", args[len(args)-3:])
	}
}

// A hidden path is covered after the binds, which it lies inside.
func TestHiddenPathsAreCoveredAfterTheBinds(t *testing.T) {
	s := Spec{Machine: "m-x", Unit: "m-box@x.service", Root: "/r", Owner: Owner{Name: "alice", Home: "/home/alice"},
		Workdir: "/srv/w", Binds: []Bind{{Source: "/srv/w"}}, Hidden: []string{"/srv/w/notes"}, Command: []string{"/bin/true"}}
	args := s.NspawnArgs()
	bind, hide := slices.Index(args, "--bind=/srv/w:/srv/w"), slices.Index(args, "--inaccessible=/srv/w/notes")
	if bind < 0 || hide < bind || hide > slices.Index(args, "--") {
		t.Fatalf("the cover is not after the bind and before the command: %v", args)
	}
}

// A system call the owner grants is added to nspawn's list.
func TestAGrantedSystemCallIsAllowed(t *testing.T) {
	s := Spec{Machine: "m-x", Unit: "u", Root: "/r", Owner: Owner{Name: "alice", Home: "/home/alice"},
		Workdir: "/w", SystemCalls: []string{"perf_event_open"}, Command: []string{"/bin/true"}}
	if !slices.Contains(s.NspawnArgs(), "--system-call-filter=perf_event_open") {
		t.Fatalf("not allowed: %v", s.NspawnArgs())
	}
}

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"smith/internal/name"
	"smith/internal/pin"
)

// Set-up needs root, so the other tests only look at it. Here the command
// itself is run, first with the option that only looks and then for real,
// by a root of a user namespace, on a view of /etc and /var/lib that only it
// has, with systemctl and groupadd standing by. The look opens nothing to
// write and reaches no network, as strace sees it from outside; and each
// thing that it says set-up would do, set-up then does, and nothing else.
func TestCheckALookAtSetUpAgainstSetUp(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "bin", name.Command())
	if out, err := exec.Command("go", "build", "-o", prog, "../../cmd/cli").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	ran := filepath.Join(dir, "ran")
	stubs := filepath.Join(dir, "stubs")
	os.MkdirAll(stubs, 0o755)
	for _, p := range []string{"systemctl", "groupadd"} {
		os.WriteFile(filepath.Join(stubs, p), []byte("#!/bin/sh\necho \"${0##*/} $*\" >> "+ran+"\n[ \"$1\" != --version ] || echo 'systemd 257 (257)'\n"), 0o755)
	}
	state := filepath.Join(dir, "state")
	oc := filepath.Join(state, name.Name, "opencode", pin.OpenCode.Version)
	os.MkdirAll(oc, 0o755)
	os.WriteFile(filepath.Join(oc, "opencode"), nil, 0o755)
	cc := filepath.Join(state, name.Name, "claude-code", pin.ClaudeCode.Version)
	os.MkdirAll(cc, 0o755)
	os.WriteFile(filepath.Join(cc, "claude"), nil, 0o755)
	os.MkdirAll(filepath.Join(state, name.Name, "claude-code", "1.0.0"), 0o755)
	// Set-up refuses a machine without it, as one that only builds may be. It
	// is looked for and not run.
	os.WriteFile(filepath.Join(stubs, "systemd-nspawn"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	etc := filepath.Join(dir, "etc")
	os.MkdirAll(filepath.Join(etc, "systemd", "system"), 0o755)
	os.WriteFile(filepath.Join(etc, "token"), []byte("t"), 0o600)
	in := func(before []string, args ...string) (string, error) {
		argv := append([]string{"-rm", "--", "sh", "-c",
			`mkdir -p "$0/was" && mount --rbind /etc "$0/was" && mount --bind "$0/etc" /etc && mount --bind "$0/state" /var/lib && ` +
				`for f in passwd group nsswitch.conf ssl ca-certificates resolv.conf hosts localtime os-release subuid subgid; do [ -e "/etc/$f" ] || [ -L "/etc/$f" ] || ln -s "$0/was/$f" /etc/; done; exec "$@"`, dir}, before...)
		cmd := exec.Command("unshare", append(append(argv, prog), args...)...)
		cmd.Env = append(os.Environ(), "PATH="+stubs+":/usr/bin:/bin:/usr/sbin:/sbin", "SUDO_USER=")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	files := func() []string {
		out, _ := exec.Command("find", etc, state, "-type", "f", "-printf", "%P %s %T@\n", "-o", "-type", "d", "-printf", "%P\n").Output()
		return strings.Split(string(out), "\n")
	}
	trace := filepath.Join(dir, "trace")
	args := []string{"setup", "--homeserver", "https://matrix.example.org", "--owner", "@you:example.org", "--endpoint", "https://models.example.org/v1", "--model", "m", "--token-file", "/etc/token"}
	if out, err := in(nil, "version"); err != nil { // and the links are made
		t.Skipf("no view of /etc of a program's own can be made here: %v %s", err, out)
	}
	var seen []string
	if _, err := exec.LookPath("strace"); err == nil {
		seen = []string{"strace", "-f", "-o", trace, "-e", "trace=%file,%network"}
	}
	was := files()
	look, err := in(seen, append(args, lookOption)...)
	if err != nil {
		t.Fatalf("%v\n%s", err, look)
	}
	if now := files(); !slices.Equal(was, now) {
		t.Errorf("the look changed files:\n%q\n%q", was, now)
	}
	b, _ := os.ReadFile(trace)
	writes := regexp.MustCompile(`O_WRONLY|O_RDWR|O_CREAT|mkdir|rename|unlink|chmod|chown|symlink|link\(|connect\(|sendto|utimens|truncate`)
	// The name of an account or a group may be looked up by a service of the
	// machine's own, nscd or systemd's, through its socket: that is reading.
	// What is sent without an address goes where an earlier line connected.
	lookups := regexp.MustCompile(`connect\(\d+, \{sa_family=AF_UNIX, sun_path="(/var)?/run/(nscd/socket|systemd/userdb/[^"/]+)"|sendto\(.*, NULL, 0\)`)
	for _, l := range strings.Split(string(b), "\n") {
		if writes.MatchString(l) && !lookups.MatchString(l) && !strings.Contains(l, "readlink") && !strings.Contains(l, `"/dev/`) && !strings.Contains(l, ran) {
			t.Errorf("seen from outside, the look did this: %s", l)
		}
	}
	if got := read(ran); got != "systemctl --version\n" {
		t.Errorf("the look ran %q", got)
	}
	os.Remove(ran)
	if out, err := in(nil, args...); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := read(ran); got != "systemctl --version\ngroupadd --system "+name.Group()+"\nsystemctl daemon-reload\nsystemctl enable --now "+name.RootService()+".socket\nsystemctl try-restart "+name.RootService()+".service\n" ||
		!strings.Contains(look, "Would create the group") || strings.Count(look, "Would have systemd read") != 1 || !strings.Contains(look, "Would start the root service's socket") || !strings.Contains(look, "Would restart the root service") {
		t.Errorf("set-up ran:\n%s\nand the look said:\n%s", got, look)
	}
	for _, f := range files() {
		path, _, isFile := strings.Cut(f, " ")
		if isFile && !slices.Contains(was, f) && !strings.Contains(look, filepath.Base(path)) {
			t.Errorf("set-up wrote %s, of which the look said nothing:\n%s", path, look)
		}
	}
	for _, f := range was {
		if path, _, _ := strings.Cut(f, " "); !slices.ContainsFunc(files(), func(g string) bool { return strings.HasPrefix(g+" ", path+" ") }) && !strings.Contains(look, "Would remove Claude Code "+filepath.Base(path)) {
			t.Errorf("set-up took %s away, of which the look said nothing", path)
		}
	}
	if again, err := in(nil, "setup", "--keep", lookOption); err != nil || strings.Contains(again, "Would write") || strings.Contains(again, "Would remove") {
		t.Errorf("a look at --keep when all is as it should be: %v\n%s", err, again)
	}
}

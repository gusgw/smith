package grants

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseChecksAndNormalises(t *testing.T) {
	for _, c := range []struct{ kind, value, want, err string }{
		{"bind", "/home/a/src/p/", "bind=/home/a/src/p", ""},
		{"bind", "/home/a/src/./p:ro", "bind=/home/a/src/p:ro", ""},
		{"bind", "src/p", "", "absolute path"},
		{"bind", "/", "", "whole machine"},
		{"bind", "/x:rw", "", "PATH:ro"},
		{"room", "!abc:example.org", "room=!abc:example.org", ""},
		{"room", "#alias:example.org", "", "not a room id"},
		{"room", "!cE0SGqMDZDaF-MaaLneOcPvNL3mfE6NgW5yIingvaa8", "room=!cE0SGqMDZDaF-MaaLneOcPvNL3mfE6NgW5yIingvaa8", ""},
		{"room", "!short", "", "not a room id"},
		{"token", "openrouter", "token=openrouter", ""},
		{"env", "GH_TOKEN=token:github", "env=GH_TOKEN=token:github", ""},
		{"env", "GH_TOKEN=secretvalue", "", "VAR=token:NAME"},
		{"allow", "shell:make *", "allow=shell:make *", ""},
		{"bind", "/x\nroom=!evil:x", "", "one line"},
		{"frobnicate", "x", "", "unknown kind"},
		{"aws", "work", "aws=work", ""},
		{"aws", "a b", "", "not a name for aws"},
		{"gcp", "deploy", "gcp=deploy", ""},
		{"memory", "8G", "memory=8G", ""},
		{"memory", "50%", "memory=50%", ""},
		{"memory", "infinity", "memory=infinity", ""},
		{"memory", "8 GB", "", "a size such as"},
		{"cpus", "1.5", "cpus=1.5", ""},
		{"cpus", "2", "cpus=2", ""},
		{"cpus", "0.0", "", "above 0"},
		{"cpus", "1.234", "", "above 0"},
		{"gh", "true", "gh=true", ""},
		{"glab", "yes", "", "takes the value true"},
		{"sign", "yes", "sign=yes", ""},
		{"sign", "always", "sign=always", ""},
		{"sign", "work", "", "sign takes yes"},
		{"hide", "/home/o/work/notes/", "hide=/home/o/work/notes", ""},
		{"hide", "notes", "", "absolute path"},
		{"bind", "/srv/a:b", "", "bind takes PATH or PATH:ro"},
		{"hide", "/", "", "cannot be hidden"},
		{"gpu", "true", "gpu=true", ""},
		{"wayland", "true", "wayland=true", ""},
		{"perf", "yes", "", "takes the value true"},
		{"claude-login", "true", "claude-login=true", ""},
		{"claude-login", "mine", "", "takes the value true"},
	} {
		g, err := Parse(c.kind, c.value)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %q: got %v, want an error about %q", c.kind, c.value, err, c.err)
		case c.err == "" && (err != nil || g.String() != c.want):
			t.Errorf("%s %q: got %v %v, want %s", c.kind, c.value, g, err, c.want)
		}
	}
}

func TestChangesAreIdempotentLoggedAndKeepTheRoomList(t *testing.T) {
	r := &Record{Dir: t.TempDir(), Now: func() time.Time { return time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC) }}
	room, _ := Parse("room", "!abc:example.org")
	bind, _ := Parse("bind", "/home/a/src/p")
	for _, step := range []struct {
		add  bool
		g    Grant
		want bool
	}{{true, room, true}, {true, room, false}, {true, bind, true}, {false, bind, true}, {false, bind, false}} {
		changed, err := r.Change(step.add, step.g, "test grant")
		if err != nil || changed != step.want {
			t.Fatalf("%v %v: changed %v err %v", step.add, step.g, changed, err)
		}
	}
	all, _ := r.Read()
	if len(all) != 1 || all[0] != room {
		t.Fatalf("record %v", all)
	}
	rooms, _ := os.ReadFile(r.RoomsFile())
	if string(rooms) != "!abc:example.org\n" {
		t.Fatalf("rooms %q", rooms)
	}
	allow, _ := Parse("allow", "shell:make *")
	r.Change(true, allow, "test grant")
	if allows, _ := os.ReadFile(r.AllowsFile()); string(allows) != "shell:make *\n" {
		t.Fatalf("allows %q", allows)
	}
	key, _ := Parse("ssh-key", "forge")
	r.Change(true, key, "test grant")
	if keys, _ := os.ReadFile(r.SSHKeysFile()); string(keys) != "forge\n" {
		t.Fatalf("ssh keys %q", keys)
	}
	for _, f := range []string{"grants", "rooms", "allows", "ssh-keys", "folders"} {
		fi, _ := os.Stat(filepath.Join(r.Dir, f))
		if fi.Mode().Perm()&0o007 != 0 {
			t.Errorf("%s is readable by others: %v", f, fi.Mode())
		}
	}
	log, _ := os.ReadFile(filepath.Join(r.Dir, "grants.log"))
	want := "2026-11-08T12:00:00Z +room=!abc:example.org by test grant\n" +
		"2026-11-08T12:00:00Z +bind=/home/a/src/p by test grant\n" +
		"2026-11-08T12:00:00Z -bind=/home/a/src/p by test grant\n" +
		"2026-11-08T12:00:00Z +allow=shell:make * by test grant\n" +
		"2026-11-08T12:00:00Z +ssh-key=forge by test grant\n"
	if string(log) != want {
		t.Fatalf("log:\n%s", log)
	}
}

// Concurrent changes under the lock lose nothing.
func TestConcurrentChangesUnderTheLock(t *testing.T) {
	r := &Record{Dir: t.TempDir()}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, _ := Parse("token", "t"+strings.Repeat("x", i))
			if _, err := r.Change(true, g, "test"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	all, err := r.Read()
	if err != nil || len(all) != 20 {
		t.Fatalf("%d grants, %v", len(all), err)
	}
}

// A folder granted again with the other mode keeps one grant, with the new
// mode; revoking the folder removes it whatever its mode.
func TestTheSameFolderIsOneGrant(t *testing.T) {
	r := &Record{Dir: t.TempDir()}
	rw, _ := Parse("bind", "/home/a/p")
	ro, _ := Parse("bind", "/home/a/p/:ro")
	for _, step := range []struct {
		add  bool
		g    Grant
		want bool
		left []Grant
	}{
		{true, rw, true, []Grant{rw}},
		{true, ro, true, []Grant{ro}},
		{true, ro, false, []Grant{ro}},
		{false, rw, true, nil},
		{false, ro, false, nil},
	} {
		changed, err := r.Change(step.add, step.g, "test")
		if err != nil || changed != step.want {
			t.Fatalf("%v %v: changed %v err %v", step.add, step.g, changed, err)
		}
		if all, _ := r.Read(); !slices.Equal(all, step.left) {
			t.Fatalf("%v %v: record %v", step.add, step.g, all)
		}
	}
}

// The bridge's list of granted folders follows the folder grants, each with
// its mode, so that a request can say where its paths lie.
func TestTheFoldersListFollowsTheFolderGrants(t *testing.T) {
	r := &Record{Dir: t.TempDir(), Now: time.Now}
	rw, _ := Parse("bind", "/home/a/src/p")
	ro, _ := Parse("bind", "/data/ref:ro")
	r.Change(true, rw, "test grant")
	r.Change(true, ro, "test grant")
	if got, _ := os.ReadFile(r.FoldersFile()); string(got) != "/home/a/src/p\n/data/ref:ro\n" {
		t.Fatalf("folders %q", got)
	}
	r.Change(false, rw, "test grant")
	if got, _ := os.ReadFile(r.FoldersFile()); string(got) != "/data/ref:ro\n" {
		t.Fatalf("folders after a revocation %q", got)
	}
}

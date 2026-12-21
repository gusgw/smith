package rootd

import (
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/internal/config"
	"smith/internal/name"
)

// withHome gives the rig's owner a home of their own, holding a token, two
// aws profiles, a gcp key and gh's settings.
func withHome(t *testing.T, r *rig) string {
	t.Helper()
	home := t.TempDir()
	write := func(rel, text string) {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".config/"+name.Name+"/tokens/forge", "s3cr3t-value\n")
	write(".aws/config", "[profile work]\nregion = eu-west-2\nsso_session = corp\n\n[profile other]\nregion = us-east-1\n\n[sso-session corp]\nsso_start_url = https://corp.example\n")
	write(".aws/credentials", "[work]\naws_access_key_id = AKWORK\n\n[other]\naws_access_key_id = AKOTHER\n")
	write(".config/"+name.Name+"/gcp/deploy.json", `{"type": "service_account"}`)
	write(".config/gh/hosts.yml", "github.com: {}\n")
	write(".ssh/known_hosts", "code.example ssh-ed25519 AAAAhost\n")
	write(".ssh/work/id_ed25519-forge.pub", "ssh-ed25519 AAAAforge forge\n")
	write(".ssh/work/id_ed25519-forge", "PRIVATE KEY\n")
	write(".ssh/id_ed25519-other.pub", "ssh-ed25519 AAAAother other\n")
	write(".ssh/id_ed25519-other", "PRIVATE KEY\n")
	write(".ssh/config", "Host code\n  HostName code.example\n  IdentityFile ~/.ssh/work/id_ed25519-forge\n  IdentityFile ~/.ssh/id_ed25519-other\nHost *\n  ServerAliveInterval 30\n")
	write(".gitconfig", "[user]\n\tname = Owner\n")
	r.s.OwnerAccount = func(u string) (*user.User, error) {
		acc, err := user.Lookup(u)
		if err == nil {
			acc.HomeDir = home
		}
		return acc, err
	}
	r.s.Config = &config.Config{Owner: "@o:example.org", Model: config.Model{Endpoint: "https://m.example/v1", Name: "m"},
		OpenCode: config.OpenCode{Version: "2.2.6", Binary: "/usr/bin/true"}}
	r.s.Supervisor = "/usr/bin/sleep"
	r.s.Command = nil
	return home
}

// Granted tokens, variables and logins reach the box as files and in the
// file its shells load, never on a command line; a missing one is a
// warning, not a failure.
func TestGrantedValuesReachTheBoxButNoCommandLine(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	home := withHome(t, r)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	for _, g := range [][2]string{{"env", "FORGE_TOKEN=token:forge"}, {"aws", "work"}, {"gcp", "deploy"},
		{"gh", "true"}, {"glab", "true"}, {"token", "forge"}} {
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: g[0], Value: g[1]}); !resp.OK || resp.Live {
			t.Fatalf("grant %v while stopped: %+v", g, resp)
		}
	}
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	if !resp.OK || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "glab-cli does not exist") {
		t.Fatalf("start %+v", resp)
	}
	spec := r.e.running[name.Machine("alice")]
	secrets := filepath.Join(r.s.RunDir, "boxes", "alice", "secrets")
	env, _ := os.ReadFile(filepath.Join(secrets, "env"))
	for _, want := range []string{"export FORGE_TOKEN='s3cr3t-value'\n", "export AWS_PROFILE='work'\n",
		"export AWS_CONFIG_FILE='" + boxSecrets + "/aws/config'\n",
		"export GOOGLE_APPLICATION_CREDENTIALS='" + boxSecrets + "/gcp/deploy.json'\n"} {
		if !strings.Contains(string(env), want) {
			t.Errorf("the env file lacks %q:\n%s", want, env)
		}
	}
	awsConfig, _ := os.ReadFile(filepath.Join(secrets, "aws", "config"))
	awsCreds, _ := os.ReadFile(filepath.Join(secrets, "aws", "credentials"))
	if !strings.Contains(string(awsConfig), "[sso-session corp]") || strings.Contains(string(awsConfig), "other") ||
		!strings.Contains(string(awsCreds), "AKWORK") || strings.Contains(string(awsCreds), "AKOTHER") {
		t.Errorf("aws profiles:\n%s\n%s", awsConfig, awsCreds)
	}
	token := filepath.Join(home, ".config", name.Name, "tokens", "forge")
	if !slices.Contains(spec.Binds, box.Bind{Source: token, Target: token, ReadOnly: true}) ||
		!slices.Contains(spec.Binds, box.Bind{Source: filepath.Join(home, ".config/gh"), Target: filepath.Join(home, ".config/gh"), ReadOnly: true}) {
		t.Errorf("binds %+v", spec.Binds)
	}
	if !slices.Contains(spec.Env, "BASH_ENV="+envFile) {
		t.Errorf("no BASH_ENV in %v", spec.Env)
	}
	if hook, _ := os.ReadFile(filepath.Join(spec.Root, "etc", "zsh", "zshenv")); !strings.Contains(string(hook), ". "+envFile) {
		t.Errorf("zshenv %q", hook)
	}
	all := strings.Join(append(append(spec.NspawnArgs(), spec.RunArgs()...), spec.Env...), " ")
	if strings.Contains(all, "s3cr3t") || strings.Contains(all, "AKWORK") {
		t.Fatalf("a value is on the command line: %s", all)
	}

	// While it runs: a variable is live, its warning is shown, and a
	// revoke takes it out.
	resp = r.do(t, Request{Op: "grant", Agent: "alice", Kind: "env", Value: "OTHER=token:missing"})
	if !resp.Live || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "OTHER is not set") {
		t.Fatalf("live grant %+v", resp)
	}
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "env", Value: "FORGE_TOKEN=token:forge"}); !resp.Live {
		t.Fatalf("live revoke %+v", resp)
	}
	if env, _ := os.ReadFile(filepath.Join(secrets, "env")); strings.Contains(string(env), "s3cr3t") {
		t.Fatalf("revoked, but still in the env file:\n%s", env)
	}
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "aws", Value: "work"}); !resp.Live {
		t.Fatalf("live revoke %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(secrets, "aws", "credentials")); err == nil {
		t.Fatal("revoked, but the aws credentials remain")
	}
	r.e.binds = nil
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "token", Value: "forge"}); !resp.Live || !slices.Equal(r.e.binds, []string{"-" + token}) {
		t.Fatalf("live token revoke %+v %v", resp, r.e.binds)
	}
	for _, f := range []string{"env", "gcp/deploy.json"} {
		fi, _ := os.Stat(filepath.Join(secrets, f))
		if fi.Mode().Perm() != 0o440 {
			t.Errorf("%s has mode %v", f, fi.Mode())
		}
	}
	// gh's settings and a cloud login come and go in the running box too,
	// as the box launcher's do.
	gh := filepath.Join(home, ".config", "gh")
	r.e.binds = nil
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gh", Value: "true"}); !resp.Live || !slices.Equal(r.e.binds, []string{"-" + gh}) {
		t.Fatalf("live gh revoke %+v %v", resp, r.e.binds)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "gh", Value: "true"}); !resp.Live || !slices.Equal(r.e.binds, []string{"-" + gh, "+" + gh}) {
		t.Fatalf("live gh grant %+v %v", resp, r.e.binds)
	}
	if resp := r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "gcp", Value: "deploy"}); !resp.Live {
		t.Fatalf("live gcp revoke %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(secrets, "gcp", "deploy.json")); err == nil {
		t.Fatal("revoked, but the gcp key remains")
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "gcp", Value: "deploy"}); !resp.Live {
		t.Fatalf("live gcp grant %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(secrets, "gcp", "deploy.json")); err != nil {
		t.Fatalf("granted, but the gcp key is not there: %v", err)
	}
}

// A folder granted to two agents, or one inside the other's, is warned
// about.
func TestSharedFoldersAreWarnedAbout(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	inner := filepath.Join(r.folder, "inner")
	os.Mkdir(inner, 0o755)
	resp := r.do(t, Request{Op: "new", Agent: "bob", Folder: inner})
	if !resp.OK || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "also granted to alice") {
		t.Fatalf("new %+v", resp)
	}
	other := t.TempDir()
	if resp := r.do(t, Request{Op: "grant", Agent: "bob", Kind: "bind", Value: other}); len(resp.Warnings) != 0 {
		t.Fatalf("warned about a folder no one else has: %+v", resp)
	}
}

// Nothing the root service does to an agent runs a program in a folder the
// agent can write: a hook planted in a granted repository never runs
// outside the box. The fake engine and units record every command the root service
// would run; the hooks would leave a mark if anything ran them.
func TestNoProgramRunsInAGrantedFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`}
	r.s.Units = u
	mark := filepath.Join(t.TempDir(), "hook-ran")
	hooks := filepath.Join(r.folder, ".git", "hooks")
	os.MkdirAll(hooks, 0o755)
	for _, h := range []string{"post-checkout", "pre-commit", "post-merge", "fsmonitor-watchman"} {
		os.WriteFile(filepath.Join(hooks, h), []byte("#!/bin/sh\ntouch "+mark+"\n"), 0o755)
	}
	os.WriteFile(filepath.Join(r.folder, ".git", "config"), []byte("[core]\n\tfsmonitor = "+filepath.Join(hooks, "fsmonitor-watchman")+"\n"), 0o644)
	os.WriteFile(filepath.Join(r.folder, ".envrc"), []byte("touch "+mark+"\n"), 0o644)
	for _, req := range []Request{
		{Op: "new", Agent: "alice", Folder: r.folder},
		{Op: "grant", Agent: "alice", Kind: "bind", Value: r.folder + ":ro"},
		{Op: "grant", Agent: "alice", Kind: "bind", Value: r.folder},
		{Op: "start", Agent: "alice"},
		{Op: "status"},
		{Op: "grants", Agent: "alice"},
		{Op: "stop", Agent: "alice"},
		{Op: "remove", Agent: "alice"},
	} {
		if resp := r.do(t, req); !resp.OK {
			t.Fatalf("%+v: %s", req, resp.Error)
		}
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a hook in the granted folder ran")
	}
	for _, c := range u.calls {
		if strings.HasPrefix(c, "git ") || strings.Contains(c, r.folder) {
			t.Errorf("ran %q", c)
		}
	}
}

var runsGit = regexp.MustCompile(`Command(Context)?\((\w+, )?"git"|Run\((\w+, )?"git"|"git",`)

// No program in this repository runs git at all, so none can run a
// repository's hooks or settings on the host.
func TestNoProgramRunsGit(t *testing.T) {
	root := filepath.Join("..", "..")
	scanned := 0
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "test" || d.Name() == "matrix" || d.Name() == "target") {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		scanned++
		b, _ := os.ReadFile(p)
		if runsGit.Match(b) {
			t.Errorf("%s runs git", p)
		}
		return nil
	})
	if scanned < 20 {
		t.Fatalf("only %d files scanned", scanned)
	}
}

// A link inside a granted folder is never followed: only the granted
// folders are bound.
func TestLinksInsideAGrantedFolderAreNotFollowed(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	outside := t.TempDir()
	os.Symlink(outside, filepath.Join(r.folder, "elsewhere"))
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "start", Agent: "alice"})
	for _, b := range r.e.running[name.Machine("alice")].Binds {
		if strings.HasPrefix(b.Source, outside) || strings.HasPrefix(b.Target, outside) {
			t.Fatalf("the link's target was bound: %+v", b)
		}
	}
}

// The ssh filter's folder is the owner's, bound read-only into the box,
// with SSH_AUTH_SOCK pointing at the filter's socket; ssh-key grants are
// live, because the filter reads them at each request.
func TestTheSSHFilterFolderIsBoundReadOnly(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	withHome(t, r)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "start", Agent: "alice"})
	spec := r.e.running[name.Machine("alice")]
	dir := filepath.Join(r.s.RunDir, "ssh", "alice")
	if !slices.Contains(spec.Binds, box.Bind{Source: dir, Target: boxSSH, ReadOnly: true}) {
		t.Fatalf("binds %+v", spec.Binds)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the folder: %v %v", fi, err)
	}
	if !slices.Contains(spec.Env, "SSH_AUTH_SOCK="+boxSSH+"/agent.sock") {
		t.Fatalf("env %v", spec.Env)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "ssh-key", Value: "forge"}); !resp.Live || len(resp.Warnings) != 0 {
		t.Fatalf("grant %+v", resp)
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})
	r.do(t, Request{Op: "remove", Agent: "alice"})
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("the folder outlived the agent")
	}
}

// The box's ~/.ssh holds the owner's known_hosts, only the granted keys'
// public halves, and the ssh config with only their IdentityFile lines; no
// private key. ~/.gitconfig is bound read-only. A grant or revoke rewrites
// ~/.ssh in a running box.
func TestTheBoxSSHFolderHasOnlyGrantedPublicKeys(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	home := withHome(t, r)
	r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "ssh-key", Value: "forge"})
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK || len(resp.Warnings) != 0 {
		t.Fatalf("start %+v", resp)
	}
	spec := r.e.running[name.Machine("alice")]
	dir := filepath.Join(r.s.RunDir, "boxes", "alice", "ssh")
	if !slices.Contains(spec.Binds, box.Bind{Source: dir, Target: filepath.Join(home, ".ssh"), ReadOnly: true}) ||
		!slices.Contains(spec.Binds, box.Bind{Source: filepath.Join(home, ".gitconfig"), Target: filepath.Join(home, ".gitconfig"), ReadOnly: true}) {
		t.Fatalf("binds %+v", spec.Binds)
	}
	files := func() []string {
		var out []string
		filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				rel, _ := filepath.Rel(dir, p)
				out = append(out, rel)
			}
			return nil
		})
		return out
	}
	if got := files(); !slices.Equal(got, []string{"config", "known_hosts", "work/id_ed25519-forge.pub"}) {
		t.Fatalf("files %v", got)
	}
	config, _ := os.ReadFile(filepath.Join(dir, "config"))
	if !strings.Contains(string(config), "work/id_ed25519-forge") || strings.Contains(string(config), "other") ||
		!strings.Contains(string(config), "ServerAliveInterval") {
		t.Fatalf("config:\n%s", config)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "ssh-key", Value: "other"}); !resp.Live {
		t.Fatalf("live grant %+v", resp)
	}
	if got := files(); !slices.Contains(got, "id_ed25519-other.pub") || slices.Contains(got, "id_ed25519-other") {
		t.Fatalf("after the grant: %v", got)
	}
	r.do(t, Request{Op: "revoke", Agent: "alice", Kind: "ssh-key", Value: "forge"})
	if got := files(); slices.Contains(got, "work/id_ed25519-forge.pub") {
		t.Fatalf("after the revoke: %v", got)
	}
}

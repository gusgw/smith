package cli

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"smith/internal/config"
	"smith/internal/doctor"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/units"
)

// setup prepares the machine: the group, the pinned OpenCode, the
// configuration file and the services. It is safe to repeat.
func setup(args []string, e *Env) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	hs := fs.String("homeserver", "", "the Matrix homeserver's address, such as https://matrix.example.org")
	owner := fs.String("owner", "", "your Matrix id, such as @you:example.org")
	endpoint := fs.String("endpoint", "", "the OpenAI-compatible model endpoint, ending in /v1")
	model := fs.String("model", "", "the default model's name at the endpoint, for agents made without --model")
	token := fs.String("token-file", "", "a file holding the endpoint's token, if it needs one")
	keep := fs.Bool("keep", false, "keep every answer in the existing configuration, asking nothing, as after an upgrade")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !e.Root() {
		return fail("setup changes the system and must run as root", "run sudo "+name.Command()+" setup …")
	}
	// The machine is checked before any question, so that no one answers
	// them only to learn that it cannot run boxes.
	if err := checkMachine(e); err != nil {
		return err
	}
	old := config.Read(e.Config)
	if err := setupAnswers(e, old, *keep, hs, owner, endpoint, model, token); err != nil {
		return err
	}
	if g, err := user.LookupGroup(name.Group()); err == nil && old == nil {
		// Not made by set-up, or by one that did not finish: whoever is in
		// it would have full use of the root service.
		if in := groupAccounts(g.Gid, os.Getenv("SUDO_USER")); len(in) > 0 {
			return fail(fmt.Sprintf("this machine has a group %s already, and its members would have full use of %[1]s's root service: %s",
				name.Group(), strings.Join(in, ", ")),
				fmt.Sprintf("take each account out of it, with sudo gpasswd -d ACCOUNT %s, or, for an account whose own group it is, sudo usermod -g OTHERGROUP ACCOUNT; then run setup again", name.Group()))
		}
	} else if err != nil {
		if out, err := exec.Command("groupadd", "--system", name.Group()).CombinedOutput(); err != nil {
			return fail(fmt.Sprintf("creating the group %s failed: %s", name.Group(), strings.TrimSpace(string(out))), "check that groupadd works")
		}
		fmt.Fprintf(e.Out, "Created the group %s.\n", name.Group())
	}
	bin, err := installOpenCode(e, filepath.Join(name.StateDir(), "opencode", pin.OpenCode.Version), pin.OpenCode)
	if err != nil {
		return err
	}
	if *token != "" {
		if abs, err := filepath.Abs(*token); err == nil {
			*token = abs
		}
	}
	text := fmt.Sprintf(`# Written by %[1]s setup; edit it, then run %[1]s setup again to check it.
owner = %[2]q
homeserver = %[3]q

[model]
endpoint = %[4]q
name = %[5]q
token_file = %[6]q

[opencode]
version = %[7]q
binary = %[8]q
`, name.Command(), *owner, strings.TrimRight(*hs, "/"), *endpoint, *model, *token, pin.OpenCode.Version, bin)
	// Settings set-up does not ask about are kept as they were.
	if old != nil {
		text += old.Optional()
	}
	if err := os.MkdirAll(name.ConfigDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(e.Config, []byte(text), 0o644); err != nil {
		return err
	}
	if _, err := config.Load(e.Config); err != nil {
		return fail(err.Error(), fmt.Sprintf("run sudo %s setup again with corrected values", name.Command()))
	}
	if err := installUnits(e); err != nil {
		return err
	}
	// Last, since it needs another network than the rest: if it fails, the
	// configuration and the services are up to date all the same, for the
	// agents that need no Claude Code.
	if err := keepClaudeCode(e, name.StateDir(), pin.ClaudeCode); err != nil {
		return err
	}
	who := os.Getenv("SUDO_USER")
	fmt.Fprintf(e.Out, "All checks passed. The configuration is in %s.\n", e.Config)
	if *keep {
		return nil
	}
	if who != "" && !inGroup(who) {
		fmt.Fprintf(e.Out, "Join the group %s, then log in again: sudo usermod -aG %s %s\n", name.Group(), name.Group(), who)
	}
	fmt.Fprintf(e.Out, "Then make an agent: %s new AGENT --folder PATH --account @agent:server\n", name.Command())
	return nil
}

// setupAnswers fills in each answer not given on the command line. With
// keep, it is taken from the existing configuration; otherwise it is asked
// for, and Enter keeps the existing answer, shown in brackets.
func setupAnswers(e *Env, old *config.Config, keep bool, hs, owner, endpoint, model, token *string) error {
	if keep && old == nil {
		return fail(e.Config+" does not exist, so there are no answers to keep", "run sudo "+name.Command()+" setup")
	}
	var was config.Config
	if old != nil {
		was = *old
	}
	askToken := *endpoint == "" && *token == ""
	askModel := *endpoint == "" && *model == ""
	for _, q := range []struct {
		v           *string
		prompt, was string
	}{
		{hs, "The Matrix homeserver's address (https://…)", was.Homeserver},
		{owner, "Your Matrix id (@you:server)", was.Owner},
		{endpoint, "The model endpoint (an OpenAI-compatible address ending in /v1)", was.Model.Endpoint},
	} {
		if *q.v == "" {
			*q.v = answer(e, keep, q.prompt, q.was)
		}
	}
	// Each agent names its own model; this is only the default.
	if askModel {
		prompt := "A default model for agents made without --model (leave empty for none)"
		if was.Model.Name != "" {
			prompt = "A default model for agents made without --model (none for none)"
		}
		if *model = answer(e, keep, prompt, was.Model.Name); *model == "none" {
			*model = ""
		}
	}
	if askToken {
		prompt := "A file holding the endpoint's token (leave empty if it needs none)"
		if was.Model.TokenFile != "" {
			prompt = "A file holding the endpoint's token (none if it needs none)"
		}
		if *token = answer(e, keep, prompt, was.Model.TokenFile); *token == "none" {
			*token = ""
		}
	}
	return nil
}

// answer asks one question of set-up. An empty answer keeps the existing
// one; with keep, nothing is asked.
func answer(e *Env, keep bool, prompt, was string) string {
	if keep {
		return was
	}
	if was == "" {
		return ask(e, prompt+": ")
	}
	if a := ask(e, prompt+" ["+was+"]: "); a != "" {
		return a
	}
	return was
}

// checkMachine names every problem with the machine at once, and refuses
// to go on if any stops boxes running; a warning is only shown.
func checkMachine(e *Env) error {
	check := e.Machine
	if check == nil {
		check = func() []doctor.Finding { return doctor.Machine(doctor.Local()) }
	}
	problems := doctor.Problems(check())
	for _, p := range problems {
		label := "Problem"
		if p.Warn {
			label = "Warning"
		}
		fmt.Fprintf(e.Err, "%s: %s.\n  To fix it: %s.\n", label, p.What, p.Fix)
	}
	if n := len(doctor.Blocking(problems)); n > 0 {
		return fail(fmt.Sprintf("this machine cannot run boxes yet: %d problem(s), above", n), "fix them, then run set-up again")
	}
	return nil
}

// installOpenCode downloads the pinned OpenCode, checks it, and returns the
// program's path. A copy already in place is kept.
func installOpenCode(e *Env, dir string, release pin.Release) (string, error) {
	bin := filepath.Join(dir, "opencode")
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	fmt.Fprintf(e.Out, "Downloading OpenCode %s …\n", release.Version)
	resp, err := http.Get(release.URL)
	if err != nil {
		return "", fail("downloading OpenCode failed: "+err.Error(), "check the network, then run setup again")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fail(fmt.Sprintf("downloading OpenCode failed: HTTP %d from %s", resp.StatusCode, release.URL), "try again later")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "download-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != release.SHA256 {
		return "", fail("the OpenCode download's checksum does not match the pinned one", "do not use it; report it")
	}
	if _, err := tmp.Seek(0, 0); err != nil {
		return "", err
	}
	gz, err := gzip.NewReader(tmp)
	if err != nil {
		return "", err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err != nil {
			return "", fail("the OpenCode download has no program in it", "report it")
		}
		if filepath.Base(hdr.Name) != "opencode" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		f, err := os.OpenFile(bin+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return "", err
		}
		f.Close()
		return bin, os.Rename(bin+".new", bin)
	}
}

// installUnits writes the units and starts the root service's socket.
func installUnits(e *Env) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	lib := filepath.Dir(self)
	if err := guixRoot(lib, "/var/guix/gcroots"); err != nil {
		return fail("keeping the programs from Guix's garbage collector failed: "+err.Error(), "check that /var/guix/gcroots can be written")
	}
	for f, text := range units.Files(lib) {
		if err := os.WriteFile(filepath.Join("/etc/systemd/system", f), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll("/etc/systemd/user", 0o755); err != nil {
		return err
	}
	for f, text := range units.UserFiles(lib) {
		if err := os.WriteFile(filepath.Join("/etc/systemd/user", f), []byte(text), 0o644); err != nil {
			return err
		}
	}
	// try-restart: a running root service reads a changed configuration.
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", name.RootService() + ".socket"},
		{"try-restart", name.RootService() + ".service"}} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fail(fmt.Sprintf("systemctl %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out))), "check systemctl status")
		}
	}
	return nil
}

// guixRoot keeps programs that Guix installed from its garbage collector
// while the services run them: a link to their store item among the
// collector's roots, moved to the new item by each set-up. Programs outside
// the store, or a machine without those roots, need nothing.
func guixRoot(lib, roots string) error {
	const store = "/gnu/store/"
	if !strings.HasPrefix(lib, store) {
		return nil
	}
	if fi, err := os.Stat(roots); err != nil || !fi.IsDir() {
		return nil
	}
	item, _, _ := strings.Cut(strings.TrimPrefix(lib, store), "/")
	link := filepath.Join(roots, name.Command())
	os.Remove(link + ".new")
	if err := os.Symlink(store+item, link+".new"); err != nil {
		return err
	}
	return os.Rename(link+".new", link)
}

func inGroup(username string) bool {
	u, err := user.Lookup(username)
	if err != nil {
		return false
	}
	g, err := user.LookupGroup(name.Group())
	if err != nil {
		return false
	}
	ids, _ := u.GroupIds()
	for _, id := range ids {
		if id == g.Gid {
			return true
		}
	}
	return false
}

// groupAccounts lists the accounts in a group, whether it is their own group
// or one they were added to, but for the one named.
func groupAccounts(gid, but string) []string {
	group, _ := exec.Command("getent", "group", gid).Output()
	passwd, _ := exec.Command("getent", "passwd").Output()
	return slices.DeleteFunc(inGroupOf(string(group), string(passwd)), func(a string) bool { return a == but })
}

// inGroupOf reads the accounts of a group from its line in the group
// database and from the whole of the account database, in their own forms:
// name:password:number:members, and name:password:uid:gid and more.
func inGroupOf(group, passwd string) []string {
	f := strings.Split(strings.TrimSpace(group), ":")
	if len(f) < 4 {
		return nil
	}
	var out []string
	for _, m := range strings.Split(f[3], ",") {
		if m != "" {
			out = append(out, m)
		}
	}
	for _, line := range strings.Split(passwd, "\n") {
		if a := strings.Split(line, ":"); len(a) > 3 && a[3] == f[2] {
			out = append(out, a[0])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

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
	"strconv"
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
	if *token != "" {
		if err := tokenGiven(token, old); err != nil {
			return err
		}
	}
	group := e.Group
	if group == nil {
		group = groupHere
	}
	there, in := group(name.Group())
	if there && old == nil {
		// Not made by set-up, or by one that did not finish: whoever is in
		// it would have full use of the root service.
		in = slices.DeleteFunc(in, func(a string) bool { return a == os.Getenv("SUDO_USER") })
		if len(in) > 0 {
			return fail(fmt.Sprintf("this machine has a group %s already, and its members would have full use of %[1]s's root service: %s",
				name.Group(), strings.Join(in, ", ")),
				fmt.Sprintf("take each account out of it, with sudo gpasswd -d ACCOUNT %s, or, for an account whose own group it is, sudo usermod -g OTHERGROUP ACCOUNT; then run setup again", name.Group()))
		}
	} else if !there {
		if err := e.do("create the group "+name.Group(), func() error {
			if out, err := exec.Command("groupadd", "--system", name.Group()).CombinedOutput(); err != nil {
				return fail(fmt.Sprintf("creating the group %s failed: %s", name.Group(), strings.TrimSpace(string(out))), "check that groupadd works")
			}
			fmt.Fprintf(e.Out, "Created the group %s.\n", name.Group())
			return nil
		}); err != nil {
			return err
		}
	}
	state := e.StateDir
	if state == "" {
		state = name.StateDir()
	}
	bin, err := installOpenCode(e, filepath.Join(state, "opencode", pin.OpenCode.Version), pin.OpenCode)
	if err != nil {
		return err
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
	if e.looking() {
		if err := wouldConfigure(e, text, *hs != "" && *owner != "" && *endpoint != ""); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(name.ConfigDir(), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(e.Config, []byte(text), 0o644); err != nil {
			return err
		}
		if _, err := config.Load(e.Config); err != nil {
			return correctValues(err)
		}
	}
	if err := installUnits(e); err != nil {
		return err
	}
	// Last, since it needs another network than the rest: if it fails, the
	// configuration and the services are up to date all the same, for the
	// agents that need no Claude Code.
	if err := keepClaudeCode(e, state, pin.ClaudeCode); err != nil {
		return err
	}
	if e.looking() {
		return nil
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

// tokenGiven makes the path of the file that holds the endpoint's token
// whole, and refuses one that is not there: it may be the token itself,
// typed or pasted where the file's path belongs, and would be written to the
// configuration, which every account can read. So it is not repeated. What
// an earlier set-up wrote is checked with the rest of the configuration.
func tokenGiven(token *string, old *config.Config) error {
	if old != nil && *token == old.Model.TokenFile {
		return nil
	}
	abs, err := filepath.Abs(*token)
	if err == nil {
		_, err = os.Stat(abs)
	}
	if err != nil {
		return fail("there is no file where the endpoint's token was said to be; what was given is not repeated here, in case it is the token",
			"put the token in a file that only root can read, and give the path of that file, never the token itself")
	}
	*token = abs
	return nil
}

// correctValues says that the configuration set-up wrote is not in order.
func correctValues(err error) error {
	return fail(err.Error(), fmt.Sprintf("run sudo %s setup again with corrected values", name.Command()))
}

// wouldConfigure shows the configuration that set-up would write, and
// fails if it would not be in order. Where a question that needs an answer
// has none yet, what it would write is not known.
func wouldConfigure(e *Env, text string, answered bool) error {
	if !answered {
		e.would("write your answers to " + e.Config + ", and check them")
		return nil
	}
	// What is not in order may be a secret out of its place, and is not
	// shown. OpenCode, if it is not here yet, would have been by now.
	if err := config.CheckText(e.Config, text, true); err != nil {
		return correctValues(err)
	}
	if now, err := os.ReadFile(e.Config); err == nil && string(now) == text {
		fmt.Fprintf(e.Out, "%s is as set-up would write it.\n", e.Config)
	} else {
		e.would("write this to " + e.Config)
		for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
			if key, value, ok := strings.Cut(line, " = "); ok {
				if address, err := strconv.Unquote(value); err == nil {
					line = key + " = " + strconv.Quote(config.Shown(address))
				}
			}
			fmt.Fprintln(e.Out, strings.TrimRight("    "+line, " "))
		}
	}
	return nil
}

// setupAnswers fills in each answer not given on the command line. With
// keep, it is taken from the existing configuration; otherwise it is asked
// for, and Enter keeps the existing answer, shown in brackets. A look asks
// for nothing: it says what would be asked, and takes the existing answer.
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
		if !keep && !filepath.IsAbs(was.Model.TokenFile) {
			was.Model.TokenFile = "" // no file's path, and perhaps the token itself
		}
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
	switch {
	case keep:
		return was
	case e.looking() && was != "":
		e.would("ask: " + prompt + ", and offer " + config.Shown(was) + ", which is taken here")
		return was
	case e.looking():
		e.would("ask: " + prompt)
		return ""
	case was == "":
		return ask(e, prompt+": ")
	}
	if a := ask(e, prompt+" ["+config.Shown(was)+"]: "); a != "" {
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
	if e.looking() {
		e.would(fmt.Sprintf("download OpenCode %s, check it against its checksum and put it in %s", release.Version, dir))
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
	if strings.HasPrefix(lib, guixStore) && e.looking() {
		e.would("keep the programs in " + lib + " from Guix's garbage collector")
	} else if err := guixRoot(lib, "/var/guix/gcroots"); err != nil {
		return fail("keeping the programs from Guix's garbage collector failed: "+err.Error(), "check that /var/guix/gcroots can be written")
	}
	for _, w := range []struct {
		dir   string
		files map[string]string
	}{{"/etc/systemd/system", units.Files(lib)}, {"/etc/systemd/user", units.UserFiles(lib)}} {
		if e.looking() {
			wouldWrite(e, w.dir, w.files)
			continue
		}
		if err := os.MkdirAll(w.dir, 0o755); err != nil {
			return err
		}
		for f, text := range w.files {
			if err := os.WriteFile(filepath.Join(w.dir, f), []byte(text), 0o644); err != nil {
				return err
			}
		}
	}
	// try-restart: a running root service reads a changed configuration.
	for _, x := range []struct {
		words string
		args  []string
	}{
		{"have systemd read its units again", []string{"daemon-reload"}},
		{"start the root service's socket, now and at every boot", []string{"enable", "--now", name.RootService() + ".socket"}},
		{"restart the root service if it runs, so that it reads the configuration", []string{"try-restart", name.RootService() + ".service"}},
	} {
		if err := e.do(x.words, func() error {
			if out, err := exec.Command("systemctl", x.args...).CombinedOutput(); err != nil {
				return fail(fmt.Sprintf("systemctl %s failed: %s", strings.Join(x.args, " "), strings.TrimSpace(string(out))), "check systemctl status")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// wouldWrite names the files that would be written in a folder: those that
// are not there, or are not as they would be.
func wouldWrite(e *Env, dir string, files map[string]string) {
	var differ []string
	for f, text := range files {
		if now, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(now) != text {
			differ = append(differ, f)
		}
	}
	if slices.Sort(differ); len(differ) > 0 {
		e.would(fmt.Sprintf("write in %s: %s", dir, strings.Join(differ, ", ")))
	}
}

// guixStore is where Guix keeps what it installs.
const guixStore = "/gnu/store/"

// guixRoot keeps programs that Guix installed from its garbage collector
// while the services run them: a link to their store item among the
// collector's roots, moved to the new item by each set-up. Programs outside
// the store, or a machine without those roots, need nothing.
func guixRoot(lib, roots string) error {
	if !strings.HasPrefix(lib, guixStore) {
		return nil
	}
	if fi, err := os.Stat(roots); err != nil || !fi.IsDir() {
		return nil
	}
	item, _, _ := strings.Cut(strings.TrimPrefix(lib, guixStore), "/")
	link := filepath.Join(roots, name.Command())
	os.Remove(link + ".new")
	if err := os.Symlink(guixStore+item, link+".new"); err != nil {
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

// groupHere says whether this machine has a group, and lists the accounts in
// it, whether it is their own group or one they were added to.
func groupHere(group string) (there bool, accounts []string) {
	g, err := user.LookupGroup(group)
	if err != nil {
		return false, nil
	}
	line, _ := exec.Command("getent", "group", g.Gid).Output()
	passwd, _ := exec.Command("getent", "passwd").Output()
	return true, inGroupOf(string(line), string(passwd))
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

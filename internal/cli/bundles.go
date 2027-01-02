package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"smith/internal/creds"
	grantrec "smith/internal/grants"
	"smith/internal/name"
	"smith/internal/rootd"
)

// Bundles and profiles. A bundle is a file of grant lines
// in the owner's ~/.config/NAME/bundles/WORD, in which %NAME% stands for the
// agent, with an optional make= line saying how to create a missing source.
// A profile is a file of grant lines and bundle=WORD lines,
// ~/.config/NAME/profiles/AGENT unless another is given.

var bundleWord = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func bundleDir(home string) string  { return filepath.Join(creds.Config(home), "bundles") }
func profileDir(home string) string { return filepath.Join(creds.Config(home), "profiles") }

// grantLine is one line of a bundle or profile, checked and in its one
// written form.
type grantLine struct{ grantrec.Grant }

// fileLine is one line of a bundle or profile, and its number there. An
// error names the line by its number and does not repeat it: it may hold a
// secret that its owner wrote in place of a name, or be a line of another
// file altogether.
type fileLine struct {
	text string
	n    int
}

// readGrantFile reads KIND=VALUE lines, passing over comments and blank
// lines, with %NAME% filled in and a bind's or a hide's ~/ made the owner's
// home.
func readGrantFile(path, agent, home string) (lines []fileLine, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		l = strings.ReplaceAll(l, "%NAME%", agent)
		for _, kind := range []string{"bind", "hide"} {
			if rest, ok := strings.CutPrefix(l, kind+"=~/"); ok {
				l = kind + "=" + filepath.Join(home, rest)
			}
		}
		lines = append(lines, fileLine{l, n})
	}
	return lines, sc.Err()
}

// parseGrant checks one line, as the root service will.
func parseGrant(where string, l fileLine) (grantLine, error) {
	where = fmt.Sprintf("%s, line %d", where, l.n)
	kind, value, ok := strings.Cut(l.text, "=")
	if !ok {
		return grantLine{}, fail(where+": a bad line; nothing changed", "each line is KIND=VALUE")
	}
	if kind == "admin" {
		return grantLine{}, fail(fmt.Sprintf("%s: no privileged mode may be granted; nothing changed", where), "remove the admin line")
	}
	g, err := grantrec.Parse(kind, value)
	if err != nil {
		return grantLine{}, fail(fmt.Sprintf("%s: a bad line: %v; nothing changed", where, err), "see "+name.Command()+" help")
	}
	return grantLine{g}, nil
}

// bundle reads a bundle's lines and its make= advice.
func bundle(word, agent, home string) ([]grantLine, string, error) {
	if !bundleWord.MatchString(word) {
		return nil, "", fail("a bundle's name is lower-case letters, digits and '-': "+word, "")
	}
	path := filepath.Join(bundleDir(home), word)
	raw, err := readGrantFile(path, agent, home)
	if err != nil {
		return nil, "", fail("no bundle called "+word+" in "+bundleDir(home), "see "+name.Command()+" bundles")
	}
	var lines []grantLine
	var how string
	for _, l := range raw {
		if m, ok := strings.CutPrefix(l.text, "make="); ok {
			how = m
			continue
		}
		g, err := parseGrant("bundle "+word, l)
		if err != nil {
			return nil, "", err
		}
		lines = append(lines, g)
	}
	if len(lines) == 0 {
		return nil, "", fail("bundle "+word+" has no grant lines; nothing changed", "")
	}
	return lines, how, nil
}

// missingSources prints what each line lacks, and counts the lines that
// cannot be granted: a missing ssh key, or a locked one, is a note only,
// since it can be added later, and so, as in the box launcher, is perf that
// this kernel refuses and a display this session lacks.
func missingSources(lines []grantLine, e *Env) (int, error) {
	env, err := ownerEnv()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, l := range lines {
		s := creds.Check(l.Kind, l.Value, env)
		switch {
		case s.State == creds.OK:
		case l.Kind == "ssh-key" || l.Kind == "perf" || l.Kind == "wayland":
			fmt.Fprintf(e.Out, "  note: %s: %s\n", l, s.Detail)
		default:
			fmt.Fprintf(e.Out, "  MISSING %s: %s\n", l, s.Detail)
			n++
		}
	}
	return n, nil
}

// grantAll grants every line, in order, as one change: if the root service
// refuses a line, the lines granted before it are taken back.
func grantAll(agent string, lines []grantLine, e *Env) error {
	var done []grantLine
	for _, l := range lines {
		resp, err := call(e, rootd.Request{Op: "grant", Agent: agent, Kind: l.Kind, Value: l.Value})
		if err != nil {
			what := l.String()
			if grantrec.Secret(l.Kind, l.Value) {
				what = "a line of the kind " + l.Kind
			}
			if e.looking() {
				return fail(fmt.Sprintf("granting %s: %v; the lines granted before it would be taken back", what, err), "")
			}
			for _, d := range slices.Backward(done) {
				call(e, rootd.Request{Op: "revoke", Agent: agent, Kind: d.Kind, Value: d.Value})
			}
			return fail(fmt.Sprintf("granting %s: %v; the lines granted before it were taken back", what, err), "")
		}
		switch {
		case !resp.Changed:
			fmt.Fprintf(e.Out, "  already had %s\n", l)
		case e.looking():
			e.changedBy("+", l)
		case resp.Live:
			done = append(done, l)
			fmt.Fprintf(e.Out, "  granted %s, now\n", l)
		default:
			done = append(done, l)
			fmt.Fprintf(e.Out, "  granted %s, from its next start\n", l)
		}
	}
	return nil
}

// grantBundle grants or revokes a bundle's lines: grant AGENT bundle WORD.
func grantBundle(op, agent, word string, e *Env) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	lines, makeIt, err := bundle(word, agent, home)
	if err != nil {
		return err
	}
	if op == "revoke" {
		for _, l := range lines {
			resp, err := call(e, rootd.Request{Op: "revoke", Agent: agent, Kind: l.Kind, Value: l.Value})
			if err != nil {
				return err
			}
			if resp.Changed && e.looking() {
				e.changedBy("-", l)
			} else if resp.Changed {
				fmt.Fprintf(e.Out, "  revoked %s\n", l)
			}
		}
		return nil
	}
	n, err := missingSources(lines, e)
	if err != nil {
		return err
	}
	if n > 0 {
		return fail(fmt.Sprintf("bundle %s: %d source(s) not on this machine (MISSING above); nothing granted", word, n), makeIt)
	}
	return grantAll(agent, lines, e)
}

// bundles lists the owner's bundles, with each one's first comment.
func bundles(e *Env) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	entries, _ := os.ReadDir(bundleDir(home))
	found := false
	for _, d := range entries {
		if d.IsDir() || !bundleWord.MatchString(d.Name()) {
			continue
		}
		found = true
		about := ""
		if f, err := os.Open(filepath.Join(bundleDir(home), d.Name())); err == nil {
			sc := bufio.NewScanner(f)
			if sc.Scan() {
				if c, ok := strings.CutPrefix(sc.Text(), "#"); ok {
					about = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(c), d.Name()+":"))
				}
			}
			f.Close()
		}
		fmt.Fprintf(e.Out, "%-16s %s\n", d.Name(), about)
	}
	if !found {
		fmt.Fprintf(e.Out, "No bundles in %s.\n", bundleDir(home))
	}
	return nil
}

// heldBundles names the owner's bundles of which the agent holds every line.
func heldBundles(agent string, held []string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	entries, _ := os.ReadDir(bundleDir(home))
	var out []string
	for _, d := range entries {
		lines, _, err := bundle(d.Name(), agent, home)
		if err != nil {
			continue
		}
		all := true
		for _, l := range lines {
			all = all && slices.Contains(held, l.String())
		}
		if all {
			out = append(out, d.Name())
		}
	}
	return out
}

// profile installs a profile: profile AGENT [FILE] [--replace].
func profile(args []string, e *Env) error {
	var agent, file string
	replace := false
	for _, a := range args {
		switch {
		case a == "--replace":
			replace = true
		case strings.HasPrefix(a, "-"):
			return fail("unknown option "+a, "run "+name.Command()+" profile AGENT [FILE] [--replace]")
		case agent == "":
			agent = a
		case file == "":
			file = a
		default:
			return fail("too many arguments", "run "+name.Command()+" profile AGENT [FILE] [--replace]")
		}
	}
	if agent == "" {
		return fail("missing the agent's name", "run "+name.Command()+" profile AGENT [FILE] [--replace]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if file == "" {
		file = filepath.Join(profileDir(home), agent)
	}
	raw, err := readGrantFile(file, agent, home)
	if err != nil {
		return fail("cannot read the profile "+file, "write one, one grant a line, or give its path")
	}
	// 1. Every line checked before anything changes.
	var lines []grantLine
	for _, l := range raw {
		if word, ok := strings.CutPrefix(l.text, "bundle="); ok {
			b, _, err := bundle(word, agent, home)
			if err != nil {
				return err
			}
			lines = append(lines, b...)
			continue
		}
		g, err := parseGrant("profile "+file, l)
		if err != nil {
			return err
		}
		lines = append(lines, g)
	}
	// 2. Every source here.
	n, err := missingSources(lines, e)
	if err != nil {
		return err
	}
	if n > 0 {
		return fail(fmt.Sprintf("profile %s: %d source(s) not on this machine (MISSING above); nothing changed", file, n), "")
	}
	// 3. The agent's own folder and rooms, which the replace option keeps,
	// as it keeps the grant that lets a Claude Code agent keep its login:
	// these are what making the agent gave it.
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	folder := ""
	for _, a := range st.Agents {
		if a.Name == agent {
			folder = a.Folder
		}
	}
	if folder == "" {
		return fail("there is no agent called "+agent, "make it first with "+name.Command()+" new")
	}
	// 4. Grant, then, with --replace, revoke what the profile leaves out.
	if err := grantAll(agent, lines, e); err != nil {
		return err
	}
	if replace {
		resp, err := call(e, rootd.Request{Op: "grants", Agent: agent})
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for _, l := range lines {
			want[l.String()] = true
		}
		for _, g := range resp.Grants {
			kind, value, _ := strings.Cut(g, "=")
			own := kind == "room" || kind == "shared-room" || kind == "claude-login" || (kind == "bind" && strings.TrimSuffix(value, ":ro") == folder)
			if want[g] || own {
				continue
			}
			if _, err := call(e, rootd.Request{Op: "revoke", Agent: agent, Kind: kind, Value: value}); err != nil {
				return err
			}
			if e.looking() {
				e.changedBy("-", grantLine{grantrec.Grant{Kind: kind, Value: value}})
			} else {
				fmt.Fprintf(e.Out, "  revoked %s\n", g)
			}
		}
	}
	if e.looking() {
		return nil
	}
	fmt.Fprintf(e.Out, "Profile installed for %s from %s.\n", agent, file)
	return credsAgent(agent, e)
}

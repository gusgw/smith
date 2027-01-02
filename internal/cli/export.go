package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/archive"
	"smith/internal/config"
	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/units"
	"smith/internal/version"
)

// An agent moves to another machine in two steps. The export
// command stops the agent, writes it and its project into one archive, and
// then has the root service mark it as moved, so that it is not started
// here again; the import command, on the other machine, makes it from the
// archive. Both do their reading and writing here, as the owner: an agent's
// folder is the owner's, so nothing is read with more than the owner's
// rights, and the root service is not held up while a large project is
// copied.

// agentDir is an agent's record, in which the parts that are the owner's
// lie: OpenCode's data, the terminal's preferences, the inbox and the
// outbox.
func (e *Env) agentDir(agent string) string {
	if e.AgentDir != nil {
		return e.AgentDir(agent)
	}
	return units.AgentDir(agent)
}

var sizeRe = regexp.MustCompile(`^([0-9]+)([KMGT]?)$`)

// parseSize reads a size such as 500M or 2G, in units of 1024, or 0 or
// none for no limit.
func parseSize(s string) (int64, error) {
	if s == "none" {
		return 0, nil
	}
	m := sizeRe.FindStringSubmatch(strings.ToUpper(s))
	if m == nil {
		return 0, fmt.Errorf("%q is not a size such as 500M or 2G, or none", s)
	}
	shift := map[string]uint{"": 0, "K": 10, "M": 20, "G": 30, "T": 40}[m[2]]
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > 1<<62>>shift {
		return 0, fmt.Errorf("%q is not a size such as 500M or 2G, or none", s)
	}
	return n << shift, nil
}

// sizeText is a size in words a person reads at a glance.
func sizeText(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d bytes", n)
	case n < 1000*1000:
		return fmt.Sprintf("%d kB", (n+500)/1000)
	case n < 1000*1000*1000:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}

// progressEvery is how often a long export or import says how far it is.
var progressEvery = 10 * time.Second

// progress returns what a long copy is told of each piece: it says, now
// and then, how much has been read or written, so that a large project is
// not copied in silence.
func progress(e *Env, done string) func(int64) {
	var total int64
	last := time.Now()
	return func(n int64) {
		total += n
		if time.Since(last) >= progressEvery {
			last = time.Now()
			fmt.Fprintf(e.Out, "  … %s %s so far\n", sizeText(total), done)
		}
	}
}

// counted is a number of things, in words: 1 file, 2 files.
func counted(n int64, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// filesText is a number of files, in words.
func filesText(n int64) string { return counted(n, "file") }

// flagsAnywhere parses a command's words with its options before, between
// or after them, and returns the words that are not options.
func flagsAnywhere(fs *flag.FlagSet, args []string) ([]string, error) {
	var words []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if args = fs.Args(); len(args) == 0 {
			return words, nil
		}
		words, args = append(words, args[0]), args[1:]
	}
}

// exportAgent is the export command: the agent, stopped, and its project,
// in one file that only the owner can read, and the agent marked as moved.
func exportAgent(args []string, e *Env) error {
	usage := "run " + name.Command() + " export AGENT FILE, or " + name.Command() + " export AGENT --undo"
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	undo := fs.Bool("undo", false, "keep the agent here after all: take away the mark that an export left")
	// Unless the owner says otherwise, a file of the project over 1 GB is
	// left out, and listed.
	limit := fs.String("max-file", "1G", "leave out files of the project larger than this, such as 500M or 2G; none leaves out none")
	words, err := flagsAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(words) == 0 {
		return fail("missing the agent's name", usage)
	}
	agent := words[0]
	if *undo {
		if len(words) != 1 {
			return fail("--undo takes the agent's name and nothing else", usage)
		}
		return undoExport(agent, e)
	}
	if len(words) != 2 {
		return fail("give the agent's name and the file to write", usage)
	}
	if e.Root() {
		return fail("export an agent as its owner, not as root", "run "+name.Command()+" export "+agent+" FILE without sudo")
	}
	maxFile, err := parseSize(*limit)
	if err != nil {
		return fail(err.Error(), "give --max-file a size, or none")
	}
	file, err := filepath.Abs(words[1])
	if err != nil {
		return err
	}
	cfg, err := loadConfig(e)
	if err != nil {
		return err
	}
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	found, was := false, rootd.AgentStatus{}
	for _, a := range st.Agents {
		if a.Name == agent {
			found, was = true, a
		}
	}
	if !found {
		return fail("there is no agent called "+agent, "see "+name.Command()+" status")
	}

	// The file is made before the agent is stopped, so that a path that
	// cannot be written stops nothing.
	if _, err := os.Lstat(file); err == nil {
		return fail(file+" is already there, and an export writes over nothing", "give another name, or move that file away")
	}
	// The root service says first whether the agent can be exported at
	// all, and only then that it runs: so the agent is stopped only for an
	// export that can be made.
	ask := rootd.Request{Op: "export", Kind: "begin", Agent: agent, Move: &rootd.Move{File: file}}
	if e.looking() {
		return wouldExport(e, cfg, file, was, ask, maxFile)
	}
	part := file + ".part"
	os.Remove(part) // what an export that was cut short left
	out, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return cannotWrite(err)
	}
	kept := false
	defer func() {
		out.Close()
		if !kept {
			os.Remove(part)
		}
	}()

	// A failure from here on leaves the agent as it is on this machine,
	// and not marked; if the export stopped it, that is said.
	stopped := false
	unmarked := func(err error) error {
		what, fix := err.Error(), ""
		var f *Fail
		if errors.As(err, &f) {
			what, fix = f.What, f.Fix
		}
		what += ". Nothing of the archive is kept, and " + agent
		if was.Moved != nil {
			what += " is still marked as moved by its earlier export."
		} else {
			what += " is not marked as moved."
		}
		if stopped && !strings.Contains(what, "was started") {
			if fix != "" {
				fix += "; and "
			}
			fix += "start " + agent + " again, which the export stopped, unless you export it again now: " + name.Command() + " start " + agent
		}
		return fail(what, fix)
	}
	begin, err := call(e, ask)
	if err != nil && runsNow(err) {
		if err := simple("stop", []string{agent}, e); err != nil {
			return err
		}
		stopped = true
		begin, err = call(e, ask)
	}
	if err != nil {
		return unmarked(err)
	}
	ex := begin.Export
	if ex == nil {
		return unmarked(errors.New("the root service gave nothing to export"))
	}

	// The people in each room travel as the owner accepted them, so that the
	// new machine's key holder accepts nobody else.
	said, err := askKeyHolder(e, agent, []string{"rooms"}, "")
	if err != nil {
		return unmarked(fail("reading the state of the agent's rooms: "+err.Error(), ""))
	}
	rooms := map[string]json.RawMessage{}
	states, _ := said["rooms"].(map[string]any)
	for room, state := range states {
		if rooms[room], err = json.Marshal(state); err != nil {
			return unmarked(err)
		}
	}

	fmt.Fprintf(e.Out, "Writing %s …\n", file)
	sum := sha256.New()
	a, err := archiveOf(e, cfg, ex, rooms, maxFile, io.MultiWriter(out, sum))
	if err != nil {
		return unmarked(err)
	}
	if err := writeParts(a, e, ex, out, maxFile); err != nil {
		return unmarked(fail("writing the archive: "+err.Error(), "make room, or choose another place for the file"))
	}
	if err := a.Close(); err != nil {
		return unmarked(fail("writing the archive: "+err.Error(), "make room, or choose another place for the file"))
	}
	seal, err := sealOf(e, agent, a.Sum())
	if err != nil {
		return unmarked(fail("the agent's key holder could not seal the archive: "+err.Error(), ""))
	}
	if err = a.Seal(seal); err == nil {
		err = out.Sync()
	}
	if err == nil {
		err = out.Close()
	}
	if err != nil {
		return unmarked(fail("writing the archive: "+err.Error(), "make room, or choose another place for the file"))
	}
	if err := os.Rename(part, file); err != nil {
		return unmarked(err)
	}
	kept = true
	syncDir(filepath.Dir(file))
	digest := hex.EncodeToString(sum.Sum(nil))

	// Only now, with the archive whole and on the disk, is the agent
	// marked: until then it can be started here as before.
	if _, err := call(e, rootd.Request{Op: "export", Kind: "finish", Agent: agent,
		Move: &rootd.Move{File: file, Sum: digest, Pass: ex.Pass}}); err != nil {
		os.Remove(file)
		kept = false
		return unmarked(err)
	}
	exported(e, agent, file, a.End(), ex, maxFile)
	return nil
}

// cannotWrite says that there is no writing an archive where it was to go.
func cannotWrite(err error) error {
	return fail("the archive cannot be written: "+err.Error(), "give a file in a folder that is yours and that is there")
}

// runsNow reports whether an export was refused because the agent runs.
func runsNow(err error) bool { return strings.Contains(err.Error(), "is running; stop it first") }

// archiveOf begins an agent's archive on w, with its manifest.
func archiveOf(e *Env, cfg *config.Config, ex *rootd.Export, rooms map[string]json.RawMessage, maxFile int64, w io.Writer) (*archive.Writer, error) {
	host, _ := os.Hostname()
	m := archive.Manifest{MadeBy: version.Version, MadeAt: time.Now().UTC().Truncate(time.Second), Host: host, Kind: archive.KindOpenCode,
		Parts:    []string{archive.PartBridge, archive.PartOpenCode, archive.PartTerminal, archive.PartInbox, archive.PartOutbox, archive.PartProject},
		Grants:   ex.Grants,
		Rooms:    rooms,
		OpenCode: cfg.OpenCode.Version, MaxFile: maxFile,
		Agent: archive.Agent{Name: ex.Agent.Name, Folder: ex.Agent.Folder, Home: ex.Home, Account: ex.Agent.Account, Owner: ex.Owner,
			Homeserver: config.Shown(cfg.Homeserver), Model: ex.Model, ModelToken: ex.Agent.ModelToken, StartsAtBoot: ex.StartsAtBoot}}
	if p := ex.Agent.Pin; p != nil {
		m.Agent.Pin = &archive.Pin{Service: p.Service, Hosts: p.Hosts, Precision: p.Precision}
	}
	a, err := archive.NewWriter(w, m)
	if err != nil {
		return nil, err
	}
	a.Progress = progress(e, "read")
	// The secrets granted to the agent are looked for in what is written,
	// so that one written into the project or the conversation is named.
	if home, err := os.UserHomeDir(); err == nil {
		for _, s := range rootd.GrantedSecrets(home, ex.Grants) {
			a.Secrets = append(a.Secrets, archive.Secret{Name: s.Name, Value: s.Value})
		}
	}
	return a, nil
}

// askKeyHolder runs a key holder command that answers in one line, and
// returns what the line says.
func askKeyHolder(e *Env, agent string, args []string, input string) (map[string]any, error) {
	var said map[string]any
	var logged []string
	code, err := keyholder(e, agent, args, input, func(m map[string]any) string {
		if l, ok := m["log"].(string); ok {
			logged = append(logged, l)
		} else {
			said = m
		}
		return ""
	})
	if err != nil {
		return nil, err
	}
	if code != 0 || said == nil {
		if len(logged) == 0 {
			logged = []string{"the key holder did not say why"}
		}
		return nil, errors.New(strings.Join(logged, "; "))
	}
	return said, nil
}

// sealOf is the seal that an agent's key holder gives an archive, named by
// its digest: a digest keyed with the agent's private identity, which the
// key holder of the agent on another machine has too, once the identity is
// recovered there, and nobody else has.
func sealOf(e *Env, agent, digest string) (string, error) {
	said, err := askKeyHolder(e, agent, []string{"seal", digest}, "")
	if err != nil {
		return "", err
	}
	seal, _ := said["seal"].(string)
	if seal == "" {
		return "", errors.New("the key holder gave no seal")
	}
	return seal, nil
}

// syncDir writes a folder's list of names to the disk, so that a file just
// renamed into it is still there after a power cut.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// writeParts writes an agent's parts into its archive: the bridge's
// record, as the root service gave it; OpenCode's database, the terminal's
// preferences, the inbox and the outbox, from the agent's record; and the
// project. A path hidden from the agent is left out, since what is hidden
// from it is usually a secret, and an archive holds none.
func writeParts(a *archive.Writer, e *Env, ex *rootd.Export, out *os.File, maxFile int64) error {
	now := time.Now()
	for file, content := range map[string][]byte{archive.BridgeState: ex.BridgeState, archive.BridgeRequests: ex.BridgeRequests} {
		if content == nil {
			continue
		}
		if err := a.Bytes(archive.PartBridge+"/"+file, content, now); err != nil {
			return err
		}
	}
	// The archive itself is in no part of it, wherever it is written. In a
	// look there is none.
	var self unix.Stat_t
	skip := &self
	if out == nil || unix.Fstat(int(out.Fd()), &self) != nil {
		skip = nil
	}
	record := e.agentDir(ex.Agent.Name)
	for _, file := range archive.Database {
		if err := a.File(archive.PartOpenCode+"/"+file, filepath.Join(record, "opencode"), "data/opencode/"+file); err != nil {
			return err
		}
	}
	if err := a.File(archive.PartTerminal+"/"+archive.Preferences, filepath.Join(record, "terminal"), archive.Preferences); err != nil {
		return err
	}
	if err := a.Tree(archive.PartInbox, filepath.Join(record, "inbox"), archive.Tree{Flat: true, Skip: skip}); err != nil {
		return err
	}
	if err := a.Tree(archive.PartOutbox, filepath.Join(record, "outbox"), archive.Tree{MaxFile: maxFile, Skip: skip}); err != nil {
		return err
	}
	var hidden []string
	for _, g := range ex.Grants {
		if path, ok := strings.CutPrefix(g, "hide="); ok {
			if rel, err := filepath.Rel(ex.Agent.Folder, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
				hidden = append(hidden, rel)
			}
		}
	}
	leave := func(rel string) string {
		switch {
		case slices.Contains(hidden, rel):
			return archive.WhyHidden
		case slices.Contains(ex.Covered, rel):
			return archive.WhyCovered
		}
		return ""
	}
	return a.Tree(archive.PartProject, ex.Real, archive.Tree{MaxFile: maxFile, Skip: skip, Leave: leave, Project: ex.Agent.Folder})
}

// notesShown is how many paths a command lists of those an archive left
// out; the archive's own end lists them all.
const notesShown = 20

// showNotes lists what an archive left out, or what is worth knowing of
// what it holds, each name with its control characters spelt out.
func showNotes(e *Env, heading string, notes []archive.Note, more int, file string) {
	if len(notes) == 0 {
		return
	}
	fmt.Fprintln(e.Out, heading)
	for i, n := range notes {
		if i == notesShown {
			break
		}
		where := n.Path
		if n.Part != archive.PartProject {
			where = n.Part + "/" + n.Path
		}
		size := ""
		if n.Size > 0 {
			size = " (" + sizeText(n.Size) + ")"
		}
		fmt.Fprintf(e.Out, "  %s: %s%s\n", archive.Shown(where), archive.Shown(n.Why), size)
	}
	if rest := len(notes) - notesShown + more; rest > 0 && file == "" {
		fmt.Fprintf(e.Out, "  and %d more\n", rest)
	} else if rest > 0 {
		fmt.Fprintf(e.Out, "  and %d more; tar -xzOf %s %s lists them\n", rest, file, archive.EndName)
	}
}

// exported says what an export did, and what comes next.
func exported(e *Env, agent, file string, end archive.End, ex *rootd.Export, maxFile int64) {
	c := name.Command()
	size := int64(0)
	if fi, err := os.Stat(file); err == nil {
		size = fi.Size()
	}
	archiveHolds(e, agent, file, end, ex, maxFile)
	fmt.Fprintf(e.Out, "\n%s is exported to %s (%s), which only you can read.\n", agent, file, sizeText(size))
	fmt.Fprintln(e.Out, "The export puts no key, token or password of the agent's in the archive. The archive does hold the agent's conversation and "+
		"its project as they are, with whatever is written in them: keep it as you would those. The agent's key holder has sealed it, and an import "+
		"refuses it if anything in it has been changed.")
	fmt.Fprintf(e.Out, "%s is marked as moved, and cannot be started here.\n", agent)
	fmt.Fprintf(e.Out, "On the other machine, run %s import FILE. It asks for the password of %s and for its recovery key.\n", c, ex.Agent.Account)
	fmt.Fprintf(e.Out, "Once the agent answers there, remove it here: %s remove %s. To keep it here after all: %s export %s --undo.\n", c, agent, c, agent)
}

// archiveHolds says what an archive holds, what was left out of it, and
// which of the secrets granted to the agent are written in it. In a look
// there is no file.
func archiveHolds(e *Env, agent, file string, end archive.End, ex *rootd.Export, maxFile int64) {
	c := name.Command()
	project := end.Parts[archive.PartProject]
	fmt.Fprintf(e.Out, "  its project, %s: %s, %s\n", ex.Agent.Folder, filesText(project.Files), sizeText(project.Bytes))
	if db := end.Parts[archive.PartOpenCode]; db.Files > 0 {
		fmt.Fprintf(e.Out, "  its conversation, as OpenCode keeps it: %s\n", sizeText(db.Bytes))
	} else {
		fmt.Fprintln(e.Out, "  no conversation: OpenCode has kept none for it yet")
	}
	fmt.Fprintf(e.Out, "  its record: its model, its grants, of which it has %d, and what it has asked you\n", len(ex.Grants))
	heading := "Left out of the archive:"
	if maxFile > 0 {
		heading = fmt.Sprintf("Left out of the archive (the limit for one file is %s; --max-file changes it):", sizeText(maxFile))
	}
	showNotes(e, heading, end.LeftOut, end.More, file)
	var secrets, notes []archive.Note
	for _, n := range end.Notes {
		if strings.HasPrefix(n.Why, archive.NoteSecret) {
			secrets = append(secrets, n)
		} else {
			notes = append(notes, n)
		}
	}
	showNotes(e, "Worth knowing:", notes, end.MoreNotes, file)
	if len(secrets) > 0 {
		showNotes(e, fmt.Sprintf("Secrets that you granted %s are written in these files, and so are in the archive:", agent), secrets, 0, file)
		if file == "" {
			fmt.Fprintf(e.Out, "  Whoever reads the archive would read them. To have an archive without them, first change each secret, or take it out of its file, "+
				"or hide the file from the agent (%s grant %s hide PATH).\n", c, agent)
			return
		}
		fmt.Fprintf(e.Out, "  Whoever reads the archive reads them. Either keep it as you would the secrets; or, to have an archive without them, keep %s here "+
			"(%s export %s --undo), then change each secret, or take it out of its file, or hide the file from the agent (%s grant %s hide PATH), and export again.\n",
			agent, c, agent, c, agent)
	}
}

// undoExport takes the mark of a moved agent away, so that it can be
// started here again.
func undoExport(agent string, e *Env) error {
	resp, err := call(e, rootd.Request{Op: "export", Kind: "undo", Agent: agent})
	if err != nil {
		return err
	}
	c := name.Command()
	if !resp.Changed {
		fmt.Fprintf(e.Out, "%s is not marked as moved; nothing changed.\n", agent)
		return nil
	}
	if e.looking() {
		return nil
	}
	fmt.Fprintf(e.Out, "%s is no longer marked as moved. Start it with %s start %s.\n", agent, c, agent)
	fmt.Fprintf(e.Out, "Do not import its archive now: an import signs out every other copy of the agent, this one among them, "+
		"and would not have what the agent does here from now on. If it was imported already, the key holder here stops, saying that "+
		"its device was signed out; remove the agent on one machine or the other.\n")
	return nil
}

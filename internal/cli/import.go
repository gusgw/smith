package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"smith/internal/archive"
	"smith/internal/config"
	"smith/internal/creds"
	grantrec "smith/internal/grants"
	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/rootd"
	"smith/internal/signing"
)

// The import command makes an agent on this machine from the archive that
// an export wrote on another (export.go says how the two
// divide the work).
//
// An archive may have lain for days where an agent could write. What is
// changed in it cannot all be seen: OpenCode's database, for one, holds
// more than the conversation, and all of it takes effect. So the agent's
// key holder seals the archive with the agent's identity, and this
// command, once the owner has recovered that identity here, has the new
// key holder try the seal before it unpacks anything. An archive that has
// been changed is refused, and what had been made for it is removed.
//
// Until then the command believes nothing in the file. It reads it through
// once, writing nothing, and refuses whatever an export would not have
// written. It shows the owner what the archive says of the agent, its
// owner, its model, its grants and its rooms, and asks, before anything is
// made or granted. The agent obeys the Matrix id that this installation or
// this command line names, never one that only the archive names. The
// project is unpacked as the owner, into the folder the owner chose and
// nowhere else; the root service is given only the few values that it
// checks as if they had been typed. The file is read a second time to
// unpack it, and must then be, byte for byte, the file that was sealed.

// imported is what an import has settled before it makes anything.
type imported struct {
	file   string
	sum    string
	c      *archive.Contents
	agent  string
	folder string
	owner  string // if not the installation's
	model  string
	token  string
	// tokenGiven is set if token was given on the command line.
	tokenGiven bool
	grants     []importedGrant
	// resumed says that an earlier import of the same archive was cut
	// short, and is taken up again.
	resumed bool
	// password is the agent's Matrix password, kept until the other
	// devices of its account are signed out; proven says that the
	// homeserver has taken it.
	password string
	proven   bool
}

// importedGrant is one grant of an archive, as it will stand here.
type importedGrant struct {
	line string // KIND=VALUE
	was  string // as the archive had it, if a path in it was changed
	// state says whether it can be given on this machine.
	state creds.State
	own   bool // the agent's own folder
}

// matrixAccount is a Matrix id as a homeserver reports an agent's account.
var matrixAccount = regexp.MustCompile(`^@[a-z0-9._=/+-]+:[A-Za-z0-9.-]+(:[0-9]+)?$`)

// maxShownGrants is the most grants an import shows; the root service
// takes no more.
const maxShownGrants = 500

// shows reports whether a grant from an archive is text of which every
// character shows. A grant that an owner types is such text; one with a
// character that moves the cursor, or that cannot be seen at all, would
// not be what its owner was shown when asked.
func shows(line string) bool {
	return utf8.ValidString(line) && !strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsGraphic(r) })
}

// relocate moves a grant's path to where it lies on this machine: what was
// in the agent's old folder is in its new one, and what was in the old
// owner's home is in this owner's. Other paths, and grants that name no
// path, stay as they are.
func relocate(line, oldFolder, newFolder, oldHome, newHome string) string {
	kind, value, _ := strings.Cut(line, "=")
	if kind != "bind" && kind != "hide" {
		return line
	}
	path, mode := value, ""
	if kind == "bind" {
		if p, ok := strings.CutSuffix(value, ":ro"); ok {
			path, mode = p, ":ro"
		}
	}
	return kind + "=" + movedPath(path, oldFolder, newFolder, oldHome, newHome) + mode
}

// movedPath is where a whole path of the old machine lies on this one, by
// the same rule.
func movedPath(path, oldFolder, newFolder, oldHome, newHome string) string {
	if !filepath.IsAbs(path) {
		return path
	}
	for _, m := range [][2]string{{oldFolder, newFolder}, {oldHome, newHome}} {
		from, to := m[0], m[1]
		if from == "" || to == "" || !filepath.IsAbs(from) {
			continue
		}
		if rel, err := filepath.Rel(from, path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return filepath.Join(to, rel)
		}
	}
	return path
}

// versionOlder reports whether one release is older than another, for
// releases written as numbers with dots between; anything else is not.
func versionOlder(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(x), len(y)) {
		m, err1 := strconv.Atoi(x[i])
		n, err2 := strconv.Atoi(y[i])
		if err1 != nil || err2 != nil {
			return false
		}
		if m != n {
			return m < n
		}
	}
	return len(x) < len(y)
}

// readArchive reads an archive through, writing nothing, and returns what
// it holds and the file's SHA-256.
func readArchive(path string) (*archive.Contents, string, error) {
	c := name.Command()
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", fail("the archive cannot be read: "+err.Error(), "give the file that "+c+" export wrote")
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, "", fail(path+" is not a plain file", "give the file that "+c+" export wrote")
	}
	sum := sha256.New()
	contents, err := archive.Inspect(io.TeeReader(f, sum))
	if err != nil {
		return nil, "", refusal(path, err)
	}
	return contents, hex.EncodeToString(sum.Sum(nil)), nil
}

// refusal says why an archive is not taken, and what to do.
func refusal(path string, err error) error {
	c := name.Command()
	if !errors.Is(err, archive.ErrRefused) {
		return fail("reading "+path+": "+err.Error(), "")
	}
	why := strings.TrimPrefix(err.Error(), archive.ErrRefused.Error()+": ")
	fix := "copy the file again from the machine it was written on, or export the agent again there: " + c + " export AGENT FILE"
	if strings.Contains(why, "later release") || strings.Contains(why, "this release does not know") {
		fix = "upgrade " + c + " on this machine to the release that wrote the archive, or a later one, then import it again"
	}
	return fail(path+" is not imported: "+why, fix)
}

// importAgent is the import command.
func importAgent(args []string, e *Env) error {
	c := name.Command()
	usage := "run " + c + " import FILE [--folder PATH]"
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	folderFlag := fs.String("folder", "", "where the agent's project goes on this machine; asked for if not given")
	ownerFlag := fs.String("owner", "", "the Matrix id the agent obeys, if it is not this installation's owner")
	modelFlag := fs.String("model", "", "another model than the archive names")
	tokenFlag := fs.String("model-token", "", "another model token than the archive names: a file of that name in "+name.ConfigDir()+"/tokens, or \"\" for the installation's own")
	words, err := flagsAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(words) != 1 {
		return fail("give the archive to import", usage)
	}
	if e.Root() {
		return fail("import an agent as its owner, not as root: the agent runs as whoever imports it", "run "+c+" import FILE without sudo")
	}
	tokenSet := false
	fs.Visit(func(f *flag.Flag) { tokenSet = tokenSet || f.Name == "model-token" })
	cfg, err := loadConfig(e)
	if err != nil {
		return err
	}
	file, err := filepath.Abs(words[0])
	if err != nil {
		return err
	}

	fmt.Fprintf(e.Out, "Reading %s …\n", file)
	contents, sum, err := readArchive(file)
	if err != nil {
		return err
	}
	m := contents.Manifest
	if p := rootd.NameProblem(m.Agent.Name); p != "" {
		return fail(file+" is not imported: it names its agent "+archive.Shown(m.Agent.Name)+", which is no agent's name", "export the agent again")
	}
	in := &imported{file: file, sum: sum, c: contents, agent: m.Agent.Name}
	fmt.Fprintf(e.Out, "It is an archive of the agent %s, made on %s by %s %s%s.\n", in.agent, m.MadeAt.Local().Format("2 January 2006 at 15:04"),
		c, archive.Shown(m.MadeBy), onHost(m.Host))

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := in.settle(e, cfg, home, *folderFlag, *ownerFlag, *modelFlag, *tokenFlag, tokenSet); err != nil {
		return err
	}
	if err := in.confirm(e, cfg); err != nil {
		return err
	}
	again := func(err error) error {
		fix := "put that right, then run the same import again: it goes on from where it stopped"
		var f *Fail
		if errors.As(err, &f) {
			if f.Fix != "" {
				fix = f.Fix + "; then run the same import again, which goes on from where it stopped"
			}
			return fail(f.What, fix)
		}
		return fail(err.Error(), fix)
	}
	step := func(n int, text string) { fmt.Fprintf(e.Out, "\n%d. %s\n", n, text) }

	e.margin = "   "
	step(1, "Making the agent's record and accounts.")
	if err := in.begin(e); err != nil {
		return err
	}
	step(2, "Logging in to Matrix, recovering its identity, and trying the archive's seal.")
	if e.looking() {
		return in.wouldFinish(e, step)
	}
	if err := in.identity(e, cfg); err != nil {
		return again(err)
	}
	seal, err := sealOf(e, in.agent, contents.Sum)
	if err != nil {
		return again(fail("the archive's seal could not be tried: "+err.Error(), ""))
	}
	if seal != contents.Seal {
		return in.refuse(e)
	}
	fmt.Fprintf(e.Out, "   The archive is as %s's own key holder sealed it: nothing in it has been changed.\n", in.agent)
	if err := in.adopt(e); err != nil {
		return again(err)
	}
	step(3, "Unpacking its project and its conversation.")
	if err := in.unpack(e, home); err != nil {
		return again(err)
	}
	step(4, "Signing out every other copy of the agent.")
	if err := in.signOutCopies(e); err != nil {
		return again(err)
	}
	if _, err := call(e, rootd.Request{Op: "import", Kind: "finish", Agent: in.agent, Move: &rootd.Move{Sum: in.sum}}); err != nil {
		return again(err)
	}
	os.Remove(in.unpacked(e))
	step(5, "Starting the agent.")
	return in.start(e)
}

// refuse takes back all that was made for an archive whose seal is not the
// one that the agent's key holder would give it.
func (in *imported) refuse(e *Env) error {
	c := name.Command()
	what := fmt.Sprintf("%s is not imported: %s's key holder did not seal it as it is. It has been changed since it was exported, or it is not %s's", in.file, in.agent, in.agent)
	fix := "copy the file again from the machine it was written on, or export the agent again there: " + c + " export " + in.agent + " FILE"
	fmt.Fprintln(e.Out, "   The seal is not this archive's. Nothing of it was unpacked, and what was made for it is taken back.")
	if err := in.cleared(e); err != nil {
		fmt.Fprintf(e.Err, "warning: %v\n", err)
	}
	if err := simple("remove", []string{in.agent}, e); err != nil {
		return fail(what+"; and what was made for it could not be removed: "+err.Error(), "remove it with "+c+" remove "+in.agent+"; then "+fix)
	}
	os.Remove(in.folder) // if it is empty, as it is if the import made it
	return fail(what, fix)
}

// adopt gives the key holder the state of each room as the owner accepted
// it on the old machine. Whoever has joined since is then found to be new,
// and the agent does not act there until the owner accepts them.
func (in *imported) adopt(e *Env) error {
	if len(in.c.Manifest.Rooms) == 0 {
		return nil
	}
	line, err := json.Marshal(map[string]any{"rooms": in.c.Manifest.Rooms})
	if err != nil {
		return err
	}
	if _, err := askKeyHolder(e, in.agent, []string{"adopt"}, string(line)); err != nil {
		return fail("the state of the agent's rooms could not be kept: "+err.Error(), "")
	}
	return nil
}

func onHost(host string) string {
	if host == "" {
		return ""
	}
	return " on the machine " + archive.Shown(host)
}

// settle decides, before anything is made, who the agent obeys here, which
// model it uses, where its project goes, and how each of its grants stands
// on this machine.
func (in *imported) settle(e *Env, cfg *config.Config, home, folder, owner, model, token string, tokenSet bool) error {
	c := name.Command()
	m := in.c.Manifest
	// An agent of this name here is either this import, cut short, or in
	// the way.
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	if folder != "" {
		if folder, err = filepath.Abs(folder); err != nil {
			return err
		}
	}
	for _, a := range st.Agents {
		switch {
		case a.Name != in.agent:
		case a.Importing == in.sum:
			in.resumed = true
			if folder != "" && folder != a.Folder {
				return fail(fmt.Sprintf("an import of this archive into %s was cut short, and cannot go on into another folder", a.Folder),
					"leave --folder out to finish it, or remove what there is of it first: "+c+" remove "+in.agent)
			}
			folder = a.Folder
			fmt.Fprintf(e.Out, "\nAn import of this archive into %s was cut short. It is taken up again.\n", a.Folder)
		case a.Importing != "":
			return fail(in.agent+" is being imported here from another archive", "finish that import, or remove what there is of it: "+c+" remove "+in.agent)
		default:
			return fail("there is already an agent called "+in.agent+" on this machine, and an agent keeps its name when it moves",
				"if it is this archive's own, imported here before, it needs only to be started: "+c+" start "+in.agent+
					". If it is another, and not wanted, remove it first: "+c+" stop "+in.agent+", then "+c+" remove "+in.agent)
		}
	}

	// The agent obeys whoever this machine says, and that must be who it
	// obeyed before: an agent does not change its owner by moving.
	here := cfg.Owner
	if owner != "" {
		here = owner
	}
	if m.Agent.Owner != here {
		return fail(fmt.Sprintf("the archive says that %s obeys %s, and here it would obey %s", in.agent, archive.Shown(m.Agent.Owner), here),
			"an agent keeps its owner when it moves. If "+archive.Shown(m.Agent.Owner)+" is your Matrix id, give it: --owner "+archive.Shown(m.Agent.Owner)+
				". If it is not, the archive is not one of your agents'")
	}
	if here != cfg.Owner {
		in.owner = here
	}
	if !matrixAccount.MatchString(m.Agent.Account) {
		return fail("the archive does not name a Matrix account for the agent: "+archive.Shown(m.Agent.Account), "export the agent again")
	}
	if len(m.Grants) > maxShownGrants {
		return fail(fmt.Sprintf("the archive names %d grants, more than any agent has", len(m.Grants)), "export the agent again")
	}
	if cfg.OpenCode.Version != "" && versionOlder(cfg.OpenCode.Version, m.OpenCode) && in.c.Parts[archive.PartOpenCode].Files > 0 {
		return fail(fmt.Sprintf("the archive's conversation was kept by OpenCode %s, and this installation has the older %s, which may not read it",
			archive.Shown(m.OpenCode), cfg.OpenCode.Version), "upgrade "+c+" on this machine, then import the archive again")
	}
	in.model = m.Agent.Model
	if model != "" {
		in.model = model
	}
	if in.model == "" {
		in.model = cfg.Model.Name
	}
	in.token = m.Agent.ModelToken
	if tokenSet {
		in.token, in.tokenGiven = token, true
	}
	if in.token != "" {
		if _, err := grantrec.Parse("token", in.token); err != nil {
			if tokenSet {
				return fail("what was given with --model-token is not the name of a token's file", "give the file's name in "+name.ConfigDir()+"/tokens")
			}
			return fail("the archive's model token has a name that no token has: "+archive.Shown(in.token), "name one with --model-token")
		}
	}

	if err := in.place(e, folder, home); err != nil {
		return err
	}
	env, err := ownerEnv()
	if err != nil {
		return err
	}
	own, _ := grantrec.Parse("bind", in.folder)
	in.grants = []importedGrant{{line: own.String(), own: true, state: creds.State{Grant: own.String(), State: creds.OK, Detail: "its own folder"}}}
	if in.resumed {
		// What the agent is given was settled when its record was made, by
		// the import that was cut short: it stands, and is shown as it is.
		resp, err := call(e, rootd.Request{Op: "grants", Agent: in.agent})
		if err != nil {
			return err
		}
		for _, line := range resp.Grants {
			kind, value, _ := strings.Cut(line, "=")
			if g, err := grantrec.Parse(kind, value); err == nil && grantrec.SameFolder(g, own) {
				in.grants[0].line, in.grants[0].state.Grant = line, line
				continue
			}
			in.grants = append(in.grants, importedGrant{line: line, state: creds.Check(kind, value, env)})
		}
		return nil
	}
	for _, was := range m.Grants {
		line := relocate(was, m.Agent.Folder, in.folder, m.Agent.Home, home)
		kind, value, _ := strings.Cut(line, "=")
		g, err := grantrec.Parse(kind, value)
		if err == nil && !shows(line) {
			err = errors.New("it has a character in it that does not show")
		}
		if err != nil {
			in.grants = append(in.grants, importedGrant{was: was, state: creds.State{Grant: was, State: "refused",
				Detail: "not a grant this release can make (" + err.Error() + "); it is left out"}})
			continue
		}
		if grantrec.SameFolder(g, own) {
			in.grants[0].line = g.String()
			in.grants[0].state.Grant = g.String()
			continue
		}
		ig := importedGrant{line: g.String(), state: creds.Check(g.Kind, g.Value, env)}
		if ig.line != was {
			ig.was = was
		}
		if g.Kind == "hide" && ig.state.State == creds.Missing {
			ig.state.Detail = "what is hidden from an agent does not travel: put it back there before the agent starts, or leave this grant out"
		}
		if slices.ContainsFunc(in.grants, func(x importedGrant) bool { return x.line == ig.line }) {
			continue
		}
		in.grants = append(in.grants, ig)
	}
	return nil
}

// place settles where the project goes: the folder given, or the one the
// owner names when asked, which must be empty or not yet there.
func (in *imported) place(e *Env, folder, home string) error {
	m := in.c.Manifest
	// The folder offered owes nothing to the archive but the agent's name:
	// a folder that an archive named, taken with one key, could be one that
	// the owner's programs load from.
	suggestion := filepath.Join(home, "agents", in.agent)
	project := in.c.Parts[archive.PartProject]
	for try := 0; ; try++ {
		choice := folder
		if choice == "" {
			fmt.Fprintf(e.Out, "\nIts project is %s, %s; on the machine it comes from it was in %s.\n", filesText(project.Files), sizeText(project.Bytes), archive.Shown(m.Agent.Folder))
			if e.looking() {
				e.would("ask where the project goes on this machine, and offer " + suggestion + ", which is taken here")
			}
			choice = ask(e, fmt.Sprintf("Where does the project go on this machine? [%s] ", suggestion))
			if choice == "" {
				choice = suggestion
			}
			if rest, ok := strings.CutPrefix(choice, "~/"); ok {
				choice = filepath.Join(home, rest)
			}
		}
		abs, err := filepath.Abs(choice)
		if err != nil {
			return err
		}
		why := in.folderProblem(e, abs)
		if why == nil {
			in.folder = abs
			return nil
		}
		if folder != "" || try >= 4 || e.looking() {
			return why
		}
		fmt.Fprintf(e.Out, "%s\n", why.(*Fail).What)
	}
}

// room says how many bytes are free where a path lies, or will lie, and on
// which disk that is: the nearest folder above it that is there says so.
func room(path string) (free int64, disk uint64, ok bool) {
	for at := path; ; at = filepath.Dir(at) {
		var st unix.Stat_t
		if unix.Stat(at, &st) == nil {
			var fsys unix.Statfs_t
			if unix.Statfs(at, &fsys) != nil {
				return 0, 0, false
			}
			return int64(fsys.Bavail) * int64(fsys.Bsize), uint64(st.Dev), true
		}
		if at == filepath.Dir(at) {
			return 0, 0, false
		}
	}
}

// besides is how much an archive holds for the agent's record: its
// conversation, the files its owner sent, and its outbox.
func (in *imported) besides() int64 {
	return in.c.Parts[archive.PartOpenCode].Bytes + in.c.Parts[archive.PartInbox].Bytes + in.c.Parts[archive.PartOutbox].Bytes
}

// folderProblem says why the project cannot go into a folder, or nil: the
// folder must be empty or not yet there, and there must be room for what
// the archive says it holds, there and where the agent's record lies.
func (in *imported) folderProblem(e *Env, folder string) error {
	fix := "choose a folder that is empty or not yet there; an import writes over nothing"
	// OpenCode takes the spaces off the ends of a folder's path when it
	// moves a conversation there (session/move.ts in its source), and would
	// look for another folder.
	if strings.TrimSpace(folder) != folder {
		return fail(fmt.Sprintf("%q ends with a space, which OpenCode would take off when the conversation is moved there", folder),
			"choose a folder whose name does not end with a space")
	}
	fi, err := os.Stat(folder)
	switch {
	case err == nil && !fi.IsDir():
		return fail(folder+" is not a folder", fix)
	case err == nil && in.resumed:
		// What is there is this import's own, and so is the room it took.
		return nil
	case err == nil:
		entries, err := os.ReadDir(folder)
		if err != nil {
			return fail(folder+" cannot be read: "+err.Error(), fix)
		}
		if len(entries) > 0 {
			return fail(folder+" is not empty", fix)
		}
	}
	need, beside := in.c.Parts[archive.PartProject].Bytes, in.besides()
	free, disk, ok := room(folder)
	record := filepath.Dir(e.agentDir(in.agent))
	recordFree, recordDisk, recordOK := room(record)
	if ok && recordOK && disk == recordDisk {
		need, beside = need+beside, 0
	}
	if ok && free < need {
		return fail(fmt.Sprintf("%s has room for %s, and what the archive holds needs %s", folder, sizeText(free), sizeText(need)), "make room, or choose a folder on another disk")
	}
	if recordOK && recordFree < beside {
		return fail(fmt.Sprintf("%s, where the agent's conversation and its files go, has room for %s, and they need %s", record, sizeText(recordFree), sizeText(beside)),
			"make room there")
	}
	return nil
}

// confirm shows the owner what the archive says, and what will be made
// from it, and asks before anything is made.
func (in *imported) confirm(e *Env, cfg *config.Config) error {
	c := name.Command()
	m := in.c.Manifest
	fmt.Fprintf(e.Out, "\nThis is what the archive says of %s. Whether it is as it was exported is seen in a moment, once the agent's identity is recovered; "+
		"until then nothing in it is unpacked.\n", in.agent)
	row := func(what, text string) { fmt.Fprintf(e.Out, "  %-18s %s\n", what, text) }
	owner := cfg.Owner + ", this installation's owner"
	if in.owner != "" {
		owner = in.owner + ", as you gave it with --owner"
	}
	row("Its owner", owner)
	row("Its Matrix account", archive.Shown(m.Agent.Account))
	was, is := config.Shown(m.Agent.Homeserver), config.Shown(cfg.Homeserver)
	if was != "" && strings.TrimRight(was, "/") != strings.TrimRight(is, "/") {
		row("", fmt.Sprintf("its homeserver was %s, and this installation's is %s", archive.Shown(was), is))
	}
	model := archive.Shown(in.model) + ", at this installation's endpoint, " + config.Shown(cfg.Model.Endpoint)
	if m.Agent.Pin != nil {
		model += fmt.Sprintf("; pinned to %s through %s", archive.Shown(strings.Join(m.Agent.Pin.Hosts, ", ")+" "+m.Agent.Pin.Precision), archive.Shown(m.Agent.Pin.Service))
	}
	row("Its model", model)
	if in.token != "" {
		token := in.token
		if in.tokenGiven {
			// It may be a token itself, given by a slip.
			token = "the one you named"
		}
		row("Its model token", token+", in "+name.ConfigDir()+"/tokens on this machine")
	}
	project := in.c.Parts[archive.PartProject]
	row("Its project", fmt.Sprintf("%s, %s and %s, %s, into %s", filesText(project.Files),
		counted(in.c.Folders[archive.PartProject], "folder"), counted(in.c.Links[archive.PartProject], "link"), sizeText(project.Bytes), in.folder))
	if db := in.c.Parts[archive.PartOpenCode]; db.Files > 0 {
		row("Its conversation", sizeText(db.Bytes)+", as OpenCode kept it")
	} else {
		row("Its conversation", "none: it begins afresh")
	}
	if sent, kept := in.c.Parts[archive.PartInbox], in.c.Parts[archive.PartOutbox]; sent.Files+kept.Files+in.c.Folders[archive.PartOutbox]+in.c.Links[archive.PartOutbox] > 0 {
		row("Its files", fmt.Sprintf("%s that you sent it, %s; in its outbox %s, %s and %s, %s", filesText(sent.Files), sizeText(sent.Bytes),
			filesText(kept.Files), counted(in.c.Folders[archive.PartOutbox], "folder"), counted(in.c.Links[archive.PartOutbox], "link"), sizeText(kept.Bytes)))
	}
	if m.Agent.StartsAtBoot {
		row("At boot", "it started when its machine did, and will here")
	}
	fmt.Fprintln(e.Out, "  Its grants, as each will stand on this machine:")
	for i, g := range in.grants {
		fmt.Fprintf(e.Out, "   %3d  %-34s %-8s %s\n", i+1, archive.Shown(g.state.Grant), g.state.State, archive.Shown(g.state.Detail))
		if g.was != "" && g.line != "" {
			fmt.Fprintf(e.Out, "        (in the archive: %s)\n", archive.Shown(g.was))
		}
	}
	fmt.Fprintf(e.Out, "A grant marked ok gives the agent what it names on this machine, from its start. One marked missing is kept, and %s creds %s names it "+
		"until what it needs is here. Tokens and keys do not travel.\n", c, in.agent)
	showNotes(e, "The archive says that these were left out of it:", in.c.End.LeftOut, in.c.End.More, in.file)
	var outside []archive.Note
	for _, n := range in.c.End.Notes {
		if strings.HasPrefix(n.Why, archive.NoteOutside) {
			outside = append(outside, n)
		}
	}
	showNotes(e, "These git repositories depend on something that is not in it:", outside, 0, in.file)
	if in.resumed {
		// Asked once: the record was made with what the owner then agreed
		// to, and an answer now would change nothing.
		fmt.Fprintf(e.Out, "\nYou agreed to this when the import began. The record of %s is made, and what it is given stands as shown; "+
			"to change that afterwards, use %s grant, %s revoke and %s model.\n", in.agent, c, c, c)
		return nil
	}

	if e.looking() {
		e.would(fmt.Sprintf("ask you whether to make %s here with all of this, or without some of its grants", in.agent))
		return nil
	}

	answer := strings.ToLower(ask(e, fmt.Sprintf("\nMake %s here with all of this? Type yes, or the numbers of grants to leave out, or no: ", in.agent)))
	switch {
	case answer == "yes" || answer == "y":
	case answer == "" || answer == "no" || answer == "n":
		return fail("nothing was made", "run the import again when you are ready")
	default:
		var out []int
		for _, word := range strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || r == ' ' }) {
			n, err := strconv.Atoi(word)
			if err != nil || n < 1 || n > len(in.grants) {
				return fail(fmt.Sprintf("%q is neither yes, no, nor the number of a grant; nothing was made", word), "run the import again")
			}
			if in.grants[n-1].own {
				return fail("an agent's own folder cannot be left out; nothing was made", "run the import again")
			}
			out = append(out, n-1)
		}
		var kept []importedGrant
		for i, g := range in.grants {
			if slices.Contains(out, i) {
				fmt.Fprintf(e.Out, "Left out: %s\n", archive.Shown(g.state.Grant))
				continue
			}
			kept = append(kept, g)
		}
		in.grants = kept
	}
	return nil
}

// begin has the root service make the agent's record, marked as not yet
// whole.
func (in *imported) begin(e *Env) error {
	created := false
	if _, err := os.Stat(in.folder); err != nil && e.looking() {
		e.would("make the folder " + in.folder)
	} else if err != nil {
		// The folder is made with the mode it had, less whatever the
		// reading of the archive took from it, and always one that its
		// owner can use.
		mode := os.FileMode(in.c.ProjectMode)
		if mode&0o700 != 0o700 {
			mode = 0o700 | mode
		}
		if err := os.MkdirAll(filepath.Dir(in.folder), 0o755); err != nil {
			return fail("the folder cannot be made: "+err.Error(), "choose a folder that you can make")
		}
		if err := os.Mkdir(in.folder, mode); err != nil {
			return fail("the folder cannot be made: "+err.Error(), "choose a folder that you can make")
		}
		created = true
	}
	move := &rootd.Move{Sum: in.sum, BridgeRequests: in.c.BridgeRequests}
	// The bridge's record names OpenCode's messages: it comes with them,
	// or not at all.
	if in.c.Parts[archive.PartOpenCode].Files > 0 {
		move.BridgeState = in.c.BridgeState
	}
	for _, g := range in.grants {
		if g.line != "" && !g.own {
			move.Grants = append(move.Grants, g.line)
		}
	}
	// Its own folder's line says whether it may write there.
	move.Grants = append([]string{in.grants[0].line}, move.Grants...)
	if p := in.c.Manifest.Agent.Pin; p != nil {
		move.Pin = &rootd.Pin{Service: p.Service, Hosts: p.Hosts, Precision: p.Precision}
	}
	resp, err := call(e, rootd.Request{Op: "import", Kind: "begin", Agent: in.agent, Folder: in.folder, Owner: in.owner,
		Model: in.model, Token: in.token, Move: move})
	if err != nil {
		if created {
			os.Remove(in.folder)
		}
		fix := "nothing was made; put that right and run the import again"
		if in.resumed {
			fix = "" // the record stands as the import that was cut short made it
		}
		if strings.Contains(err.Error(), "there is no model token") {
			fix = "nothing was made. Tokens do not travel: put the token there, as root, in a file that only root can read; or name another with --model-token, " +
				"or give --model-token \"\" for the installation's own. Then run the import again"
		}
		return fail(err.Error(), fix)
	}
	if !resp.Changed {
		fmt.Fprintln(e.Out, "   Already made; carrying on.")
	}
	return nil
}

// emptied clears a folder that an unfinished import filled. A folder in it
// that its owner may not write or list, as a cache of read-only files is,
// is opened up first: nothing could be removed from it otherwise. No link
// is followed.
func emptied(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				os.Chmod(p, 0o700)
			}
			return nil
		})
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// cleared removes whatever an unpacking of this import has written: the
// project's folder was empty when the import began, and the agent's record
// was made by it, so nothing else is in either.
func (in *imported) cleared(e *Env) error {
	record := e.agentDir(in.agent)
	for _, dir := range []string{in.folder, filepath.Join(record, "opencode"), filepath.Join(record, "inbox"), filepath.Join(record, "outbox")} {
		if err := emptied(dir); err != nil {
			return fail("clearing "+dir+": "+err.Error(), "")
		}
	}
	return nil
}

// unpack reads the archive again and writes its parts: the project into
// the owner's folder, and OpenCode's record, the files the owner sent and
// what the owner changed in OpenCode's interface into the agent's record,
// in the folders that are the owner's there.
func (in *imported) unpack(e *Env, home string) error {
	record := e.agentDir(in.agent)
	was := in.c.Manifest.Agent
	targets := archive.Targets{Project: in.folder, Progress: progress(e, "unpacked"),
		Moved: func(path string) string { return movedPath(path, was.Folder, in.folder, was.Home, home) }}
	// An import that was cut short after this step, as while it signed the
	// other copies out, does not unpack again.
	if b, err := os.ReadFile(in.unpacked(e)); err == nil && string(b) == in.sum {
		fmt.Fprintln(e.Out, "   Already unpacked; carrying on.")
		return nil
	}
	if entries, err := os.ReadDir(in.folder); err == nil && len(entries) > 0 {
		// Only what the import that was cut short put there: the folder
		// was empty when that began.
		fmt.Fprintf(e.Out, "   %s holds %d names from the import that was cut short.\n", in.folder, len(entries))
		if !strings.HasPrefix(strings.ToLower(ask(e, "   Remove them and unpack the project again? [y/N] ")), "y") {
			return fail("the project was not unpacked again", "answer y, or remove what there is of the agent and choose another folder: "+name.Command()+" remove "+in.agent)
		}
	}
	// An unpacking begins with nothing there: a file that an earlier one
	// left, as beside OpenCode's database, would be taken for the
	// archive's.
	if err := in.cleared(e); err != nil {
		return err
	}
	if in.c.Parts[archive.PartOpenCode].Files > 0 {
		targets.OpenCode = filepath.Join(record, "opencode", "data", "opencode")
		if err := os.MkdirAll(targets.OpenCode, 0o700); err != nil {
			return fail("making the folder for the conversation: "+err.Error(), "")
		}
	}
	for part, dir := range map[string]*string{"inbox": &targets.Inbox, "outbox": &targets.Outbox} {
		if fi, err := os.Stat(filepath.Join(record, part)); err == nil && fi.IsDir() {
			*dir = filepath.Join(record, part)
		}
	}
	f, err := os.OpenFile(in.file, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return fail("the archive cannot be read: "+err.Error(), "")
	}
	defer f.Close()
	var sum hash.Hash = sha256.New()
	err = archive.Unpack(io.TeeReader(f, sum), targets)
	if err == nil && hex.EncodeToString(sum.Sum(nil)) != in.sum {
		err = fmt.Errorf("%w: it changed while it was being read", archive.ErrRefused)
	}
	if err != nil {
		// What was unpacked is not the whole, or is not what was sealed:
		// none of it is kept, nor the room that it takes.
		if cerr := in.cleared(e); cerr != nil {
			fmt.Fprintf(e.Err, "warning: %v\n", cerr)
		}
		if errors.Is(err, archive.ErrRefused) {
			return refusal(in.file, err)
		}
		return fail("unpacking the archive: "+err.Error(), "make room, or put right what it names")
	}
	project := in.c.Parts[archive.PartProject]
	fmt.Fprintf(e.Out, "   Unpacked the project into %s: %s, %s.\n", in.folder, filesText(project.Files), sizeText(project.Bytes))
	if targets.OpenCode != "" {
		fmt.Fprintln(e.Out, "   Unpacked the conversation.")
	}
	if err := in.preferences(e, filepath.Join(record, "terminal")); err != nil {
		return err
	}
	os.WriteFile(in.unpacked(e), []byte(in.sum), 0o600)
	return nil
}

// unpacked is where an import notes that it has unpacked its archive, by
// the archive's SHA-256, until the import is done: in the terminal's
// folder of the agent's record, which is the owner's alone.
func (in *imported) unpacked(e *Env) string {
	return filepath.Join(e.agentDir(in.agent), "terminal", ".unpacked")
}

// preferences writes what the owner changed in OpenCode's interface, of
// which only settings of how it looks are taken: the same file can name
// programs for the interface to load.
func (in *imported) preferences(e *Env, dir string) error {
	if in.c.Preferences == nil {
		return nil
	}
	kept, dropped, err := opencode.Preferences(in.c.Preferences)
	if err != nil {
		fmt.Fprintf(e.Out, "   What you changed in OpenCode's interface was not taken: %v.\n", err)
		return nil
	}
	if len(dropped) > 0 {
		fmt.Fprintf(e.Out, "   Of what you changed in OpenCode's interface, only how it looks is taken, not: %s.\n", archive.Shown(strings.Join(dropped, ", ")))
	}
	if kept == nil {
		return nil
	}
	path := filepath.Join(dir, archive.Preferences)
	os.Remove(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		fmt.Fprintf(e.Out, "   What you changed in OpenCode's interface could not be kept: %v.\n", err)
		return nil
	}
	defer f.Close()
	if _, err := f.Write(kept); err != nil {
		return fail("writing the interface's preferences: "+err.Error(), "")
	}
	fmt.Fprintln(e.Out, "   Kept what you changed in OpenCode's interface.")
	return nil
}

// identity logs the agent in on a new device and recovers its identity with
// its recovery key, as the new command does for an account that has one.
func (in *imported) identity(e *Env, cfg *config.Config) error {
	account := in.c.Manifest.Agent.Account
	owner := cfg.Owner
	if in.owner != "" {
		owner = in.owner
	}
	who, err := whoami(e, in.agent)
	if err != nil {
		return err
	}
	if who.LoggedIn {
		if who.UserID != account {
			return fail(fmt.Sprintf("the agent is logged in as %s, and the archive's is %s", who.UserID, archive.Shown(account)),
				"remove what there is of it: "+name.Command()+" remove "+in.agent)
		}
		fmt.Fprintf(e.Out, "   Already logged in as %s; carrying on.\n", who.UserID)
		if in.password, err = e.Password("   The agent's Matrix password, to sign out its other devices (used once, not kept): "); err != nil {
			return err
		}
		// An import that was cut short just after the recovery had not yet
		// said whose the account is.
		_, err = call(e, rootd.Request{Op: "account", Kind: "set", Agent: in.agent, Value: who.UserID})
		return err
	}
	if err := in.accountFree(e); err != nil {
		return err
	}
	if in.password, err = e.Password(fmt.Sprintf("   The Matrix password of %s (used once, not kept): ", archive.Shown(account))); err != nil {
		return err
	}
	result, err := recoverIdentity(e, in.agent, account, owner, in.password)
	if err != nil {
		var f *Fail
		if errors.As(err, &f) {
			return fail(f.What, "check the password and the recovery key")
		}
		return err
	}
	in.proven = true
	userID, _ := result["user_id"].(string)
	_, err = call(e, rootd.Request{Op: "account", Kind: "set", Agent: in.agent, Value: userID})
	return err
}

// accountFree fails if another agent here uses the archive's account.
func (in *imported) accountFree(e *Env) error {
	if _, err := call(e, rootd.Request{Op: "account", Kind: "check", Agent: in.agent, Value: in.c.Manifest.Agent.Account}); err != nil {
		return fail(err.Error(), "remove the other agent, or import this one on another machine")
	}
	return nil
}

// signOutCopies signs out every other device of the agent's account. The
// account is used for nothing else, so any other device is an older copy of
// the agent: the one left on the machine it comes from, one brought back
// from a backup, or one made by importing the same archive before. Signed
// out, none of them can answer, whatever becomes of the mark on the old
// machine. It is done once this copy is whole, so that an import that
// fails leaves the old copy working.
func (in *imported) signOutCopies(e *Env) error {
	c := name.Command()
	for try := 1; ; try++ {
		others, why := in.signOutOthers(e, in.password)
		switch {
		case why == "" && others == 0:
			fmt.Fprintln(e.Out, "   The account has no other device: no other copy of the agent is logged in.")
		case why == "":
			fmt.Fprintf(e.Out, "   Signed out the account's %d other device(s), so that no other copy of %s can read or answer.\n", others, in.agent)
		case !in.proven && try < 3 && strings.Contains(why, "did not accept the account's password"):
			// No login in this run has proved the password, so it may
			// only have been mistyped.
			fmt.Fprintln(e.Out, "   The homeserver did not accept that password.")
			var err error
			if in.password, err = e.Password("   The agent's Matrix password, once more (used once, not kept): "); err != nil {
				return err
			}
			continue
		default:
			fmt.Fprintf(e.Err, "warning: the account's other devices could not be signed out here (%s). Until they are, another copy of %s could answer too: "+
				"remove the agent on the machine it comes from, with %s remove %s, which signs its device out, and import no other copy of this archive.\n",
				why, in.agent, c, in.agent)
		}
		return nil
	}
}

// signOutOthers has the agent's key holder sign out every other device of
// its account, with the account's password, and returns how many there
// were, or why they are not signed out.
func (in *imported) signOutOthers(e *Env, pw string) (others int, why string) {
	var done map[string]any
	var logged []string
	code, err := keyholder(e, in.agent, []string{"others"}, pw, func(m map[string]any) string {
		if l, ok := m["log"].(string); ok {
			logged = append(logged, l)
		} else if _, ok := m["signed_out"]; ok {
			done = m
		}
		return ""
	})
	list, _ := done["others"].([]any)
	switch {
	case err != nil:
		return len(list), err.Error()
	case code != 0 || done["signed_out"] != true:
		if len(logged) == 0 {
			logged = []string{"the key holder did not say why"}
		}
		return len(list), strings.Join(logged, "; ")
	}
	return len(list), ""
}

// stillHidden are the paths hidden from the agent that are not here: what
// is hidden does not travel.
func (in *imported) stillHidden() []string {
	var out []string
	for _, g := range in.grants {
		if path, ok := strings.CutPrefix(g.line, "hide="); ok {
			if _, err := os.Lstat(path); err != nil {
				out = append(out, path)
			}
		}
	}
	return out
}

// start starts the agent, unless something hidden from it has yet to be
// put back, and says what is left for the owner to do.
func (in *imported) start(e *Env) error {
	c := name.Command()
	m := in.c.Manifest
	hidden := in.stillHidden()
	started := false
	switch {
	case len(hidden) > 0:
		fmt.Fprintf(e.Out, "   %s is made, and not started yet: these were hidden from it, and what is hidden does not travel.\n", in.agent)
		for _, h := range hidden {
			fmt.Fprintf(e.Out, "     %s\n", h)
		}
		fmt.Fprintf(e.Out, "   Put each back where it was, or take its grant away with %s revoke %s hide PATH; then %s start %s.\n", c, in.agent, c, in.agent)
		if m.Agent.StartsAtBoot {
			fmt.Fprintf(e.Out, "   It started when its machine did; to have it do so here: %s enable %s.\n", c, in.agent)
		}
	default:
		if _, err := call(e, rootd.Request{Op: "start", Agent: in.agent, Display: creds.WaylandSocket()}); err != nil && !strings.Contains(err.Error(), "already running") {
			return fail(in.agent+" is made, but did not start: "+err.Error(), "put that right, then "+c+" start "+in.agent)
		}
		sshFilter(e, in.agent, "start")
		started = true
		fmt.Fprintf(e.Out, "\n%s is ready on this machine. Say hello in the room; it should answer.\n", in.agent)
		fmt.Fprintln(e.Out, "A message you sent while it was on its way is refused, and the room says so: send it again.")
		if m.Agent.StartsAtBoot {
			if err := simple("enable", []string{in.agent}, e); err != nil {
				fmt.Fprintf(e.Err, "warning: %v; to have it start at boot: %s enable %s\n", err, c, in.agent)
			}
		}
	}
	if states, err := agentGrants(e, in.agent); err == nil {
		first := true
		for _, s := range states {
			if s.State == creds.OK || strings.HasPrefix(s.Grant, "hide=") {
				continue
			}
			if first {
				fmt.Fprintf(e.Out, "\nNot on this machine yet; %s creds %s and %s doctor name each until it is:\n", c, in.agent, c)
				first = false
			}
			fmt.Fprintln(e.Out, s.Line())
		}
	}
	if slices.ContainsFunc(in.grants, func(g importedGrant) bool { return strings.HasPrefix(g.line, "sign=") }) {
		fmt.Fprintf(e.Out, "\n%s signs its commits with a key of its own. Keys do not travel, so it has a new one here, made at its start; %s keys prints its public half. "+
			"Register that on your forge, and take the old one away there.\n", in.agent, c)
		if line, err := signing.PublicLine(e.signingDir(in.agent)); err == nil && started {
			fmt.Fprintf(e.Out, "  %s\n", strings.TrimSpace(line))
		}
	}
	fmt.Fprintf(e.Out, "\nOn the machine it comes from, remove it once it answers here: %s remove %s.\n", c, in.agent)
	return nil
}

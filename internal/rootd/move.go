package rootd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/units"
)

// An agent moves to another machine in two steps: an export
// writes one archive on the old machine, and an import reads it on the
// new. The command line does the reading and the writing, as the owner:
// they are slow, and this service takes one request at a time. The service
// does what only root can: it marks the agent as moved, so that it is not
// started on the old machine again; it gives the export the few small
// records that only root can read; and on the new machine it makes the
// agent's record from what the archive said, each value checked as if the
// owner had typed it, since an archive is not signed.

// Moved is the mark of an agent that was exported to move to another
// machine. While it stands, the agent is not started here.
type Moved struct {
	At time.Time `json:"at"`
	// File is where the archive was written, and SHA256 its sum, as the
	// export printed them.
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

// Move is what the ops "export" and "import" carry beyond an agent's name.
type Move struct {
	// File is the archive's path and Sum its SHA-256.
	File string `json:"file,omitempty"`
	Sum  string `json:"sum,omitempty"`
	// Pass is the word that the beginning of an export gave, which its end
	// gives back: a start in between takes the word away.
	Pass string `json:"pass,omitempty"`
	// Grants, Pin and the bridge's record are what an archive said of the
	// agent that an import makes.
	Grants         []string `json:"grants,omitempty"`
	Pin            *Pin     `json:"pin,omitempty"`
	BridgeState    []byte   `json:"bridge_state,omitempty"`
	BridgeRequests []byte   `json:"bridge_requests,omitempty"`
}

// Export is what the root service tells the export of an agent: its
// record, and the small records beside it that only root can read. None of
// it is a key, a token or a password.
type Export struct {
	Pass  string `json:"pass"`
	Agent Agent  `json:"agent"`
	// Owner and Model are the agent's own, or the installation's.
	Owner string `json:"owner"`
	Model string `json:"model"`
	// Real is where the agent's folder is, once the links that its owner
	// made have been followed, and Covered what lies in the folder and is
	// covered in the box with something else, as paths beneath it: the
	// agent has never seen those.
	Real    string   `json:"real"`
	Covered []string `json:"covered,omitempty"`
	// Home is the home folder of the account the agent runs as.
	Home         string   `json:"home"`
	Grants       []string `json:"grants"`
	StartsAtBoot bool     `json:"starts_at_boot,omitempty"`
	// BridgeState and BridgeRequests are the bridge's record of what it
	// has asked the owner and passed on, which is the bridge account's.
	BridgeState    []byte `json:"bridge_state,omitempty"`
	BridgeRequests []byte `json:"bridge_requests,omitempty"`
}

// maxBridgeRecord is the most that is read or written of one file of the
// bridge's record.
const maxBridgeRecord = 8 << 20

// maxImportedGrants is the most grants an import takes.
const maxImportedGrants = 500

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// passFile holds the word of an export that is under way.
func (s *Server) passFile(agent string) string {
	return filepath.Join(s.agentDir(agent), "exporting")
}

// when writes a time as the owner reads it.
func when(t time.Time) string { return t.Local().Format("2 January 2006 at 15:04") }

// movedAway says that an agent was exported to move to another machine, and
// what to do, or returns "" if it was not.
func movedAway(a *Agent) string {
	if a.Moved == nil {
		return ""
	}
	return fmt.Sprintf("%s was exported on %s to %s, to move to another machine, and is kept here only until it answers there; "+
		"then remove it with %s remove %s, or to keep it here after all run %s export %s --undo",
		a.Name, when(a.Moved.At), strconv.QuoteToGraphic(a.Moved.File), name.Command(), a.Name, name.Command(), a.Name)
}

// importing says that an agent's import was not finished, and what to do,
// or returns "".
func importing(a *Agent) string {
	if a.Importing == "" {
		return ""
	}
	return fmt.Sprintf("%s is still being imported; run the same %s import again to finish it, or remove what there is of it with %s remove %s",
		a.Name, name.Command(), name.Command(), a.Name)
}

// NameProblem says why a word is not an agent's name, or nothing if it is
// one, for the command line to ask before it uses a name that came out of
// an archive.
func NameProblem(a string) string { return nameProblem(a) }

// noDevice says why a key holder command is not run for an agent, or
// returns "". An agent that has moved to another machine uses its Matrix
// device no more: it may only be asked who it is, and be signed out, as
// when it is removed.
func noDevice(a *Agent, args []string) string {
	// These use no device of the agent's: they say who it is, read what an
	// export needs, or sign the device out.
	if len(args) > 0 && slices.Contains([]string{"whoami", "logout", "seal", "rooms"}, args[0]) {
		return ""
	}
	return movedAway(a)
}

// alive reports whether any part of an agent runs: its box, or its key
// holder or its bridge, which go on when a box has stopped by itself, and
// go on reading its owner's messages.
func (s *Server) alive(ctx context.Context, agent string) bool {
	if running, _ := s.Engine.Running(ctx, name.Machine(agent)); running {
		return true
	}
	return s.servicesUp(ctx, agent)
}

// held says why an agent can be neither started nor made again: it has
// moved away, or has not finished arriving.
func held(a *Agent) string {
	if why := movedAway(a); why != "" {
		return why
	}
	return importing(a)
}

// readLimited reads a plain file of at most limit bytes, in a folder that
// another account owns: no link in the file's place is followed, and a
// pipe there holds nothing up. A file that is not there is no error.
func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, errNotPlain)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return b, err
}

// export answers the op "export": its beginning, its end, and its undoing.
func (s *Server) export(ctx context.Context, d *deeds, r Request) Response {
	fail := func(f string, a ...any) Response { return Response{Error: fmt.Sprintf(f, a...)} }
	a, err := s.readAgent(r.Agent)
	if err != nil {
		return fail("%v", err)
	}
	m := r.Move
	if m == nil {
		m = &Move{}
	}
	switch r.Kind {
	case "begin":
		return s.exportBegin(ctx, d, a, m)

	case "finish":
		// The agent was stopped when the export began, and has not been
		// started since, or the word would be gone: what the archive holds
		// is the agent as it now is.
		word, err := readPlain(s.passFile(a.Name))
		if err != nil || m.Pass == "" || string(word) != m.Pass {
			return fail("%s was started, or another export of it begun, while it was being exported, so the archive may not hold its latest work; run the export again", a.Name)
		}
		if s.alive(ctx, a.Name) {
			return fail("%s is running; run the export again, which stops it", a.Name)
		}
		if !filepath.IsAbs(m.File) || len(m.File) > unix.PathMax || !sha256Hex.MatchString(m.Sum) {
			return fail("an export ends with the archive's whole path and its SHA-256")
		}
		now := time.Now
		if s.Now != nil {
			now = s.Now
		}
		a.Moved = &Moved{At: now().UTC().Truncate(time.Second), File: m.File, SHA256: m.Sum}
		if err := d.do(fmt.Sprintf("mark %s as moved", a.Name), func() error { return s.writeAgent(*a) }); err != nil {
			return fail("%v", err)
		}
		if !d.looking() {
			os.Remove(s.passFile(a.Name))
		}
		s.sharedAgain(ctx, d, a.Name)
		return Response{OK: true, Changed: true}

	case "undo":
		if a.Moved == nil {
			return Response{OK: true}
		}
		a.Moved = nil
		if err := d.do(fmt.Sprintf("take away the mark that %s has moved, so that it can be started here again", a.Name), func() error { return s.writeAgent(*a) }); err != nil {
			return fail("%v", err)
		}
		s.sharedAgain(ctx, d, a.Name)
		return Response{OK: true, Changed: true}
	}
	return fail("an export begins, finishes or is undone, and %q is none of these", r.Kind)
}

// notExported says why an agent is not one that an export can write, or
// returns "". An archive holds an agent that runs OpenCode and has a Matrix
// account of its own, which is every agent that is whole; a check for an
// agent of any other kind belongs here, so that it is refused in plain
// words and not written as something it is not.
func notExported(a *Agent) string {
	switch {
	case a.Program != nil:
		return fmt.Sprintf("%s runs a program of its own in place of OpenCode, and an export cannot carry such an agent yet; "+
			"copy its folder to the other machine yourself, and make the agent there with %s new", a.Name, name.Command())
	case a.Importing != "":
		return importing(a)
	case a.Account == "":
		return fmt.Sprintf("%s has not been logged in to Matrix, so there is no agent to move yet; finish making it with %s new %s", a.Name, name.Command(), a.Name)
	}
	return ""
}

// exportBegin gives an export what it needs of a stopped agent, and a word
// to end with.
//
// In a look there is no word, since nothing is to end; and the agent need
// not be stopped, though the command says that it would be.
func (s *Server) exportBegin(ctx context.Context, d *deeds, a *Agent, m *Move) Response {
	fail := func(f string, a ...any) Response { return Response{Error: fmt.Sprintf(f, a...)} }
	if why := notExported(a); why != "" {
		return fail("%s", why)
	}
	// An archive in the agent's own folder would be made from itself; one
	// in any agent's folder can be read there, and changed.
	var warnings []string
	if m.File != "" {
		if !filepath.IsAbs(m.File) {
			return fail("the archive's path %q is not a whole path", m.File)
		}
		file := filepath.Clean(m.File)
		if real, err := filepath.EvalSymlinks(filepath.Dir(file)); err == nil {
			file = filepath.Join(real, filepath.Base(file))
		}
		for _, other := range s.agentNames() {
			o, err := s.readAgent(other)
			if err != nil {
				continue
			}
			all, _ := s.record(other).Read()
			for _, f := range folders(*o, all) {
				at := f.path
				if real, err := filepath.EvalSymlinks(at); err == nil {
					at = real
				}
				if !within(at, file) {
					continue
				}
				if other == a.Name && f.path == a.Folder {
					return fail("%s lies in %s's own folder, which the archive is made from; write the archive somewhere else", m.File, a.Name)
				}
				warnings = append(warnings, fmt.Sprintf("%s lies in %s, a folder of the agent %s, which can read the archive there%s; keep it where no agent can reach it",
					m.File, f.path, other, map[bool]string{true: "", false: " and change it"}[f.readOnly]))
			}
		}
	}
	// A folder that a start would refuse, since another agent may have put
	// a link in its place, is refused here: what the link leads to would
	// travel.
	real, err := s.realPath(a.Folder)
	if err != nil {
		return fail("the folder of %s cannot be exported: %v", a.Name, err)
	}
	owner, err := s.owner(*a)
	if err != nil {
		return fail("%v", err)
	}
	// Asked last, so that an export that cannot be made stops no agent.
	if s.alive(ctx, a.Name) && !d.stopped() {
		return fail("%s is running; stop it first", a.Name)
	}
	all, err := s.record(a.Name).Read()
	if err != nil {
		return fail("%v", err)
	}
	ex := &Export{Agent: *a, Owner: s.OwnerOf(*a), Model: s.ModelOf(*a), Home: owner.Home, Real: real}
	// The box has a ~/.ssh of its own, with public keys alone. For an agent
	// whose folder holds its owner's home, the owner's private keys lie
	// beneath it.
	if rel, err := filepath.Rel(a.Folder, filepath.Join(owner.Home, ".ssh")); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		ex.Covered = append(ex.Covered, rel)
	}
	for _, g := range all {
		ex.Grants = append(ex.Grants, g.String())
	}
	bridge := filepath.Join(s.agentDir(a.Name), "bridge")
	if ex.BridgeState, err = readLimited(filepath.Join(bridge, "bridge-state.json"), maxBridgeRecord); err != nil {
		return fail("reading the bridge's record: %v", err)
	}
	if ex.BridgeRequests, err = readLimited(filepath.Join(bridge, "requests.jsonl"), maxBridgeRecord); err != nil {
		return fail("reading the bridge's record: %v", err)
	}
	if s.Units != nil {
		o, _ := s.Units.Run(ctx, "systemctl", "is-enabled", units.AgentUnit(a.Name))
		ex.StartsAtBoot = strings.TrimSpace(string(o)) == "enabled"
	}
	if d.looking() {
		return Response{OK: true, Export: ex, Warnings: warnings}
	}
	word := make([]byte, 16)
	if _, err := rand.Read(word); err != nil {
		return fail("%v", err)
	}
	ex.Pass = hex.EncodeToString(word)
	if err := replaceFile(s.passFile(a.Name), []byte(ex.Pass), 0, 0, 0o600); err != nil {
		return fail("%v", err)
	}
	return Response{OK: true, Export: ex, Warnings: warnings}
}

// orInstallation names a setting of an agent's own, or says that the
// agent has the installation's.
func orInstallation(value string) string {
	if value == "" {
		return "the installation's own"
	}
	return strconv.QuoteToGraphic(value)
}

// agentNames lists the agents that have a record.
func (s *Server) agentNames() []string {
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// importAgent answers the op "import": its beginning, which makes the
// agent's record from what an archive said, and its end, after which the
// agent can be started.
func (s *Server) importAgent(ctx context.Context, d *deeds, c Caller, r Request) Response {
	fail := func(f string, a ...any) Response { return Response{Error: fmt.Sprintf(f, a...)} }
	m := r.Move
	if m == nil || !sha256Hex.MatchString(m.Sum) {
		return fail("an import names its archive by its SHA-256")
	}
	switch r.Kind {
	case "begin":
		return s.importBegin(ctx, d, c, r, m)

	case "finish":
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		if a.Importing == "" {
			return Response{OK: true}
		}
		if a.Importing != m.Sum {
			return fail("%s is being imported from another archive", a.Name)
		}
		a.Importing = ""
		if err := d.do(fmt.Sprintf("mark the import of %s as finished, so that it can be started", a.Name), func() error { return s.writeAgent(*a) }); err != nil {
			return fail("%v", err)
		}
		s.sharedAgain(ctx, d, a.Name)
		return Response{OK: true, Changed: true}
	}
	return fail("an import begins or finishes, and %q is neither", r.Kind)
}

// importBegin makes an agent's record, marked as not yet whole, from what
// an archive said and the owner confirmed. Every value is checked as the
// ops "new" and "grant" check what the owner types; but a grant of
// something that is not on this machine is taken, and remembered, so that
// the owner is told of it until it is there. Nothing is written at any
// path that the archive named: the folder is the one the owner chose.
func (s *Server) importBegin(ctx context.Context, d *deeds, c Caller, r Request, m *Move) Response {
	fail := func(f string, a ...any) Response { return Response{Error: fmt.Sprintf(f, a...)} }
	if p := nameProblem(r.Agent); p != "" {
		return fail("%s", p)
	}
	if c.UID == 0 {
		return fail("import an agent as its owner, not as root: the agent runs with the importer's user id")
	}
	u, err := s.Users(c.UID)
	if err != nil {
		return fail("cannot find the caller's account: %v", err)
	}
	folder := filepath.Clean(r.Folder)
	fi, err := os.Stat(folder)
	// The command makes the folder first, which a look has not done.
	unmade := d.looking() && errors.Is(err, os.ErrNotExist)
	if !unmade && (err != nil || !fi.IsDir()) || !filepath.IsAbs(folder) {
		return fail("the folder %q is not an absolute path to a folder", r.Folder)
	}
	dropped, err := s.dropUnfinished(d, r.Agent)
	if err != nil {
		return fail("%v", err)
	}
	// An import that was cut short is taken up again, if it is the same
	// one: the same archive, folder and owner.
	if a, err := s.readAgent(r.Agent); err == nil {
		switch {
		case a.Importing == "":
			return fail("there is already an agent called %s", r.Agent)
		case a.Importing != m.Sum || a.Folder != folder || a.User != u.Username:
			return fail("%s is being imported from another archive, or into another folder (%s); run that import again, or remove what there is of it with %s remove %s",
				a.Name, a.Folder, name.Command(), a.Name)
		}
		// Its record stands as it was made: an import that is taken up
		// again changes nothing in it, and says so if it was asked to.
		for _, d := range []struct{ what, was, now string }{{"owner", a.Owner, r.Owner}, {"model", a.Model, r.Model}, {"model token", a.ModelToken, r.Token}} {
			if d.was != d.now {
				return fail("the import of %s began with %s for its %s, and this one names %s; give what was given then, or remove what there is of it with %s remove %s",
					a.Name, orInstallation(d.was), d.what, orInstallation(d.now), name.Command(), a.Name)
			}
		}
		if err := d.do(newAccounts(a.Name)+", if they are not there", func() error { return s.setUpServices(ctx, *a) }); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true}
	}
	if _, err := os.Stat(s.agentDir(r.Agent)); err == nil && !dropped {
		return fail("there is already an agent called %s", r.Agent)
	}
	if r.Owner != "" && !matrixID.MatchString(r.Owner) {
		return fail("%q is not a Matrix id such as @you:example.org", r.Owner)
	}
	if r.Model != "" && !modelName.MatchString(r.Model) {
		return fail("%q is not a model's name, such as team-a/devstral", r.Model)
	}
	if r.Model == "" && s.Config != nil && s.Config.Model.Name == "" {
		return fail("the archive names no model and there is no default; name the agent's model with --model")
	}
	if r.Token != "" {
		if _, err := grants.Parse("token", r.Token); err != nil {
			return fail("%v", err)
		}
		if _, err := os.Stat(filepath.Join(s.TokensDir, r.Token)); err != nil {
			return fail("there is no model token of the name given in %s; put it there first, as root", s.TokensDir)
		}
	}
	var pin *Pin
	if m.Pin != nil {
		if pin, err = newPin(m.Pin.Service, strings.Join(m.Pin.Hosts, ","), m.Pin.Precision); err != nil {
			return fail("the archive's pin: %v", err)
		}
	}
	if len(m.Grants) > maxImportedGrants {
		return fail("the archive names %d grants, and an import takes %d at most", len(m.Grants), maxImportedGrants)
	}
	// The agent's own folder first, as the op "new" grants it.
	own, _ := grants.Parse("bind", folder)
	all := []grants.Grant{own}
	for _, line := range m.Grants {
		// A grant that an owner types is text of which every character
		// shows. One with a character that moves the cursor, or that cannot
		// be seen, would not be what its owner was shown when asked.
		if !utf8.ValidString(line) || strings.ContainsFunc(line, func(r rune) bool { return !unicode.IsGraphic(r) }) {
			return fail("the archive's grant %s has a character in it that does not show", strconv.QuoteToGraphic(line))
		}
		kind, value, _ := strings.Cut(line, "=")
		g, err := grants.Parse(kind, value)
		if err != nil {
			return fail("the archive's grant %s: %v", strconv.QuoteToGraphic(line), err)
		}
		switch {
		case grants.SameFolder(g, own):
			all[0] = g // its mode may be read-only
		case slices.Contains(grants.Single, g.Kind) && slices.ContainsFunc(all, func(x grants.Grant) bool { return x.Kind == g.Kind }):
			return fail("the archive grants %s twice", g.Kind)
		case !slices.Contains(all, g) && !slices.ContainsFunc(all, func(x grants.Grant) bool { return grants.SameFolder(x, g) }):
			all = append(all, g)
		}
	}
	if len(m.BridgeState) > maxBridgeRecord || len(m.BridgeRequests) > maxBridgeRecord {
		return fail("the archive's record of the bridge is larger than %d bytes", maxBridgeRecord)
	}
	if len(m.BridgeState) > 0 && !json.Valid(m.BridgeState) {
		return fail("the archive's record of the bridge is not JSON")
	}
	for _, line := range bytes.Split(m.BridgeRequests, []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 && !json.Valid(line) {
			return fail("the archive's record of requests is not JSON, line by line")
		}
	}

	made := true
	if err := d.do(fmt.Sprintf("make the record of %s, which works in %s and holds %d grants, and the accounts on this machine that its key holder and its bridge run as",
		r.Agent, folder, len(all)), func() error {
		made, err = s.makeImported(ctx, c, Agent{Name: r.Agent, User: u.Username, Folder: folder, Owner: r.Owner,
			ModelToken: r.Token, Model: r.Model, Pin: pin, Importing: m.Sum}, all, m)
		return err
	}); err != nil {
		// Nothing of an import that could not begin is left.
		os.RemoveAll(s.agentDir(r.Agent))
		return fail("%v", err)
	}
	var warnings []string
	for _, g := range all {
		if g.Kind == "bind" {
			warnings = append(warnings, s.sharedFolders(r.Agent, g)...)
		}
	}
	return Response{OK: true, Changed: made, Warnings: warnings}
}

// beingMade is a file in a record that an import has begun to make. The
// record is whole, and the agent there, once agent.json is written, which
// is done last; the file is then taken away.
const beingMade = "being-made"

// dropUnfinished removes what is left of a record that an import had begun
// to make when it was cut short, as by a power cut: a part of it would pass
// for the whole, with a grant missing, or the bridge's record. Nothing of
// anyone's is in it yet.
//
// It reports whether the record is gone, or in a look would be.
func (s *Server) dropUnfinished(d *deeds, agent string) (bool, error) {
	dir := s.agentDir(agent)
	if _, err := os.Lstat(filepath.Join(dir, beingMade)); err != nil {
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(dir, "agent.json")); err == nil {
		if d.looking() {
			return false, nil // the file says nothing by itself
		}
		return false, os.Remove(filepath.Join(dir, beingMade))
	}
	return true, d.do(fmt.Sprintf("clear away what an import of %s that was cut short has left", agent), func() error { return os.RemoveAll(dir) })
}

// settled has what was written beneath a folder reach the disk.
func settled(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}

// makeImported writes an imported agent's record: its grants, the bridge's
// record, the folders that the owner then fills, and, last of all, the
// agent's own record, without which there is no agent.
func (s *Server) makeImported(ctx context.Context, c Caller, a Agent, all []grants.Grant, m *Move) (bool, error) {
	dir := s.agentDir(a.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	if err := replaceFile(filepath.Join(dir, beingMade), nil, 0, 0, 0o600); err != nil {
		return false, err
	}
	if err := settled(dir); err != nil {
		return false, err
	}
	var err error
	if a.Port, err = s.allocatePort(); err != nil {
		return false, err
	}
	for _, g := range all {
		if _, err := s.record(a.Name).Change(true, g, fmt.Sprintf("import by uid %d", c.UID)); err != nil {
			return false, err
		}
	}
	owner, err := s.owner(a)
	if err != nil {
		return false, err
	}
	// The bridge's record is written while its folder is still root's, and
	// given to the bridge's account with the folder: in a folder of
	// another account's, root writes nothing.
	bridge := filepath.Join(dir, "bridge")
	if err := os.Mkdir(bridge, 0o700); err != nil {
		return false, err
	}
	buid, bgid := 0, 0
	if s.Accounts != nil {
		if err := s.Accounts.Create(ctx, units.BridgeUser(a.Name)); err != nil {
			return false, err
		}
		if buid, bgid, err = s.Accounts.Lookup(units.BridgeUser(a.Name)); err != nil {
			return false, err
		}
	}
	for file, content := range map[string][]byte{"bridge-state.json": m.BridgeState, "requests.jsonl": m.BridgeRequests} {
		if len(content) == 0 {
			continue
		}
		if err := replaceFile(filepath.Join(bridge, file), content, buid, bgid, 0o600); err != nil {
			return false, err
		}
	}
	// OpenCode's record and its interface's preferences are the owner's,
	// who unpacks them: root makes the folders, as at a start, and writes
	// nothing in them.
	for _, d := range []string{"opencode", "terminal"} {
		p := filepath.Join(dir, d)
		if err := os.Mkdir(p, 0o700); err != nil {
			return false, err
		}
		if err := ownedBy(p, owner.UID, owner.GID, 0o700); err != nil {
			return false, err
		}
	}
	if err := settled(dir); err != nil {
		return false, err
	}
	if err := s.writeAgent(a); err != nil {
		return false, err
	}
	if err := settled(dir); err != nil {
		return false, err
	}
	if err := os.Remove(filepath.Join(dir, beingMade)); err != nil {
		return false, err
	}
	return true, s.setUpServices(ctx, a)
}

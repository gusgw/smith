// Package archive writes and reads the one file in which an agent moves to
// another machine: what the agent's record says of it, its
// grants, its conversation and its project.
//
// The file is a tar archive, compressed with gzip, so that its owner can
// list it with tar. Its first entry, manifest.json, says what the archive
// is and what it holds; its last, end.json, says what was left out, and
// shows that the archive is whole. Between them come the parts, each under
// a folder of its name. A part of another kind can be added later: a
// reader refuses an archive that names a part or a kind of agent it does
// not know, and says so.
//
// After the archive, in the same file, comes its seal: a digest of all that
// is before it, keyed with the agent's private identity, which only the
// agent's key holder has (seal.go). A reader gives its caller the digest
// and the seal, and the caller asks the key holder whether they belong
// together, before anything is unpacked.
//
// Nothing here trusts what it reads. An export walks folders in which an
// agent can write: it follows no link, waits on no pipe, and lists what it
// leaves out. An import reads a file before its seal can be tried, and so
// refuses whatever an export would not have written; and what it unpacks
// it writes only beneath the folders its caller names, following no link,
// making nothing but plain files, folders and links, and keeping no mode
// that gives more than the owner has.
package archive

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Format is the form of archive that this release writes. A reader takes
// that form and every earlier one, and refuses a later.
const Format = 1

// KindOpenCode is the kind of agent that runs OpenCode, the only kind this
// release knows.
const KindOpenCode = "opencode"

// The parts of an archive, each a folder in it.
const (
	// PartBridge is the bridge's own record: what it has asked the owner,
	// and how far it has passed on the agent's answers. It names OpenCode's
	// messages, so it travels with PartOpenCode or not at all.
	PartBridge = "bridge"
	// PartOpenCode is OpenCode's record of the conversation: its database.
	PartOpenCode = "opencode"
	// PartTerminal is what the owner changed in OpenCode's interface.
	PartTerminal = "terminal"
	// PartInbox is the files the owner sent the agent, and PartOutbox those
	// the agent put by for the owner.
	PartInbox  = "inbox"
	PartOutbox = "outbox"
	// PartProject is the agent's folder.
	PartProject = "project"
)

// The entries that are not in a part, and the files of the parts that hold
// a few files of known names.
const (
	ManifestName = "manifest.json"
	EndName      = "end.json"

	BridgeState    = "bridge-state.json"
	BridgeRequests = "requests.jsonl"
	Preferences    = "cli.json"
)

// Database lists the files of OpenCode's database: the database itself and
// what SQLite keeps beside it while its latest changes are not yet in it.
var Database = []string{"opencode.db", "opencode.db-wal", "opencode.db-shm"}

// Limits on what a reader takes.
const (
	// MaxManifest and MaxEnd are the most bytes of the first and the last
	// entry, and MaxSmall of a file that is read into memory.
	MaxManifest = 1 << 20
	MaxEnd      = 16 << 20
	MaxSmall    = 8 << 20
	// MaxDepth is how deep in folders a file may lie.
	MaxDepth = 200
	// MaxNotes is how many paths are listed as left out; the rest are
	// counted.
	MaxNotes = 1000
	// MaxTotal is the most that all the files of an archive may hold
	// together: more than any disk does, and far from where the sum of
	// their sizes would run over.
	MaxTotal = 1 << 60
)

// known are the parts this release knows, and whether each is a tree of
// folders or a few plain files.
var known = map[string]bool{
	PartBridge: false, PartOpenCode: false, PartTerminal: false, PartInbox: false,
	PartOutbox: true, PartProject: true,
}

// Manifest is the first entry of an archive: what it is, and what the
// agent's record said. Nothing in it is a key, a token or a password.
type Manifest struct {
	Format int `json:"format"`
	// MadeBy is the release that wrote the archive, MadeAt when, and Host
	// the name of the machine it was written on, for the owner to know it
	// by.
	MadeBy string    `json:"made_by"`
	MadeAt time.Time `json:"made_at"`
	Host   string    `json:"host,omitempty"`
	// Kind is the kind of agent, and Parts the parts that follow.
	Kind  string   `json:"kind"`
	Parts []string `json:"parts"`
	Agent Agent    `json:"agent"`
	// Grants are the agent's grants, each KIND=VALUE, as its record had
	// them. Those that name a token, a key or a login name it only: the
	// thing itself does not travel.
	Grants []string `json:"grants"`
	// Rooms holds, for each room that the agent was granted, its state as
	// the owner accepted it: who is in it, and who may do what there. It
	// is the key holder's own form, passed on as it is.
	Rooms map[string]json.RawMessage `json:"rooms,omitempty"`
	// OpenCode is the release of OpenCode whose database the archive holds.
	OpenCode string `json:"opencode,omitempty"`
	// MaxFile is the size above which a file of the project was left out;
	// zero means that none was, for its size.
	MaxFile int64 `json:"max_file,omitempty"`
}

// Agent is what an agent's record says of it.
type Agent struct {
	Name string `json:"name"`
	// Folder was the agent's folder, and Home its owner's home folder, on
	// the machine it comes from: paths among its grants are read against
	// them.
	Folder string `json:"folder"`
	Home   string `json:"home,omitempty"`
	// Account is the agent's Matrix account, and Owner the Matrix account
	// it obeyed, on the homeserver Homeserver.
	Account    string `json:"account,omitempty"`
	Owner      string `json:"owner,omitempty"`
	Homeserver string `json:"homeserver,omitempty"`
	// Model is the agent's model, and ModelToken the name of its own model
	// token, if it had one.
	Model      string `json:"model,omitempty"`
	ModelToken string `json:"model_token,omitempty"`
	Pin        *Pin   `json:"pin,omitempty"`
	// StartsAtBoot says that the agent started when its machine did.
	StartsAtBoot bool `json:"starts_at_boot,omitempty"`
}

// Pin keeps the agent's model to particular hosts behind a router.
type Pin struct {
	Service   string   `json:"service"`
	Hosts     []string `json:"hosts"`
	Precision string   `json:"precision,omitempty"`
}

// Count is how much a part holds.
type Count struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Note is something an export says of one path in a part: that it was left
// out, and why, or that it travels with something worth knowing.
type Note struct {
	Part string `json:"part"`
	Path string `json:"path"`
	Why  string `json:"why"`
	Size int64  `json:"size,omitempty"`
}

// End is the last entry of an archive. Without it, an archive was cut
// short.
type End struct {
	Complete bool             `json:"complete"`
	Parts    map[string]Count `json:"parts,omitempty"`
	// LeftOut are the paths that are not in the archive, and Notes those
	// that are, with something to say of them; More and MoreNotes count
	// those beyond MaxNotes.
	LeftOut   []Note `json:"left_out,omitempty"`
	More      int    `json:"left_out_more,omitempty"`
	Notes     []Note `json:"notes,omitempty"`
	MoreNotes int    `json:"notes_more,omitempty"`
}

// Why a path is left out of an archive.
const (
	WhyLarge      = "it is larger than the limit"
	WhyHidden     = "it is hidden from the agent, and what is hidden does not travel"
	WhyUnreadable = "it cannot be read"
	WhyPipe       = "it is a pipe"
	WhySocket     = "it is a socket"
	WhyDevice     = "it is a device"
	WhyDeep       = "it lies too deep in folders"
	WhyName       = "its name is not one that this part holds"
	WhyGone       = "it went while it was read"
	WhyLink       = "it, or a folder above it, has a link in its place, which is not followed"
	WhyCovered    = "the box covers it with a folder of its own, so the agent has never seen it"
)

// What is worth knowing of a path that is in an archive.
const (
	NoteLeadsOut = "it is a link that leads out of the folder: the link travels, and what it leads to does not"
	NoteChanged  = "it changed while it was read, and may not be whole"
	// NoteOutside is followed by a path outside the agent's folder on
	// which a git repository in the folder depends (git.go).
	NoteOutside = "git needs what lies outside the folder, and is not in the archive: "
	// NoteSecret is followed by the name of a secret that the file holds.
	NoteSecret = "it holds "
)

// ErrRefused marks an archive that a reader will not take: cut short,
// damaged, written by a later release, or holding what an export does not
// write.
var ErrRefused = errors.New("the archive is refused")

func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, a...))
}

// Shown is a name from a folder or an archive, made fit to print: its
// control characters, and whatever is not text, are spelt out, so that a
// name cannot move the cursor, colour the screen or pass for another line.
func Shown(name string) string {
	q := strconv.QuoteToGraphic(name)
	return strings.ReplaceAll(q[1:len(q)-1], `\"`, `"`)
}

// check refuses a manifest that this release cannot read.
func (m *Manifest) check() error {
	switch {
	case m.Format < 1:
		return refuse("it does not say what form it has")
	case m.Format > Format:
		return refuse("it has form %d, of a later release (%s), and this release reads up to form %d", m.Format, Shown(m.MadeBy), Format)
	case m.Kind != KindOpenCode:
		return refuse("it holds an agent of the kind %q, which this release does not know", m.Kind)
	}
	seen := map[string]bool{}
	for _, p := range m.Parts {
		if _, ok := known[p]; !ok {
			return refuse("it holds a part called %q, which this release does not know", p)
		}
		if seen[p] {
			return refuse("it names the part %q twice", p)
		}
		seen[p] = true
	}
	return nil
}

// Has reports whether the archive holds a part.
func (m *Manifest) Has(part string) bool { return slices.Contains(m.Parts, part) }

// inRepository reports whether a path lies inside a git repository's own
// folder. Such a file is never left out for its size: a repository with
// one of its files missing is broken.
func inRepository(rel string) bool {
	return rel == ".git" || strings.HasPrefix(rel, ".git/") || strings.Contains(rel, "/.git/") || strings.HasSuffix(rel, "/.git")
}

// inboxName reports whether a name is one the bridge gives a file in the
// inbox: one name, with nothing in it that a shell or a path could take
// amiss.
func inboxName(name string) bool {
	if name == "" || len(name) > 255 || name[0] == '.' || name[0] == '-' {
		return false
	}
	for _, r := range name {
		if r == '/' || r < ' ' || r == 0x7f || r == '\\' || r == 0xFFFD {
			return false
		}
	}
	return true
}

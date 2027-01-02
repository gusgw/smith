package bridge

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"smith/internal/khproto"
)

// Pending is a permission request or question posted to the room and not
// yet settled, or the bridge's own question about a backlog of held
// messages. It survives restarts, so that silence never approves and a
// code stays answerable.
type Pending struct {
	Code      string     `json:"code"`
	Kind      string     `json:"kind"` // "permission", "question" or "backlog"
	RequestID string     `json:"request_id"`
	Room      string     `json:"room"`
	Posted    string     `json:"posted,omitempty"` // the room event of the request
	Summary   string     `json:"summary"`
	Created   time.Time  `json:"created"`
	Reminded  int        `json:"reminded"`
	Questions []Question `json:"questions,omitempty"`
	// PollSecret is what the ids of the request's poll's choices carry,
	// and Poll the poll's event; both are empty until a poll is posted.
	PollSecret string `json:"poll_secret,omitempty"`
	Poll       string `json:"poll,omitempty"`
}

// Allowed is a command allowed with "run CODE" until the box stops, for 12
// hours at most.
type Allowed struct {
	Command string    `json:"command"`
	Until   time.Time `json:"until"`
}

// HeldMessage is a message kept back, with the text it will be passed on
// as: the owner's own words, or the bridge's words about a file. One that
// is never a command, such as a file's caption, says so.
type HeldMessage struct {
	khproto.Message
	Text       string `json:"text,omitempty"`
	PromptOnly bool   `json:"prompt_only,omitempty"`
}

// State is the bridge's record, kept in one file written atomically.
type State struct {
	Pending  map[string]*Pending `json:"pending"` // by code
	Used     map[string]bool     `json:"used"`    // every code ever given out
	Allowed  []Allowed           `json:"allowed"`
	LastRoom string              `json:"last_room"`
	// Settled is OpenCode's record of the end of the last run whose
	// answers the bridge has dealt with. Relayed is the last answer that a
	// release up to 0.2.15 passed on, which kept no such record.
	Settled string `json:"settled,omitempty"`
	Relayed string `json:"relayed"`
	// Answered are the owner's newest messages that got a reply, as
	// OpenCode calls them. StandsFor says for which of them the bridge
	// itself prompted the agent, and Woken how often it did so after a
	// restart.
	Answered  []string          `json:"replied_to,omitempty"`
	StandsFor map[string]string `json:"stands_for,omitempty"`
	Woken     map[string]int    `json:"woken,omitempty"`
	// Failed is OpenCode's record of the last failed turn that the owner
	// was told of.
	Failed string `json:"failed,omitempty"`
	// Turn is the owner's latest message. A reply's request id is made from
	// the message its turn answers, asked of the agent, or from this if the
	// agent cannot say.
	Turn string `json:"turn,omitempty"`
	// Sent counts the replies sent since the owner's last message, by a
	// hash of the message answered, their room and text, so that a turn OpenCode resumes after a
	// power cut cannot send one again. No text
	// is kept.
	Sent map[string]int `json:"sent,omitempty"`
	// SentFiles counts the files sent since the owner's last message, in
	// the same way: by a hash of their room and bytes, keeping neither.
	SentFiles map[string]int `json:"sent_files,omitempty"`
	// Alerted records, for each kind of alert, the turn it was last posted
	// for, so that a turn gets one alert of a kind.
	Alerted map[string]string `json:"alerted,omitempty"`
	// Held are the owner's messages kept back as a backlog, in order,
	// until the owner says whether to pass them on, with what the question
	// in the room last said of them. This is the only text of the owner's
	// that the bridge keeps, within the limits MaxHeld and MaxHeldBytes and
	// for BacklogExpiry at most.
	Held      []HeldMessage `json:"held,omitempty"`
	Announced int           `json:"announced,omitempty"`
	// Overflow counts waiting messages dropped because Held was full.
	Overflow int `json:"overflow,omitempty"`
	// JudgeRested is the month, such as 2027-01, for which the room was
	// told that the agent's judge has used up its tokens.
	JudgeRested string `json:"judge_rested,omitempty"`

	path string
}

// LoadState reads the record in dir, or starts an empty one.
func LoadState(dir string) (*State, error) {
	s := &State{Pending: map[string]*Pending{}, Used: map[string]bool{}, path: filepath.Join(dir, "bridge-state.json")}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, err
	}
	if s.Pending == nil {
		s.Pending = map[string]*Pending{}
	}
	if s.Used == nil {
		s.Used = map[string]bool{}
	}
	// A command allowed with "run CODE" lasts until the box stops, and the
	// bridge stops with the box, so a bridge starts with none.
	s.Allowed = nil
	return s, nil
}

// Save writes the record atomically: a crash leaves the old one or the new.
func (s *State) Save() error { return writeRecord(s.path, s) }

// readRecord reads a record into v, and leaves v as it is if there is none.
func readRecord(path string, v any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeRecord(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	// The rename itself lasts through a power cut only once the folder is
	// written to disk.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// backlog finds the question about held messages, if one waits.
func (s *State) backlog() *Pending {
	for _, p := range s.Pending {
		if p.Kind == "backlog" {
			return p
		}
	}
	return nil
}

// byRequest finds the pending entry for a request id.
func (s *State) byRequest(id string) *Pending {
	for _, p := range s.Pending {
		if p.RequestID == id {
			return p
		}
	}
	return nil
}

// allowedCommands returns the commands still allowed with "run CODE".
func (s *State) allowedCommands(now time.Time) []string {
	var out []string
	keep := s.Allowed[:0]
	for _, a := range s.Allowed {
		if now.Before(a.Until) {
			out = append(out, a.Command)
			keep = append(keep, a)
		}
	}
	s.Allowed = keep
	return out
}

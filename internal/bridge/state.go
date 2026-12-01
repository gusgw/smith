package bridge

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Pending is a permission request or question posted to the room and not
// yet settled. It survives restarts, so that silence never approves and a
// code stays answerable.
type Pending struct {
	Code      string     `json:"code"`
	Kind      string     `json:"kind"` // "permission" or "question"
	RequestID string     `json:"request_id"`
	Room      string     `json:"room"`
	Posted    string     `json:"posted,omitempty"` // the room event of the request
	Summary   string     `json:"summary"`
	Created   time.Time  `json:"created"`
	Reminded  int        `json:"reminded"`
	Questions []Question `json:"questions,omitempty"`
}

// Allowed is a command allowed with "run CODE" until the box stops, for 12
// hours at most.
type Allowed struct {
	Command string    `json:"command"`
	Until   time.Time `json:"until"`
}

// State is the bridge's record, kept in one file written atomically.
type State struct {
	Pending  map[string]*Pending `json:"pending"` // by code
	Used     map[string]bool     `json:"used"`    // every code ever given out
	Allowed  []Allowed           `json:"allowed"`
	LastRoom string              `json:"last_room"`
	// Relayed is the last assistant message whose text was passed on
	// because its turn ended without a reply.
	Relayed string `json:"relayed"`
	// Turn is the owner's latest message. A reply's request id is made from
	// the message its turn answers, asked of the agent, or from this if the
	// agent cannot say.
	Turn string `json:"turn,omitempty"`
	// Sent counts the replies sent since the owner's last message, by a
	// hash of their room and text, so that a turn OpenCode resumes after a
	// power cut cannot send one again. No text
	// is kept.
	Sent map[string]int `json:"sent,omitempty"`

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
func (s *State) Save() error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".new"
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
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	// The rename itself lasts through a power cut only once the folder is
	// written to disk.
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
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

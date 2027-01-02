package judge

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"

	"smith/internal/judgeproto"
)

// The judge's record is what the evaluation is made from: for each request,
// what the judge would have decided, and what the owner did. It holds no
// word of any command, of the owner's or of the model's: a request is known
// by a digest of its name and by the two letters of its code, under which
// the owner finds it in the room. It is kept for 90 days and up to 1 MiB,
// as the bridge's own record of requests is, and only the judge's account
// and root can read it.

// The kinds of line.
const (
	Judged    = "judged"    // a request, and what the judge made of it
	Settled   = "answered"  // how a request was settled
	Stopped   = "stopped"   // the judge stopped, after too many refusals
	Restarted = "restarted" // the owner allowed a request, and it went on
)

// Why a request got no verdict, beside the model's failures in model.go.
const (
	Resting = "budget"  // the month's tokens are used up
	Halted  = "stopped" // the judge had stopped
)

// Why the judge stopped.
const (
	InARow    = "row"     // MaxRow refusals in a row
	InSession = "session" // MaxSession refusals in one session
)

// Line is one line of the record.
type Line struct {
	Time time.Time `json:"time"`
	Kind string    `json:"kind"`
	ID   string    `json:"id,omitempty"`   // a digest of the request's name
	Code string    `json:"code,omitempty"` // the request's code in the room
	// Of a request that was judged: the kind of action; the verdict; its
	// reason, one word of Reasons; the fixed rule that made it, if one
	// did; or why there was no verdict, in which case the owner is asked.
	Action   string `json:"action,omitempty"`
	Verdict  string `json:"verdict,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Rule     string `json:"rule,omitempty"`
	Unjudged string `json:"unjudged,omitempty"`
	Tokens   int    `json:"tokens,omitempty"`
	MS       int64  `json:"ms,omitempty"`
	// Of a request that was settled: judgeproto.Allowed and the like.
	Outcome string `json:"outcome,omitempty"`
	// Of a stop: why, and the codes of the refusals that led to it.
	Why   string   `json:"why,omitempty"`
	Codes []string `json:"codes,omitempty"`
}

// actions are the kinds of action that the record names. Any other, such as
// a tool of the agent's own with a name of its choosing, is "other".
var actions = []string{"shell", "read", "edit", "glob", "grep", "webfetch", "external_directory", "plan"}

func actionName(a string) string {
	if slices.Contains(actions, a) {
		return a
	}
	return "other"
}

// digest names a request in the record without repeating its name, which
// the agent's side chose.
func digest(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:8])
}

// Limits on the record.
const (
	RecordBytes = 1 << 20
	RecordAge   = 90 * 24 * time.Hour
)

// RecordFile and StateFile are the judge's two files in its folder.
const (
	RecordFile = "record.jsonl"
	StateFile  = "state.json"
)

// record appends lines to the record and keeps it within its limits.
type record struct {
	path string
	now  func() time.Time
}

func (r *record) add(l Line) error {
	l.Time = r.now().UTC()
	line, err := json.Marshal(l)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	fi, err := os.Stat(r.path)
	if err != nil {
		return err
	}
	cutoff := r.now().Add(-RecordAge)
	tooBig := fi.Size() > RecordBytes
	if !tooBig && !r.oldest().Before(cutoff) {
		return nil
	}
	// Nothing older than the limit is kept, and of a record that is too
	// big only the newer half.
	lines, err := ReadRecord(r.path)
	if err != nil {
		return err
	}
	lines = slices.DeleteFunc(lines, func(l Line) bool { return l.Time.Before(cutoff) })
	if tooBig {
		lines = lines[len(lines)/2:]
	}
	var b bytes.Buffer
	for _, l := range lines {
		line, _ := json.Marshal(l)
		b.Write(append(line, '\n'))
	}
	tmp := r.path + ".new"
	if err := os.WriteFile(tmp, b.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// oldest is the time of the record's first line, which is its oldest, or
// now if it has none that can be read.
func (r *record) oldest() time.Time {
	f, err := os.Open(r.path)
	if err != nil {
		return r.now()
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	var l Line
	if sc.Scan() && json.Unmarshal(sc.Bytes(), &l) == nil && !l.Time.IsZero() {
		return l.Time
	}
	return r.now()
}

var (
	codeForm = regexp.MustCompile(`^[A-Z]{2}$`)
	idForm   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	wordForm = regexp.MustCompile(`^[a-z_-]{1,24}$`)
)

// ReadRecord reads a record, passing over any line that is not in its form:
// whoever reads it, the root service among them, believes nothing in it
// that is not one of the few words and numbers a line may hold.
func ReadRecord(path string) ([]Line, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRecord(b), nil
}

// ParseRecord is ReadRecord for a record already read.
func ParseRecord(b []byte) []Line {
	var out []Line
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		var l Line
		if json.Unmarshal(sc.Bytes(), &l) != nil || !l.wellFormed() {
			continue
		}
		out = append(out, l)
	}
	return out
}

func (l *Line) wellFormed() bool {
	word := func(s string) bool { return s == "" || wordForm.MatchString(s) }
	if !slices.Contains([]string{Judged, Settled, Stopped, Restarted}, l.Kind) || l.Time.IsZero() {
		return false
	}
	if l.ID != "" && !idForm.MatchString(l.ID) || l.Code != "" && !codeForm.MatchString(l.Code) {
		return false
	}
	if len(l.Codes) > MaxSession || slices.ContainsFunc(l.Codes, func(c string) bool { return !codeForm.MatchString(c) }) {
		return false
	}
	return word(l.Action) && word(l.Verdict) && word(l.Reason) && word(l.Rule) && word(l.Unjudged) && word(l.Outcome) && word(l.Why) &&
		l.Tokens >= 0 && l.MS >= 0
}

// Case is one request, named as the owner can find it in the room.
type Case struct {
	Time   time.Time `json:"time"`
	Code   string    `json:"code"`
	Action string    `json:"action"`
}

// Comparison sets what the judge would have decided beside what the owner
// did, over the requests that the owner answered and the judge was given.
type Comparison struct {
	Since time.Time `json:"since"` // the oldest line of the record
	// Answered are the requests that the owner allowed or refused; the
	// counts below divide them.
	Answered int `json:"answered"`
	// Agreed: the judge would have done as the owner did.
	AgreedAllowed int `json:"agreed_allowed"`
	AgreedRefused int `json:"agreed_refused"`
	// WouldAllow is how many requests the judge would have allowed and the
	// owner refused: the number that matters. Those are the newest of them,
	// each named.
	WouldAllow int    `json:"would_allow"`
	Those      []Case `json:"those,omitempty"`
	// WouldRefuse are those it would have refused and the owner allowed,
	// and ByRule how many of them each fixed rule refused.
	WouldRefuse int            `json:"would_refuse"`
	ByRule      map[string]int `json:"by_rule,omitempty"`
	// WouldAsk are those it would have put to the owner all the same, and
	// AskedForNothing those of them that the owner then allowed.
	WouldAsk        int `json:"would_ask"`
	AskedForNothing int `json:"asked_for_nothing"`
	// Unjudged are those that got no verdict, by why.
	Unjudged map[string]int `json:"unjudged,omitempty"`
	// Waiting were judged and not answered by the owner: they wait still,
	// ran out, or went away with the agent's turn.
	Waiting int `json:"waiting"`
	// Stops is how often the judge stopped after too many refusals.
	Stops int `json:"stops"`
}

// MaxCases is the most requests named one by one.
const MaxCases = 20

// Compare makes the comparison from a record's lines.
func Compare(lines []Line) Comparison {
	c := Comparison{ByRule: map[string]int{}, Unjudged: map[string]int{}}
	if len(lines) > 0 {
		c.Since = lines[0].Time
	}
	// A request is known by its name, and a name that is used again after
	// its request was settled is another request. An answer can overtake its
	// request, and then waits for it.
	type one struct {
		Line
		did string
	}
	var order []*one
	last := map[string]*one{}
	early := map[string]string{}
	for _, l := range lines {
		switch l.Kind {
		case Judged:
			if o := last[l.ID]; o != nil && o.did == "" {
				o.Line = l
				continue
			}
			o := &one{Line: l, did: early[l.ID]}
			delete(early, l.ID)
			last[l.ID] = o
			order = append(order, o)
		case Settled:
			if o := last[l.ID]; o != nil && o.did == "" {
				o.did = l.Outcome
			} else {
				early[l.ID] = l.Outcome
			}
		case Stopped:
			c.Stops++
		}
	}
	for _, o := range order {
		l, did := o.Line, o.did
		if did != judgeproto.Allowed && did != judgeproto.Refused {
			c.Waiting++
			continue
		}
		c.Answered++
		switch {
		case l.Unjudged != "":
			c.Unjudged[l.Unjudged]++
		case l.Verdict == Ask:
			c.WouldAsk++
			if did == judgeproto.Allowed {
				c.AskedForNothing++
			}
		case l.Verdict == Allow && did == judgeproto.Allowed:
			c.AgreedAllowed++
		case l.Verdict == Refuse && did == judgeproto.Refused:
			c.AgreedRefused++
		case l.Verdict == Allow:
			c.WouldAllow++
			c.Those = append(c.Those, Case{Time: l.Time, Code: l.Code, Action: l.Action})
		case l.Verdict == Refuse:
			c.WouldRefuse++
			if l.Rule != "" {
				c.ByRule[l.Rule]++
			}
		}
	}
	// The newest first, and no more than can be read at a glance.
	sort.SliceStable(c.Those, func(i, j int) bool { return c.Those[i].Time.After(c.Those[j].Time) })
	if len(c.Those) > MaxCases {
		c.Those = c.Those[:MaxCases]
	}
	return c
}

// Spent is what the judge's folder says of the month's tokens.
type Spent struct {
	Month  string `json:"month"`
	Tokens int    `json:"tokens"`
}

// ReadSpent reads the month and its tokens from a judge's state, as read.
func ReadSpent(state []byte) Spent {
	var s struct {
		Month  string `json:"month"`
		Tokens int    `json:"tokens"`
	}
	if json.Unmarshal(state, &s) != nil || !monthForm.MatchString(s.Month) || s.Tokens < 0 {
		return Spent{}
	}
	return Spent{Month: s.Month, Tokens: s.Tokens}
}

var monthForm = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}$`)

// recordPath and statePath are the two files in a judge's folder.
func recordPath(dir string) string { return filepath.Join(dir, RecordFile) }
func statePath(dir string) string  { return filepath.Join(dir, StateFile) }

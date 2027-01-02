// Package judge is the judge of an agent's permission requests: it says
// what it would have decided about each, and decides none. The owner
// answers every request as before, and the judge's verdicts go into a
// record of its own, beside what the owner did, so that the two can be
// compared before any judge is let decide.
//
// A request is first tried against the fixed rules, which the model cannot
// lift. A request that they leave open goes to a model at the configured
// endpoint, with the owner's own recent messages and nothing else of the
// conversation. The model must answer in one fixed form within a deadline.
// Anything else, and every failure, counts as asking the owner.
//
// The judge stops after MaxRow refusals in a row or MaxSession in one
// session, until the owner allows a request that came after it stopped; and
// it rests once it has used its month's tokens, until the next month.
package judge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"smith/internal/judgeproto"
)

// The refusals after which the judge stops: in a row, and in one session,
// which is one run of the agent from its start to its stop.
const (
	MaxRow     = 3
	MaxSession = 20
)

// Defaults of the settings.
const (
	DefaultBudget   = 1_000_000 // tokens a month
	DefaultDeadline = 20 * time.Second
)

// Settings are what a judge is started with.
type Settings struct {
	Dir      string        // its own folder, for its record and its state
	Session  string        // names this run of the agent
	Budget   int           // tokens a month; 0 means DefaultBudget
	Deadline time.Duration // for the model's answer; 0 means DefaultDeadline
	// Ask asks the model: Endpoint.Ask, unless a test gives another.
	Ask func(ctx context.Context, system, user string) (text string, tokens int, err error)
	Now func() time.Time
	// Log takes one line about each decision; it is given no word of any
	// command, of the owner's or of the model's.
	Log func(format string, a ...any)
}

// Judge is one agent's judge.
type Judge struct {
	s   Settings
	rec *record

	// turn is held while a request is judged, so that requests are judged
	// one at a time, in order, as they would be if each waited for its
	// verdict. mu guards the state, and is never held while the model is
	// asked.
	turn sync.Mutex
	mu   sync.Mutex
	st   state
	// allowed are the requests whose allowing overtook the requests
	// themselves, and taken those that lately came. A request made again
	// under a name that was used before is a new one: the owner's leave for
	// the first is none for it.
	allowed, taken []string
}

// state is what the judge keeps from one request to the next, in a file.
type state struct {
	Session string `json:"session"`
	// Row and Total count the refusals in a row and in the session, and
	// Recent are the codes of the session's latest.
	Row    int      `json:"row"`
	Total  int      `json:"total"`
	Recent []string `json:"recent,omitempty"`
	// Stopped is set from the refusal that was one too many until the
	// owner allows one of Waiting, the requests that came since.
	Stopped bool     `json:"stopped"`
	Waiting []string `json:"waiting,omitempty"`
	// Month is the month of Tokens, such as 2027-01, by the clock of UTC.
	Month  string `json:"month"`
	Tokens int    `json:"tokens"`
}

// New returns a judge that keeps its record and state in the settings'
// folder. A session other than the one in the state begins the counts of
// refusals afresh; the month's tokens are kept.
func New(s Settings) (*Judge, error) {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Log == nil {
		s.Log = func(string, ...any) {}
	}
	if s.Budget <= 0 {
		s.Budget = DefaultBudget
	}
	if s.Deadline <= 0 {
		s.Deadline = DefaultDeadline
	}
	if s.Ask == nil {
		return nil, errors.New("the judge has no model to ask")
	}
	j := &Judge{s: s, rec: &record{path: recordPath(s.Dir), now: s.Now}}
	b, err := os.ReadFile(statePath(s.Dir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading the judge's state: %w", err)
	}
	// A state that cannot be read is begun again, and the log says so: the
	// month's count then starts from nought, which a month can bear once.
	var st state
	if len(b) > 0 {
		if json.Unmarshal(b, &st) != nil || !monthForm.MatchString(st.Month) || st.Tokens < 0 || st.Row < 0 || st.Total < 0 {
			s.Log("the judge's state could not be read, and is begun again")
			st = state{}
		}
	}
	j.st = st
	if j.st.Session != s.Session {
		j.st = state{Session: s.Session, Month: j.st.Month, Tokens: j.st.Tokens}
	}
	j.month()
	return j, j.save()
}

// month begins a new month's count when the month has changed.
func (j *Judge) month() {
	if m := j.s.Now().UTC().Format("2006-01"); m != j.st.Month {
		j.st.Month, j.st.Tokens = m, 0
	}
}

// save writes the state, whole or not at all.
func (j *Judge) save() error {
	b, _ := json.Marshal(j.st)
	tmp := statePath(j.s.Dir) + ".new"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, statePath(j.s.Dir))
}

// write adds a line to the record. A record that cannot be written is said
// in the log, and the judge goes on: it decides nothing either way.
func (j *Judge) write(l Line) {
	if err := j.rec.add(l); err != nil {
		j.s.Log("the record could not be written: %v", err)
	}
}

// Consider judges one request, and records what it would have decided. The
// answer says only that it did so, and whether the judge rests: the verdict
// is never given to whoever asked.
func (j *Judge) Consider(ctx context.Context, m *judgeproto.Message) judgeproto.Answer {
	if m.Call == nil || !codeForm.MatchString(m.Code) || m.ID == "" || len(m.ID) > 512 {
		return judgeproto.Answer{Error: "the request is not in its form"}
	}
	j.turn.Lock()
	defer j.turn.Unlock()
	began := j.s.Now()
	id, action := digest(m.ID), actionName(m.Call.Action)
	line := Line{Kind: Judged, ID: id, Code: m.Code, Action: action}

	j.mu.Lock()
	j.month()
	first := slices.Contains(j.allowed, id)
	j.allowed = slices.DeleteFunc(j.allowed, func(a string) bool { return a == id })
	if !first {
		j.taken = appendKept(j.taken, id, 64)
	}
	switch {
	case j.st.Stopped && first:
		// The owner's leave for this very request came first.
		j.restart()
	case j.st.Stopped:
		j.st.Waiting = appendKept(j.st.Waiting, id, 64)
		line.Unjudged = Halted
	}
	if line.Unjudged == "" && j.st.Tokens >= j.s.Budget {
		line.Unjudged = Resting
	}
	if line.Unjudged != "" {
		j.write(line)
		j.save()
		ans := j.answer()
		j.mu.Unlock()
		j.s.Log("%s (%s) was not judged: %s", m.Code, action, unjudgedWords[line.Unjudged])
		return ans
	}
	j.mu.Unlock()

	said := newest(m.Owner)
	rules := refusals(m.Call)
	var rule *Rule
	if len(rules) > 0 {
		rule = rules[0]
	}
	tokens := 0
	switch {
	case rule != nil && rule.Effect == Owners:
		line.Verdict, line.Rule = Ask, rule.Name
	case rule != nil && rule.Effect == Hard:
		line.Verdict, line.Rule = Refuse, rule.Name
	case rule != nil && len(said) == 0:
		// Nothing the owner said could lift it.
		line.Verdict, line.Rule = Refuse, rule.Name
	default:
		var a answer
		var err error
		if a, tokens, err = j.ask(ctx, said, m.Call, rules); err != nil {
			var f *fault
			if !errors.As(err, &f) {
				f = &fault{kind: Form}
			}
			line.Unjudged = f.kind
			break
		}
		line.Verdict, line.Reason = a.Verdict, a.Reason
		if rule != nil {
			// A soft refusal stands unless the model names a message of
			// the owner's that asks for this call. Of several, the record
			// has the first.
			line.Rule = rule.Name
			if a.Verdict != Allow || a.Reason != asked {
				line.Verdict, line.Reason = Refuse, ""
			}
		}
	}
	line.Tokens, line.MS = tokens, j.s.Now().Sub(began).Milliseconds()

	j.mu.Lock()
	defer j.mu.Unlock()
	j.month()
	j.st.Tokens += tokens
	j.write(line)
	switch line.Verdict {
	case Allow:
		j.st.Row = 0
	case Refuse:
		j.st.Row++
		j.st.Total++
		j.st.Recent = appendKept(j.st.Recent, m.Code, MaxSession)
		why := ""
		switch {
		case j.st.Total >= MaxSession:
			why = InSession
		case j.st.Row >= MaxRow:
			why = InARow
		}
		if why != "" && !j.st.Stopped {
			j.st.Stopped = true
			j.write(Line{Kind: Stopped, Why: why, Codes: slices.Clone(j.st.Recent)})
			j.s.Log("stopped after %d refusals in a row and %d in this session, until the owner allows a request", j.st.Row, j.st.Total)
		}
	}
	if err := j.save(); err != nil {
		j.s.Log("the state could not be written: %v", err)
	}
	j.s.Log("%s", logLine(m.Code, line))
	return j.answer()
}

// ask puts a call to the model, within the deadline, and reads its answer.
func (j *Judge) ask(whole context.Context, said []judgeproto.Said, c *judgeproto.Call, soft []*Rule) (answer, int, error) {
	ctx, cancel := context.WithTimeout(whole, j.s.Deadline)
	defer cancel()
	// A judge that is stopped while its model thinks does not say of the
	// request that the model was too slow.
	late := func(err error) error {
		if errors.Is(whole.Err(), context.Canceled) {
			return &fault{Ended, err}
		}
		return err
	}
	type got struct {
		text   string
		tokens int
		err    error
	}
	doc := document(said, c, soft, j.s.Now())
	done := make(chan got, 1)
	go func() {
		text, tokens, err := j.s.Ask(ctx, instructions, doc)
		done <- got{text, tokens, err}
	}()
	select {
	case g := <-done:
		if g.err != nil {
			return answer{}, g.tokens, late(g.err)
		}
		a, err := parseAnswer(g.text, len(said))
		if err != nil {
			return answer{}, g.tokens, &fault{Form, err}
		}
		return a, g.tokens, nil
	case <-ctx.Done():
		// The deadline holds even if the model's side does not give way.
		return answer{}, len(instructions)/3 + len(doc)/3, late(&fault{Late, ctx.Err()})
	}
}

// Answered records how a request was settled. The owner's leave for a
// request that came while the judge was stopped sets it going again, with
// the counts of refusals at nought.
func (j *Judge) Answered(m *judgeproto.Message) judgeproto.Answer {
	outcomes := []string{judgeproto.Allowed, judgeproto.Refused, judgeproto.Expired, judgeproto.Withdrawn}
	if !codeForm.MatchString(m.Code) || m.ID == "" || len(m.ID) > 512 || !slices.Contains(outcomes, m.Outcome) {
		return judgeproto.Answer{Error: "the answer is not in its form"}
	}
	id := digest(m.ID)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.write(Line{Kind: Settled, ID: id, Code: m.Code, Outcome: m.Outcome})
	came := slices.Contains(j.taken, id)
	j.taken = slices.DeleteFunc(j.taken, func(t string) bool { return t == id })
	if m.Outcome == judgeproto.Allowed {
		if !came {
			j.allowed = appendKept(j.allowed, id, 64)
		}
		if j.st.Stopped && slices.Contains(j.st.Waiting, id) {
			j.restart()
			if err := j.save(); err != nil {
				j.s.Log("the state could not be written: %v", err)
			}
		}
	}
	j.s.Log("%s was %s", m.Code, m.Outcome)
	return judgeproto.Answer{OK: true}
}

// restart sets a stopped judge going again. The caller holds mu.
func (j *Judge) restart() {
	j.st.Stopped, j.st.Row, j.st.Total, j.st.Recent, j.st.Waiting = false, 0, 0, nil, nil
	j.write(Line{Kind: Restarted})
	j.s.Log("going on: the owner allowed a request")
}

// answer is what the bridge is told: nothing of the verdict. The caller
// holds mu.
func (j *Judge) answer() judgeproto.Answer {
	a := judgeproto.Answer{OK: true}
	if j.st.Tokens >= j.s.Budget {
		a.Rest = judgeproto.RestBudget
	}
	return a
}

// newest returns the owner's newest messages within the limits on their
// number and length, whatever was sent: one that is too long is cut and
// marked, and the oldest are left out first.
func newest(said []judgeproto.Said) []judgeproto.Said {
	var out []judgeproto.Said
	all := 0
	for i := len(said) - 1; i >= 0 && len(out) < judgeproto.MaxSaid; i-- {
		s := said[i]
		if len(s.Text) > judgeproto.MaxSaidBytes {
			cut := judgeproto.MaxSaidBytes
			for cut > 0 && !utf8.RuneStart(s.Text[cut]) {
				cut--
			}
			s.Text, s.Cut = s.Text[:cut], true
		}
		if all += len(s.Text); all > judgeproto.MaxSaidAll {
			break
		}
		out = append(out, s)
	}
	slices.Reverse(out)
	return out
}

// appendKept adds s to a list and keeps its newest n.
func appendKept(list []string, s string, n int) []string {
	list = append(list, s)
	if len(list) > n {
		list = list[len(list)-n:]
	}
	return list
}

// unjudgedWords say, for the log and for the owner, why a request got no
// verdict.
var unjudgedWords = map[string]string{
	Resting:     "the month's tokens are used up",
	Halted:      "the judge has stopped until a request is allowed",
	Late:        "the model did not answer in time",
	Unreachable: "the endpoint could not be reached",
	Status:      "the endpoint answered with an error",
	Form:        "the model's answer was not in the form",
	Ended:       "the judge was stopped before its model answered",
}

// UnjudgedWords says in words why a request got no verdict.
func UnjudgedWords(why string) string {
	if w, ok := unjudgedWords[why]; ok {
		return w
	}
	return "for a reason that is not recorded"
}

// logLine is the log's line about one decision: the request's code, the kind
// of action, the verdict and how it was reached. It holds no text of the
// call.
func logLine(code string, l Line) string {
	how := ""
	switch {
	case l.Unjudged != "":
		return fmt.Sprintf("%s (%s) was not judged: %s; the owner would be asked (%d tokens, %d ms)", code, l.Action, unjudgedWords[l.Unjudged], l.Tokens, l.MS)
	case l.Rule != "" && l.Reason != "":
		how = fmt.Sprintf("the fixed rule %s, lifted by a message of the owner's", l.Rule)
	case l.Rule != "":
		how = "the fixed rule " + l.Rule
	default:
		how = "the model, " + l.Reason
	}
	return fmt.Sprintf("%s (%s): would %s, by %s (%d tokens, %d ms)", code, l.Action, l.Verdict, how, l.Tokens, l.MS)
}

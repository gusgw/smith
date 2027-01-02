package bridge

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"smith/internal/judgeproto"
	"smith/internal/khproto"
)

// An agent may have a judge, a program of its own beside the bridge, which
// records what it would have decided about each permission request. It
// decides nothing: every request is put to the owner exactly as it is
// without a judge, and no sooner or later. The bridge tells the judge of a
// request as it posts it, and later how it was settled. It is never told a
// verdict, so there is none that it could act on: the judge keeps its
// verdicts, beside the owner's answers, in a record of its own.
//
// The judge is given the owner's own typed messages to the agent, and the
// call that waits. It is given nothing else of the conversation: no tool's
// result, none of the agent's words but the call's, no file's content, no
// caption and nothing that a machine heard in a recording.

// SaidAge is how long a message of the owner's is passed on to the judge:
// as long as a command allowed with "run CODE" stays allowed.
var SaidAge = RunAllowance

// JudgeWait is how long the bridge waits for the judge to take a request,
// if the settings give no other time: longer than the longest deadline that
// can be set for its model, since requests are judged one after another.
// Nothing else waits for it.
const JudgeWait = 10 * time.Minute

// said is one message that the owner typed to the agent, kept in memory
// alone, for the judge.
type said struct {
	event string
	judgeproto.Said
}

// noteSaid keeps a message of the owner's that is passed to the agent.
func (b *Bridge) noteSaid(event, text string) {
	if b.cfg.JudgeSocket == "" {
		return
	}
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	s := said{event, judgeproto.Said{At: b.cfg.Now().UnixMilli(), Text: text}}
	if len(text) > judgeproto.MaxSaidBytes {
		s.Text, s.Cut = cutTo(text, judgeproto.MaxSaidBytes), true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, old := range b.said {
		if old.event == event {
			return // a message that is delivered again
		}
	}
	b.said = append(b.said, s)
	if len(b.said) > judgeproto.MaxSaid {
		b.said = b.said[len(b.said)-judgeproto.MaxSaid:]
	}
}

// saidLately returns the owner's newest messages, oldest first, within the
// limits on their age, their number and their length together.
func (b *Bridge) saidLately() []judgeproto.Said {
	since := b.cfg.Now().Add(-SaidAge).UnixMilli()
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.said) > 0 && b.said[0].At < since {
		b.said = b.said[1:]
	}
	first, all := len(b.said), 0
	for first > 0 && all+len(b.said[first-1].Text) <= judgeproto.MaxSaidAll {
		first--
		all += len(b.said[first].Text)
	}
	var out []judgeproto.Said
	for _, s := range b.said[first:] {
		out = append(out, s.Said)
	}
	return out
}

// cutTo is the beginning of s, of at most n bytes, ending between characters.
func cutTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// judgeCall is a request as the judge is given it: what the agent wants to
// do, in the agent's own words, with where each of its paths lies. Of an
// edit it names the files and says how much changes, and leaves out what
// is written, which can be anything the agent has read. A plan is passed on
// by its kind alone: it is the agent's own words, and the owner's to
// approve. So is a call of a tool that the bridge does not know: what that
// is given may be the text of a file. A call too long to pass on whole is
// cut and marked, and the judge then judges nothing of it.
func (b *Bridge) judgeCall(r Request) *judgeproto.Call {
	c := &judgeproto.Call{Action: r.Action, Home: filepath.Clean(b.cfg.Directory)}
	if r.Action == "plan" {
		return c
	}
	if r.Opaque {
		c.Withheld = true
		return c
	}
	// full reports whether a list has all it may hold: the whole message
	// must stay one that the judge reads.
	full := func(n int) bool {
		if n >= judgeproto.MaxList {
			c.Cut = true
		}
		return n >= judgeproto.MaxList
	}
	left := judgeproto.MaxCall
	take := func(s string) string {
		if len(s) > left {
			s, c.Cut = cutTo(s, left), true
		}
		left -= len(s)
		return s
	}
	c.Command = take(r.Command)
	// What needs permission is passed on unless it is the command again.
	if len(r.Resources) != 1 || r.Resources[0] != r.Command {
		for _, res := range r.Resources {
			if full(len(c.Parts)) {
				break
			}
			c.Parts = append(c.Parts, take(res))
		}
	}
	folders := b.folders()
	for _, p := range r.Paths {
		if full(len(c.Paths)) {
			break
		}
		if p != "" {
			whole := b.abs(p)
			c.Paths = append(c.Paths, judgeproto.Path{Path: take(p), Whole: take(whole), Lies: lies(folders, whole)})
		}
	}
	if r.Folder != "" {
		c.Folder = take(b.abs(r.Folder))
	}
	for _, ch := range r.Changes {
		if full(len(c.Edits)) {
			break
		}
		c.Edits = append(c.Edits, judgeproto.Edit{Path: take(ch.Path), Status: ch.Status, Added: ch.Additions, Removed: ch.Deletions})
	}
	return c
}

// lies says where a whole path lies among the granted folders, of which
// the first is the agent's own.
func lies(folders []folder, path string) string {
	in := holder(folders, path)
	switch {
	case in == nil:
		return judgeproto.Outside
	case in.readOnly:
		return judgeproto.InReadOnly
	case in == &folders[0]:
		return judgeproto.InOwnFolder
	}
	return judgeproto.InGranted
}

// consult gives the judge a request that is being put to the owner. It
// returns at once: the request is posted to the room no later for it.
func (b *Bridge) consult(p *Pending, r Request) {
	if b.cfg.JudgeSocket == "" || p.Kind != "permission" {
		return
	}
	m := judgeproto.Message{Op: judgeproto.Consider, ID: p.RequestID, Code: p.Code, Owner: b.saidLately(), Call: b.judgeCall(r)}
	b.judging.Add(1)
	go func() {
		defer b.judging.Done()
		wait := b.cfg.JudgeWait
		if wait <= 0 {
			wait = JudgeWait
		}
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		a, err := judgeproto.Exchange(ctx, b.cfg.JudgeSocket, m)
		if err != nil {
			log.Printf("the judge did not take the request %s: %v", p.Code, err)
			return
		}
		if a.Rest == judgeproto.RestBudget {
			b.judgeRests(ctx)
		}
	}()
}

// tellJudge tells the judge how a request was settled, for its record.
func (b *Bridge) tellJudge(p *Pending, outcome string) {
	if b.cfg.JudgeSocket == "" || p.Kind != "permission" {
		return
	}
	m := judgeproto.Message{Op: judgeproto.Answered, ID: p.RequestID, Code: p.Code, Outcome: ownersAnswer(outcome)}
	b.judging.Add(1)
	go func() {
		defer b.judging.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := judgeproto.Exchange(ctx, b.cfg.JudgeSocket, m); err != nil {
			log.Printf("the judge was not told how %s was settled: %v", p.Code, err)
		}
	}()
}

// ownersAnswer is how a request was settled, as the judge needs to know it:
// whether the owner allowed it or refused it, nobody answered, or it went
// away without an answer of its own, as when it was refused together with
// another or the agent's turn was stopped.
func ownersAnswer(outcome string) string {
	switch {
	case strings.HasPrefix(outcome, "allowed "):
		return judgeproto.Allowed
	case outcome == "refused":
		return judgeproto.Refused
	case strings.HasPrefix(outcome, "expired "):
		return judgeproto.Expired
	}
	return judgeproto.Withdrawn
}

// judgeRests says once in the room, for each month, that the judge has
// used up its tokens and rests until the next. The month is by the bridge's
// own clock, and of UTC as the judge's is: a judge that lies can have this
// said once a month and no more.
func (b *Bridge) judgeRests(ctx context.Context) {
	month := b.cfg.Now().UTC().Format("2006-01")
	b.mu.Lock()
	told := b.state.JudgeRested == month || b.resting == month
	b.resting = month
	b.mu.Unlock()
	if told {
		return
	}
	_, err := b.send(ctx, khproto.Send{Request: "judge-rests-" + month, Body: fmt.Sprintf(
		"The judge has used up its tokens for this month, and rests until the next. It only records what it would have decided, "+
			"so nothing changes for you: every request comes to you, as before. To see what it has recorded, run %s judge %s at the terminal.",
		b.cfg.Command, b.cfg.Agent)})
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		// It is said when the judge next reports that it rests.
		b.resting = ""
		log.Printf("saying that the judge rests: %v", err)
		return
	}
	b.state.JudgeRested = month
	b.state.Save()
}

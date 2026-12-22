package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"smith/internal/khproto"
)

// vote delivers the owner's vote, as the key holder passes it on: the
// content as Element sends it, and the choices read from inside it.
func (r *rig) vote(t *testing.T, waited time.Duration, ids ...string) {
	t.Helper()
	r.n++
	content, _ := json.Marshal(map[string]any{
		"org.matrix.msc3381.poll.response": map[string]any{"answers": ids},
		"m.relates_to":                     map[string]any{"rel_type": "m.reference", "event_id": "$anything"},
	})
	m := &khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$in%d", r.n), Sender: "@o:x", Device: "D", Trust: "verified",
		TS: r.now.Add(-waited).UnixMilli(), Content: content, Vote: append([]string{}, ids...)}
	if err := r.b.HandleMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.b.setUnacked(false)
}

func (r *rig) lastPoll(t *testing.T) khproto.SendPoll {
	t.Helper()
	r.room.mu.Lock()
	defer r.room.mu.Unlock()
	if len(r.room.polls) == 0 {
		t.Fatal("no poll was posted")
	}
	return r.room.polls[len(r.room.polls)-1]
}

func (r *rig) endsOf(poll string) []khproto.EndPoll {
	r.room.mu.Lock()
	defer r.room.mu.Unlock()
	var out []khproto.EndPoll
	for _, e := range r.room.ends {
		if e.Poll == poll {
			out = append(out, e)
		}
	}
	return out
}

// idFor is the id of the poll's choice that the typed answer would begin
// with.
func idFor(t *testing.T, p khproto.SendPoll, verb string) string {
	t.Helper()
	for _, a := range p.Answers {
		if strings.HasSuffix(a.ID, "-"+verb) {
			return a.ID
		}
	}
	t.Fatalf("the poll offers no %q: %+v", verb, p.Answers)
	return ""
}

var secretRe = regexp.MustCompile(`^[0-9a-f]{32}-`)

// A permission request is followed by a poll whose choices are its typed
// answers. Each choice's id carries a long random secret, which the
// homeserver never sees in a request id. A vote allows once, as "yes CODE"
// does, ends the poll and updates the request, and never reaches the agent.
func TestAPollAnswersAPermissionRequest(t *testing.T) {
	r := newRig(t)
	r.say(t, "push it")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push --force"}})
	p := r.lastPoll(t)
	var texts []string
	for _, a := range p.Answers {
		if !secretRe.MatchString(a.ID) || a.ID[:32] != p.Answers[0].ID[:32] {
			t.Fatalf("a choice's id: %q", a.ID)
		}
		texts = append(texts, a.Text)
	}
	if p.Question != "Permission "+code+": shell git push --force" || p.Room != "!r:x" ||
		!slices.Equal(texts, []string{"Allow once", "Allow this command until the box stops", "Refuse"}) ||
		strings.Contains(p.Request, p.Answers[0].ID[:32]) || !strings.Contains(p.Body, "answer as the request says") {
		t.Fatalf("the poll: %+v", p)
	}
	// The request's own message keeps the typed answers.
	if !strings.Contains(r.room.sends[len(r.room.sends)-1].Body, `Answer "yes `+code+`"`) {
		t.Fatalf("the request: %q", r.room.last().Body)
	}
	r.vote(t, 0, idFor(t, p, "yes"))
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatalf("allowed %v", r.agent.allowed)
	}
	if edit := r.room.last(); edit.Replaces == "" || !strings.HasSuffix(edit.Body, "allowed once.") {
		t.Fatalf("no update: %+v", edit)
	}
	if ends := r.endsOf("$out2"); len(ends) != 1 || !strings.HasSuffix(ends[0].Body, "allowed once.") ||
		strings.Contains(ends[0].Request, p.Answers[0].ID[:32]) {
		t.Fatalf("the poll's end: %+v (polls posted as %v)", r.room.ends, r.room.ids)
	}
	r.vote(t, 0, idFor(t, p, "no"))
	if got := r.room.last().Body; got != "That poll's request is no longer waiting." {
		t.Fatalf("a second vote: %q", got)
	}
	if len(r.agent.prompts) != 1 || len(r.agent.refused) != 0 {
		t.Fatalf("a vote reached the agent: %v, refused %v", r.agent.texts, r.agent.refused)
	}
}

// "run" is offered only for a single command, as typed; a vote cannot
// make it apply to anything else, nor can a choice the poll never offered.
func TestAPollOffersOnlyWhatTheTypedAnswersAllow(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "edit", Resources: []string{"notes.txt"}})
	p := r.lastPoll(t)
	if len(p.Answers) != 2 || p.Answers[0].Text != "Allow once" || p.Answers[1].Text != "Refuse" {
		t.Fatalf("the choices: %+v", p.Answers)
	}
	secret := p.Answers[0].ID[:32]
	r.vote(t, 0, secret+"-run")
	if !strings.HasPrefix(r.room.last().Body, "run applies only to a single command") {
		t.Fatalf("run on an edit: %q", r.room.last().Body)
	}
	for _, verb := range []string{"always", "cancel", "1", "", "yes-no"} {
		r.vote(t, 0, secret+"-"+verb)
		if got := r.room.last().Body; got != "That choice does not answer "+code+"." {
			t.Fatalf("the choice %q: %q", verb, got)
		}
	}
	if len(r.agent.allowed) != 0 || len(r.agent.refused) != 0 || len(r.b.state.Pending) != 1 {
		t.Fatalf("allowed %v, refused %v, pending %d", r.agent.allowed, r.agent.refused, len(r.b.state.Pending))
	}
	r.vote(t, 0, idFor(t, p, "no"))
	if r.agent.refused["per1"] != "The owner refused." {
		t.Fatalf("refused %v", r.agent.refused)
	}
}

// Only the secret of a waiting request answers it: a guessed or altered
// one, another request's, a vote of two choices or of none, all approve
// nothing and never reach the agent.
func TestAVoteApprovesOnlyWithItsRequestsSecret(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"ls"}})
	first := r.lastPoll(t)
	r.ask(t, Request{ID: "per2", Kind: "permission", Action: "shell", Resources: []string{"rm -rf build"}})
	second := r.lastPoll(t)
	yes := idFor(t, first, "yes")
	altered := strings.ToUpper(yes[:32]) + yes[32:]
	for _, ids := range [][]string{
		{strings.Repeat("0", 32) + "-yes"}, {altered}, {yes[1:]}, {"yes"}, {yes, idFor(t, second, "yes")}, {},
	} {
		r.vote(t, 0, ids...)
	}
	if len(r.agent.allowed) != 0 || len(r.agent.prompts) != 1 || len(r.b.state.Pending) != 2 {
		t.Fatalf("allowed %v, prompts %v, pending %d", r.agent.allowed, r.agent.texts, len(r.b.state.Pending))
	}
	r.vote(t, 0, idFor(t, second, "yes"))
	if !slices.Equal(r.agent.allowed, []string{"per2"}) {
		t.Fatalf("allowed %v", r.agent.allowed)
	}
}

// A request answered by typing, or settled any other way, has its poll
// ended, so that no vote can be cast after it. A vote survives a restart
// of the bridge.
func TestATypedAnswerEndsThePollAndPollsSurviveARestart(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"ls"}})
	r.say(t, "no "+code+" not now")
	if r.agent.refused["per1"] != "not now" || len(r.endsOf("$out2")) != 1 {
		t.Fatalf("refused %v, ends %+v", r.agent.refused, r.room.ends)
	}
	r.ask(t, Request{ID: "per2", Kind: "permission", Action: "shell", Resources: []string{"ls -l"}})
	p := r.lastPoll(t)
	r.build(t)
	r.vote(t, 0, idFor(t, p, "run"))
	if !slices.Equal(r.agent.allowed, []string{"per2"}) || len(r.b.state.Allowed) != 1 {
		t.Fatalf("after a restart: allowed %v, run %v", r.agent.allowed, r.b.state.Allowed)
	}
}

// A question with one part and its options gets a poll of the options and
// a choice to cancel; a question in several parts, or allowing several
// choices, is answered by typing.
func TestAQuestionsPollOffersItsOptions(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	q := []Question{{Key: "q0", Text: "Which colour?", Options: []string{"Red", "Blue"}}}
	code := r.ask(t, Request{ID: "frm1", Kind: "question", Questions: q})
	p := r.lastPoll(t)
	if p.Question != "Question "+code+": Which colour?" || len(p.Answers) != 3 || p.Answers[1].Text != "Blue" ||
		p.Answers[2].Text != "Cancel the question" {
		t.Fatalf("the poll: %+v", p)
	}
	r.vote(t, 0, idFor(t, p, "2"))
	if r.agent.answers["frm1"]["q0"] != "Blue" {
		t.Fatalf("answers %v", r.agent.answers)
	}
	r.ask(t, Request{ID: "frm2", Kind: "question", Questions: q})
	r.vote(t, 0, idFor(t, r.lastPoll(t), "cancel"))
	if _, ok := r.agent.cancelled["frm2"]; !ok {
		t.Fatalf("cancelled %v", r.agent.cancelled)
	}
	polls := len(r.room.polls)
	r.ask(t, Request{ID: "frm3", Kind: "question", Questions: append(q, Question{Key: "q1", Text: "Why?"})})
	r.ask(t, Request{ID: "frm4", Kind: "question", Questions: []Question{{Key: "q0", Text: "Which?", Options: []string{"A", "B"}, Multiple: true}}})
	if len(r.room.polls) != polls {
		t.Fatal("a question in two parts, or of several choices, got a poll")
	}
}

// The question about messages that waited gets a poll too. A vote that
// itself waited is kept back with the messages, and when they are passed
// on it answers its request; it never becomes a prompt.
func TestABacklogsPollAndAVoteThatWaited(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"ls"}})
	perm := r.lastPoll(t)
	r.vote(t, 2*time.Hour, idFor(t, perm, "yes"))
	backlog := r.lastPoll(t)
	if !strings.HasSuffix(backlog.Question, ": pass them on to the agent?") || len(backlog.Answers) != 2 {
		t.Fatalf("the backlog's poll: %+v", backlog)
	}
	if len(r.agent.allowed) != 0 || len(r.b.state.Held) != 1 {
		t.Fatalf("a vote that waited was acted on unasked: allowed %v, held %d", r.agent.allowed, len(r.b.state.Held))
	}
	r.build(t)
	r.vote(t, 0, idFor(t, backlog, "yes"))
	if !slices.Equal(r.agent.allowed, []string{"per1"}) || len(r.agent.prompts) != 1 || r.b.state.Pending[code] != nil {
		t.Fatalf("allowed %v, prompts %v", r.agent.allowed, r.agent.texts)
	}
	if len(r.endsOf("$out2")) != 1 {
		t.Fatalf("the request's poll was not ended: %+v", r.room.ends)
	}
}

// A key holder that cannot post polls is asked once; the requests are
// answered by typing, as before.
func TestWithoutPollsTheTypedAnswersStand(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	r.room.noPolls = true
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"ls"}})
	if !r.b.noPolls || len(r.room.polls) != 0 {
		t.Fatalf("noPolls %v, polls %v", r.b.noPolls, r.room.polls)
	}
	r.say(t, "yes "+code)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) || len(r.room.ends) != 0 {
		t.Fatalf("allowed %v, ends %v", r.agent.allowed, r.room.ends)
	}
	r.b.SetRoom(r.room) // a new connection asks again
	if r.b.noPolls {
		t.Fatal("a new connection still assumed no polls")
	}
}

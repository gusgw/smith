package bridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"smith/internal/khproto"
)

// A poll posted after a request is its button. Each choice's id carries a
// secret of the request's own, long and random, which the owner never types
// and so a forged poll cannot guess. The key holder reads a vote's choice
// from inside the encryption, and never the vote's link to its poll, which
// is outside it. A vote is acted on exactly as the typed answer would be,
// and is never passed to the agent. The typed answers stay as they were.

// choice is one answer a poll offers: verb is what the typed answer would
// begin with, or a question's option number.
type choice struct{ verb, text string }

// choices lists the answers a poll offers for a request, or none when it is
// not one a tap can answer: a question in several parts, without options, or
// allowing several choices.
func choices(p *Pending, r *Request) []choice {
	switch p.Kind {
	case "backlog":
		return []choice{{"yes", "Pass them on to the agent"}, {"no", "Drop them"}}
	case "question":
		if len(p.Questions) != 1 || len(p.Questions[0].Options) == 0 || len(p.Questions[0].Options) > 19 || p.Questions[0].Multiple {
			return nil
		}
		var cs []choice
		for i, o := range p.Questions[0].Options {
			cs = append(cs, choice{strconv.Itoa(i + 1), shorten(o, 200)})
		}
		return append(cs, choice{"cancel", "Cancel the question"})
	}
	cs := []choice{{"yes", "Allow once"}}
	if r != nil && r.exact() {
		cs = append(cs, choice{"run", "Allow this command until the box stops"})
	}
	return append(cs, choice{"no", "Refuse"})
}

// pollQuestion is a poll's question: short, since the request's own
// message says the rest.
func pollQuestion(p *Pending) string {
	switch p.Kind {
	case "backlog":
		return p.Summary + ": pass them on to the agent?"
	case "question":
		return fmt.Sprintf("Question %s: %s", p.Code, shorten(p.Questions[0].Text, 300))
	}
	return p.Summary
}

// offerPoll posts a request's poll, once. A key holder that cannot post
// polls leaves the request to typed answers.
func (b *Bridge) offerPoll(ctx context.Context, p *Pending, r *Request) {
	cs := choices(p, r)
	b.mu.Lock()
	room, skip := b.room, b.noPolls || p.Poll != "" || len(cs) == 0
	if !skip && p.PollSecret == "" {
		secret := make([]byte, 16)
		rand.Read(secret)
		p.PollSecret = hex.EncodeToString(secret)
		if err := b.state.Save(); err != nil {
			p.PollSecret = ""
			skip = true
			log.Printf("saving the poll's secret for %s: %v", p.Code, err)
		}
	}
	secret := p.PollSecret
	b.mu.Unlock()
	if skip || room == nil {
		return
	}
	question := pollQuestion(p)
	answers := make([]khproto.PollAnswer, len(cs))
	texts := make([]string, len(cs))
	for i, c := range cs {
		answers[i] = khproto.PollAnswer{ID: secret + "-" + c.verb, Text: c.text}
		texts[i] = fmt.Sprintf("%d. %s", i+1, c.text)
	}
	body := fmt.Sprintf("%s\n%s\n(A poll: if it does not show here, answer as the request says.)", question, strings.Join(texts, "\n"))
	id, err := room.SendPoll(ctx, khproto.SendPoll{Request: requestID("poll", p), Room: p.Room, Body: body, Question: question, Answers: answers})
	if err != nil {
		var e *khproto.Error
		if errors.As(err, &e) && e.Code == khproto.CodeUnknownType {
			b.mu.Lock()
			b.noPolls = true
			b.mu.Unlock()
			log.Printf("the key holder cannot post polls, so requests are answered by typing")
			return
		}
		log.Printf("posting the poll for %s: %v", p.Code, err)
		return
	}
	b.mu.Lock()
	p.Poll = id
	b.state.Save()
	// Settled while the poll was on its way: end it now.
	settled := b.state.Pending[p.Code] != p
	b.mu.Unlock()
	if settled {
		b.endPoll(ctx, p, p.Summary+" — settled.")
	}
}

// requestID is the id by which the key holder knows a message about a
// request: the same for the same request, however often it is tried, and
// another for a later request under the same code, since codes come round
// again. It never carries the poll's secret, since the homeserver sees it.
func requestID(what string, p *Pending) string {
	return fmt.Sprintf("%s-%s-%d", what, p.Code, p.Created.UnixNano())
}

// endPoll ends a settled request's poll, so that no more votes are taken.
func (b *Bridge) endPoll(ctx context.Context, p *Pending, body string) {
	b.mu.Lock()
	room, poll := b.room, p.Poll
	b.mu.Unlock()
	if poll == "" || room == nil {
		return
	}
	if _, err := room.EndPoll(ctx, khproto.EndPoll{Request: requestID("endpoll", p), Room: p.Room, Poll: poll, Body: body}); err != nil {
		log.Printf("ending the poll for %s: %v", p.Code, err)
	}
}

// voted finds the waiting request whose poll offered the vote's choice,
// and the choice's verb; nil if none does.
func (b *Bridge) voted(m *khproto.Message) (*Pending, string) {
	if len(m.Vote) != 1 {
		return nil, ""
	}
	secret, verb, ok := strings.Cut(m.Vote[0], "-")
	if !ok || len(secret) != 32 {
		return nil, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.state.Pending {
		if p.PollSecret != "" && subtle.ConstantTimeCompare([]byte(p.PollSecret), []byte(secret)) == 1 {
			return p, verb
		}
	}
	return nil, ""
}

// vote acts on the owner's vote in a request's poll as on the typed answer.
func (b *Bridge) vote(ctx context.Context, m *khproto.Message) error {
	reply := func(s string) { b.say(ctx, m.Room, "re-"+m.EventID, s) }
	if len(m.Vote) != 1 {
		reply("A vote counts only with one choice.")
		return nil
	}
	p, verb := b.voted(m)
	if p == nil {
		log.Printf("passed over %s: a vote for no waiting request", m.EventID)
		reply("That poll's request is no longer waiting.")
		return nil
	}
	n, err := strconv.Atoi(verb)
	switch {
	case p.Kind == "backlog" && (verb == "yes" || verb == "no"):
		return b.answerBacklog(ctx, m, verb, p)
	case p.Kind == "question" && verb == "cancel":
		b.answer(ctx, m, verb, p, "")
	case p.Kind == "question" && err == nil && len(p.Questions) == 1 && n >= 1 && n <= len(p.Questions[0].Options):
		b.answerQuestion(ctx, m, p, verb)
	case p.Kind == "permission" && (verb == "yes" || verb == "run" || verb == "no"):
		b.answer(ctx, m, verb, p, "")
	default:
		log.Printf("passed over %s: the choice %q does not answer %s", m.EventID, verb, p.Code)
		reply(fmt.Sprintf("That choice does not answer %s.", p.Code))
	}
	return nil
}

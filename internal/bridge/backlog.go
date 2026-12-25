package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"smith/internal/khproto"
)

// A backlog is messages of the owner's that waited while the agent was
// away, as when the machine was off: more than Config.BacklogMessages of
// them, or any that waited longer than Config.BacklogAge. The bridge keeps
// them back and asks in the room before passing them on, so that the agent
// does not set to work on stale instructions unasked.
const (
	DefaultBacklogMessages = 5
	DefaultBacklogAge      = time.Hour
)

var (
	// BacklogFloor is how long a message must itself have waited before
	// the number waiting behind it makes a backlog: a few messages sent
	// one after another, a moment ago, are not one.
	BacklogFloor = time.Minute
	// BacklogExpiry is how long held messages are kept without an answer
	// before they are dropped.
	BacklogExpiry = 24 * time.Hour
	// MaxHeld and MaxHeldBytes limit what is kept.
	MaxHeld      = 100
	MaxHeldBytes = 256 << 10
	// ClockSlack allows for the homeserver's clock and this machine's
	// differing when a message is judged as sent before or after the
	// question was asked.
	ClockSlack = 30 * time.Second
)

// textOf is a message's type and text.
func textOf(m *khproto.Message) (msgtype, body string) {
	var content struct {
		MsgType string `json:"msgtype"`
		Body    string `json:"body"`
	}
	json.Unmarshal(m.Content, &content)
	return content.MsgType, content.Body
}

// keepBack decides whether a message is kept back as part of a backlog,
// and keeps it if so. It reports whether it did; the caller then
// acknowledges the message, which the bridge now holds itself.
func (b *Bridge) keepBack(ctx context.Context, m *khproto.Message, body string, promptOnly bool) (bool, error) {
	now := b.cfg.Now()
	sent := time.UnixMilli(m.TS)
	b.mu.Lock()
	p := b.state.backlog()
	b.mu.Unlock()
	if p == nil {
		age, count := b.cfg.BacklogAge, b.cfg.BacklogMessages
		if age <= 0 {
			age = DefaultBacklogAge
		}
		if count <= 0 {
			count = DefaultBacklogMessages
		}
		waited := now.Sub(sent)
		// With this one, more than count wait.
		if waited <= age && (m.Waiting < count || waited < BacklogFloor) {
			return false, nil
		}
		return true, b.startBacklog(ctx, m, body, promptOnly)
	}
	// A backlog waits for the owner's answer. The answer itself, which
	// names a code that did not exist before the question, and any command
	// sent since the question was asked, are acted on at once; everything
	// else waits with the backlog, so that order is kept.
	if g := answerRe.FindStringSubmatch(strings.TrimSpace(body)); g != nil && !promptOnly && strings.ToUpper(g[2]) == p.Code {
		return false, nil
	}
	fresh := sent.After(p.Created.Add(-ClockSlack))
	// A vote is acted on at once if it answers this question, or if it
	// was made since the question was asked, as a typed answer is.
	if m.Vote != nil {
		if q, _ := b.voted(m); fresh || q == p {
			return false, nil
		}
	}
	if fresh && !promptOnly && b.isCommand(body) {
		return false, nil
	}
	n, fate, err := b.hold(m, body, promptOnly)
	if err != nil {
		return true, err
	}
	b.mu.Lock()
	grown := n > b.state.Announced
	if grown {
		b.state.Announced = n
		b.state.Save()
	}
	b.mu.Unlock()
	how := fmt.Sprintf("answer \"yes %s\" to pass them all on to the agent in order, or \"no %s\" to drop them", p.Code, p.Code)
	switch {
	case fresh && fate == kept:
		b.say(ctx, m.Room, "kept-"+m.EventID, "Kept with the messages that wait: "+how+".")
	case fresh && fate == dropped:
		b.say(ctx, m.Room, "kept-"+m.EventID, "Too many messages wait already, so this one is dropped: "+how+", then send it again.")
	case grown || fate == dropped:
		b.postBacklog(ctx, p)
	}
	return true, nil
}

// What became of a message offered to the backlog.
const (
	kept    = "kept"
	already = "already kept"
	dropped = "dropped"
)

// isCommand reports whether a message is a room command or an answer to
// something that waits, as command would treat it, without acting on it.
func (b *Bridge) isCommand(body string) bool {
	text := strings.TrimSpace(body)
	if strings.EqualFold(text, "!status") || strings.EqualFold(text, "!stop") ||
		len(text) > 5 && strings.EqualFold(text[:5], "!now ") {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if g := answerRe.FindStringSubmatch(text); g != nil {
		code := strings.ToUpper(g[2])
		if b.state.Pending[code] != nil || strings.EqualFold(g[1], "always") || b.state.Used[code] {
			return true
		}
	}
	if g := questionRe.FindStringSubmatch(text); g != nil {
		if p := b.state.Pending[strings.ToUpper(g[1])]; p != nil && p.Kind == "question" {
			return true
		}
	}
	return false
}

// startBacklog keeps the first message of a backlog and asks in the room.
func (b *Bridge) startBacklog(ctx context.Context, m *khproto.Message, body string, promptOnly bool) error {
	held := HeldMessage{Message: *m, Text: body, PromptOnly: promptOnly}
	held.Waiting = 0
	b.mu.Lock()
	code := newCode(b.state.Used, b.state.Pending)
	b.state.Used[code] = true
	p := &Pending{Code: code, Kind: "backlog", Room: m.Room, Summary: "Waiting messages " + code, Created: b.cfg.Now()}
	b.state.Pending[code] = p
	b.state.Held = []HeldMessage{held}
	// At least the messages the key holder says wait behind this one are
	// still to come.
	b.state.Announced, b.state.Overflow = 1+m.Waiting, 0
	err := b.state.Save()
	b.mu.Unlock()
	if err != nil {
		return err
	}
	log.Printf("keeping back a backlog of at least %d messages, under %s", 1+m.Waiting, code)
	b.postBacklog(ctx, p)
	return nil
}

// hold adds a message to those kept back, once, within the limits. It
// returns how many are kept and what became of this one.
func (b *Bridge) hold(m *khproto.Message, body string, promptOnly bool) (int, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	size := len(m.Content)
	for _, h := range b.state.Held {
		if h.EventID == m.EventID {
			return len(b.state.Held), already, nil
		}
		size += len(h.Content)
	}
	if len(b.state.Held) >= MaxHeld || size > MaxHeldBytes {
		b.state.Overflow++
		log.Printf("dropped %s: too many messages are kept back already", m.EventID)
		return len(b.state.Held), dropped, b.state.Save()
	}
	held := HeldMessage{Message: *m, Text: body, PromptOnly: promptOnly}
	held.Waiting = 0
	b.state.Held = append(b.state.Held, held)
	return len(b.state.Held), kept, b.state.Save()
}

// postBacklog posts the question about the held messages, or brings it up
// to date when more have joined them.
func (b *Bridge) postBacklog(ctx context.Context, p *Pending) {
	b.mu.Lock()
	n, over := b.state.Announced, b.state.Overflow
	var oldest time.Time
	if len(b.state.Held) > 0 {
		oldest = time.UnixMilli(b.state.Held[0].TS)
	}
	posted := p.Posted
	b.mu.Unlock()
	what := "1 message from you waited"
	if n > 1 {
		what = fmt.Sprintf("%d messages from you waited", n)
	}
	text := fmt.Sprintf("%s while the agent was away, the oldest for %s (code %s).", what, span(b.cfg.Now().Sub(oldest)), p.Code)
	if over == 1 {
		text += " 1 more was too many to keep and is dropped; send it again."
	} else if over > 1 {
		text += fmt.Sprintf(" %d more were too many to keep and are dropped; send them again.", over)
	}
	text += fmt.Sprintf("\n\nAnswer \"yes %s\" to pass them on to the agent in order, or \"no %s\" to drop them. Until you answer, new messages wait with them.", p.Code, p.Code)
	send := khproto.Send{Request: requestID("ask", p), Room: p.Room, Body: text}
	if posted != "" {
		send.Request, send.Replaces = requestID(fmt.Sprintf("ask-%d-%d", n, over), p), posted
	}
	id, err := b.send(ctx, send)
	if err != nil {
		log.Printf("posting the question about held messages %s: %v", p.Code, err)
		return
	}
	if posted == "" {
		b.mu.Lock()
		p.Posted = id
		b.state.Save()
		b.mu.Unlock()
	}
	b.offerPoll(ctx, p, nil)
}

// span says how long something waited, in words.
func span(d time.Duration) string {
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	}
	return plural(int(d/(24*time.Hour)), "day")
}

// answerBacklog acts on the owner's answer about the held messages: yes
// passes them on in order, and no drops them. An error means a message
// could not be passed on; the answer then comes again, and the rest follow.
func (b *Bridge) answerBacklog(ctx context.Context, m *khproto.Message, verb string, p *Pending) error {
	b.mu.Lock()
	busy := b.releasing
	b.mu.Unlock()
	switch {
	case busy:
		// A held message that happens to name the code: not an answer.
		return nil
	case verb == "yes":
		return b.release(ctx, p)
	case verb == "no":
		b.settleBacklog(ctx, p, "dropped")
		return nil
	}
	b.say(ctx, m.Room, "re-"+m.EventID, fmt.Sprintf("%s is about the messages that waited: answer \"yes %s\" to pass them on, or \"no %s\" to drop them.", p.Code, p.Code, p.Code))
	return nil
}

// release passes the held messages on, oldest first, each as if it had just
// arrived, forgetting each once the agent has it.
func (b *Bridge) release(ctx context.Context, p *Pending) error {
	b.mu.Lock()
	b.releasing = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.releasing = false
		b.mu.Unlock()
	}()
	for {
		b.mu.Lock()
		if len(b.state.Held) == 0 {
			b.mu.Unlock()
			break
		}
		h := b.state.Held[0]
		b.mu.Unlock()
		text := h.Text
		if text == "" { // kept by a bridge that did not record it
			_, body := textOf(&h.Message)
			text = stripReplyFallback(body)
		}
		err := b.pass(ctx, &h.Message, text, h.PromptOnly)
		if err == nil && b.cfg.Durable != nil {
			if err := b.cfg.Durable(); err != nil {
				log.Printf("making %s's acceptance durable: %v", h.EventID, err)
			}
		}
		b.setUnacked(false)
		if err != nil {
			return err
		}
		b.mu.Lock()
		b.state.Held = b.state.Held[1:]
		err = b.state.Save()
		b.mu.Unlock()
		if err != nil {
			return err
		}
	}
	b.settleBacklog(ctx, p, "passed on to the agent")
	return nil
}

// settleBacklog forgets the held messages and their question, and updates
// the question's message.
func (b *Bridge) settleBacklog(ctx context.Context, p *Pending, outcome string) {
	b.mu.Lock()
	delete(b.state.Pending, p.Code)
	b.state.Held, b.state.Announced, b.state.Overflow = nil, 0, 0
	b.state.Save()
	b.mu.Unlock()
	log.Printf("held messages %s: %s", p.Code, outcome)
	b.update(ctx, p, outcome)
}

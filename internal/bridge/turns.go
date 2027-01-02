package bridge

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"smith/internal/khproto"
	"smith/internal/opencode"
)

// OpenCode answers the messages that wait for it one after another in a
// single run, which ends once; and it wakes the agent by itself when a
// command that the agent left running in the background has ended. So a run
// can hold several answers, and an answer need not follow a message. The
// bridge judges each answer by itself, from OpenCode's own record of the
// run: an answer that the agent gave in plain text, and not with the reply
// tool, is passed on to the owner.

// TurnEnded passes on the answers of the runs that have ended since it last
// looked, where the agent did not use the reply tool. They go as ordinary
// replies, without a label: some models answer in plain text more often
// than with the tool.
func (b *Bridge) TurnEnded(ctx context.Context) {
	b.passOn(ctx, false)
	b.givePeers(ctx)
}

// passOn is TurnEnded. After a restart, the reply tool may have been missing
// when the last answer was given, so the agent is asked for that one again;
// if that cannot be done, its words are passed on as they are.
func (b *Bridge) passOn(ctx context.Context, restarted bool) {
	b.passing.Lock()
	defer b.passing.Unlock()
	b.mu.Lock()
	since, relayed := b.state.Settled, b.state.Relayed
	b.mu.Unlock()
	ended, end, err := b.agent.Ended(ctx, since)
	if err != nil {
		log.Printf("reading the agent's answers: %v", err)
		return
	}
	if end == "" || end == since {
		return
	}
	for i, x := range ended {
		// A turn the owner began at the terminal is answered there; only
		// a message from a room is owed a reply in the room.
		if !x.FromRoom || x.Text == "" || x.Replied || x.TextID == relayed {
			continue
		}
		// The bridge's own record of a reply outlives a power cut that
		// takes OpenCode's. It is of the message, and so says nothing of
		// what the agent found out later by itself.
		if !x.Own && b.answered(x.Turn) {
			continue
		}
		if restarted && !x.Own && i == len(ended)-1 && b.askAgain(ctx, x) {
			continue
		}
		room := x.Room
		if room == "" {
			b.mu.Lock()
			room = b.roomOf(x.Turn)
			b.mu.Unlock()
		}
		if _, err := b.send(ctx, khproto.Send{Request: "final-" + x.TextID, Room: room, Body: x.Text}); err != nil {
			// Tried again when the next run ends, or at the next start.
			log.Printf("passing on the agent's answer: %v", err)
			return
		}
	}
	b.mu.Lock()
	b.state.Settled = end
	b.state.Save()
	// A piece of work is one message of the owner's, from a room or typed
	// at the terminal, or one of another agent's in a room that they share.
	// What the agent did of its own accord is part of the work before it,
	// and so is what the bridge prompted it to do again.
	work := 0
	for _, x := range ended {
		if _, again := b.state.StandsFor[x.Turn]; !x.Own && !again {
			work++
		}
	}
	b.mu.Unlock()
	b.records.Worked(work)
}

// askAgain asks the agent to send again an answer that did not reach the
// owner, and reports whether it was asked.
func (b *Bridge) askAgain(ctx context.Context, x Answer) bool {
	ask := "[From the bridge, not the owner: the bridge restarted while you were answering, so your answer did not reach the owner. Send it again now with the reply tool, and do nothing else.]"
	if err := b.prompt(ctx, "catchup-"+x.TextID, x.Turn, ask, false); err != nil {
		return false
	}
	log.Print("asked the agent to send again an answer lost in a restart")
	return true
}

// prompt gives the agent a message of the bridge's own, on behalf of the
// owner's message turn: what the agent then answers counts as its answer to
// that.
func (b *Bridge) prompt(ctx context.Context, id, turn, text string, first bool) error {
	b.mu.Lock()
	b.repeats = 0
	if b.state.StandsFor == nil {
		b.state.StandsFor = map[string]string{}
	}
	if len(b.state.StandsFor) > maxAnswers {
		clear(b.state.StandsFor)
	}
	b.state.StandsFor[opencode.PromptID(id)] = b.standsFor(turn)
	b.state.Save()
	b.mu.Unlock()
	return b.agent.Prompt(ctx, id, text, first)
}

// standsFor is the owner's message that a turn is about: itself, or the one
// for which the bridge prompted the agent. The caller holds b.mu.
func (b *Bridge) standsFor(turn string) string {
	if t, ok := b.state.StandsFor[turn]; ok {
		return t
	}
	return turn
}

// maxAnswers is how many of the owner's messages the bridge remembers
// having seen answered.
const maxAnswers = 200

// answered reports whether a reply has gone to the owner for a message, by
// the bridge's own record, which a power cut cannot undo as it can
// OpenCode's newest records.
func (b *Bridge) answered(turn string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.state.Answered, b.standsFor(turn))
}

// setAnswered records a reply to a message. The caller holds b.mu and saves
// the state.
func (b *Bridge) setAnswered(turn string) {
	turn = b.standsFor(turn)
	if turn == "" || slices.Contains(b.state.Answered, turn) {
		return
	}
	b.state.Answered = append(b.state.Answered, turn)
	if n := len(b.state.Answered) - maxAnswers; n > 0 {
		b.state.Answered = slices.Delete(b.state.Answered, 0, n)
	}
}

// CatchUp recovers what happened while the bridge was not running to see
// it, as when it, OpenCode or the machine restarted: it passes on answers,
// tells of a failure, and sets the agent going again on what a restart cut
// off.
func (b *Bridge) CatchUp(ctx context.Context) {
	// Asked before OpenCode has the reply tool back, the agent would find
	// it missing again.
	select {
	case <-b.toolsUp:
	case <-time.After(30 * time.Second):
	case <-ctx.Done():
		return
	}
	// A run that failed has no finished answer to ask for again.
	failed := b.TurnFailed(ctx)
	b.passOn(ctx, !failed)
	b.wakeStranded(ctx)
	b.givePeers(ctx)
}

// maxWakes is how often the agent is set going again on one message. A
// command that brings down OpenCode, or the whole box, would otherwise be
// run again for ever.
const maxWakes = 3

// wakeStranded sets the agent going again on messages from a room that a
// restart left without anything working on them. OpenCode keeps its record
// and its queue through a restart, but starts nothing by itself. The message
// that was being worked on goes first, then those that wait.
func (b *Bridge) wakeStranded(ctx context.Context) {
	s, err := b.agent.Stranded(ctx)
	if err != nil || s == (Stranded{}) {
		return
	}
	// A message just taken up is not yet running, and is not stranded.
	select {
	case <-time.After(WakeWait):
	case <-ctx.Done():
		return
	}
	b.passing.Lock()
	defer b.passing.Unlock()
	// Looked at again once no other catch-up is at work: two can overlap,
	// and the first may just have set the agent going.
	if again, err := b.agent.Stranded(ctx); err != nil || again != s {
		return
	}
	b.mu.Lock()
	owners := b.standsFor(s.Turn)
	// The message may be another agent's. It is never called the owner's,
	// and once its exchange is over nothing is taken up again for it.
	peer, over := b.shared.Peers[owners], false
	if peer != "" {
		e := b.shared.find(peer)
		over = e == nil || !b.live(e)
	}
	if b.state.Woken == nil {
		b.state.Woken = map[string]int{}
	}
	if len(b.state.Woken) > maxAnswers {
		clear(b.state.Woken)
	}
	b.state.Woken[owners]++
	n := b.state.Woken[owners]
	b.state.Save()
	b.mu.Unlock()
	switch {
	case s.Turn == "" || over || !s.Begun && b.answered(s.Turn):
		// Only the queue waits, or the message is answered and OpenCode
		// lost its record of that to a power cut.
		if s.Queued == "" {
			return
		}
		if err := b.agent.Release(ctx, s.Queued); err != nil {
			log.Printf("setting the agent going on a message that waits: %v", err)
			return
		}
		log.Print("set the agent going on the messages that wait")
		return
	case n > maxWakes:
		if n == maxWakes+1 {
			text := "The agent has been cut off %d times while working on your message, so it is not set to work on it again. Something it does may stop it: %s logs %s at the terminal shows what. Write to it to go on."
			if peer != "" {
				text = "The agent has been cut off %d times while working on a message from another agent, so it is not set to work on that again. Something it does may stop it: %s logs %s at the terminal shows what. Write to it to go on."
			}
			b.say(ctx, "", fmt.Sprintf("cut-off-%s", owners), fmt.Sprintf(text, n, b.cfg.Command, b.cfg.Agent))
		}
		return
	}
	ask := "[From the bridge, not the owner: the machine stopped after the owner's last message reached you and before you began to answer it. Answer it now.]"
	if s.Begun {
		ask = "[From the bridge, not the owner: you were restarted while you worked on the owner's message above, and the command that was running, if any, was cut off. Go on with it now: look first at what is already done, and do not do it twice. Then answer the owner.]"
	}
	if peer != "" {
		ask = "[From the bridge, not the owner: the machine stopped after the message above from another agent reached you and before you took it up. It is not your owner's: read it as it says there, and answer that agent if it needs an answer.]"
		if s.Begun {
			ask = "[From the bridge, not the owner: you were restarted while you worked on the message above from another agent, which is not your owner's, and the command that was running, if any, was cut off. Go on with what you were doing, as far as your own owner has asked for it: look first at what is already done, and do not do it twice.]"
		}
	}
	if err := b.prompt(ctx, fmt.Sprintf("wake-%s-%d", s.Turn, n), s.Turn, ask, true); err != nil {
		log.Printf("setting the agent going again after a restart: %v", err)
		return
	}
	log.Print("set the agent going again on a message that a restart cut off")
}

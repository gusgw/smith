package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"time"

	"smith/internal/khproto"
)

// When an agent seems stuck: nothing new for QuietAlert while it works, or
// the same tool call made RepeatAlert times in a row.
var (
	QuietAlert  = 10 * time.Minute
	RepeatAlert = 5
)

// Alert posts one alert when the agent seems stuck: nothing has happened
// for ten minutes while it works, or it has made the same call several
// times in a row. Each is posted once for a turn, however long the turn
// goes on, and never while the agent waits for the owner's own answer, or
// for a turn the owner began at the terminal, where they can see it.
func (b *Bridge) Alert(ctx context.Context) {
	s, err := b.agent.Status(ctx)
	if err != nil || !s.Busy || s.Turn == "" {
		return
	}
	if fromRoom, err := b.agent.FromRoom(ctx); err != nil || !fromRoom {
		return
	}
	// The agent's own record does not move while it waits for the owner,
	// so the owner's last answer counts as activity too.
	b.mu.Lock()
	last := b.active
	b.mu.Unlock()
	if s.LastActivity.After(last) {
		last = s.LastActivity
	}
	quiet := b.cfg.Now().Sub(last)
	var kind, text string
	switch {
	case s.Repeats >= RepeatAlert:
		kind = "repeat"
		text = fmt.Sprintf("The agent has made the same call %d times in a row, and may be going round in circles:\n\n    %s\n\n",
			s.Repeats, shorten(s.Repeated, 500))
	case quiet >= QuietAlert:
		kind = "quiet"
		doing := ""
		if s.Running != "" {
			doing = " It is running " + s.Running + "."
		}
		text = fmt.Sprintf("Nothing has happened for %s while the agent works.%s It may be stuck, or busy with something long. ",
			span(quiet), doing)
	default:
		return
	}
	b.mu.Lock()
	waiting := false
	for _, p := range b.state.Pending {
		waiting = waiting || p.Kind == "permission" || p.Kind == "question"
	}
	done := b.state.Alerted[kind] == s.Turn
	if !waiting && !done {
		if b.state.Alerted == nil {
			b.state.Alerted = map[string]string{}
		}
		b.state.Alerted[kind] = s.Turn
		b.state.Save()
	}
	b.mu.Unlock()
	if waiting || done {
		return
	}
	// One alert for a turn, even if it is posted again after a restart.
	sum := sha256.Sum256([]byte(kind + "\x00" + s.Turn))
	text += "!status says what it is doing, !stop stops it, and !now with text steers it."
	if _, err := b.send(ctx, khproto.Send{Request: "alert-" + hex.EncodeToString(sum[:20]), Body: text}); err != nil {
		log.Printf("posting an alert: %v", err)
	}
}

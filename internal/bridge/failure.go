package bridge

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"

	"smith/internal/khproto"
)

// maxReason is the most of a failure's reason, in bytes, that is shown in
// the room: a model endpoint can answer with a whole page.
const maxReason = 500

// TurnFailed tells the owner, once, that the newest turn to have ended
// failed, and why. OpenCode has by then tried again as often as it means
// to, so without this the owner would see only silence. A turn begun at the
// terminal shows its failure there. It reports whether the turn failed.
func (b *Bridge) TurnFailed(ctx context.Context) bool {
	f, err := b.agent.LastFailure(ctx)
	if err != nil {
		log.Printf("reading how the last turn ended: %v", err)
		return false
	}
	if f.ID == "" {
		return false
	}
	b.mu.Lock()
	told := b.state.Failed == f.ID
	b.mu.Unlock()
	if told || !f.FromRoom {
		return true
	}
	why := b.cfg.Program + " gave no reason."
	if reason := b.failureReason(f.Reason); reason != "" {
		why = "The reason given:\n\n    " + reason
	}
	text := fmt.Sprintf("The agent's turn failed before it finished. %s\n\nThe agent still has your message. Write to it again, and it will try once more.", why)
	if b.cfg.Pin != "" {
		text += fmt.Sprintf(" Its model is pinned to %s, and no other host may answer. To end the pin, run %s pin %s off at the terminal, then %s restart %s.",
			b.cfg.Pin, b.cfg.Command, b.cfg.Agent, b.cfg.Command, b.cfg.Agent)
	}
	// The same request id each time, so that a notice sent again after a
	// restart is posted once.
	if _, err := b.send(ctx, khproto.Send{Request: "failed-" + f.ID, Body: text}); err != nil {
		log.Printf("telling the owner of a failed turn: %v", err)
		return true
	}
	b.mu.Lock()
	b.state.Failed = f.ID
	b.state.Save()
	b.mu.Unlock()
	return true
}

// keyLike and longRun match what may be a key or a token, or a hash of one:
// a model endpoint that refuses a key can quote part of it, or its hash. A
// long run without a digit is a word, such as ContextWindowExceededError.
var (
	keyLike = regexp.MustCompile(`(?i)\bsk-[\w.-]+|\bbearer\s+\S+`)
	longRun = regexp.MustCompile(`[\w+=]{24,}`)
)

// failureReason makes a failure's reason fit to show in the room: on one
// line, no longer than maxReason, and without the agent's granted secrets
// or anything that looks like a key. If the granted secrets cannot be read,
// the reason is not shown.
func (b *Bridge) failureReason(reason string) string {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return ""
	}
	granted, err := b.secrets()
	if err != nil {
		log.Printf("reading the granted secrets: %v", err)
		return "not shown, because it could not be checked for secrets."
	}
	for _, s := range granted {
		reason = strings.ReplaceAll(reason, strings.Join(strings.Fields(s.Value), " "), "[hidden]")
	}
	reason = keyLike.ReplaceAllString(reason, "[hidden]")
	reason = longRun.ReplaceAllStringFunc(reason, func(s string) string {
		if strings.ContainsAny(s, "0123456789") {
			return "[hidden]"
		}
		return s
	})
	return shorten(reason, maxReason)
}

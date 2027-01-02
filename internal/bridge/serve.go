package bridge

import (
	"context"
	"fmt"
	"log"
	"time"

	"smith/internal/khproto"
)

// Serve handles one connection to the key holder until it ends: the
// owner's messages, the key holder's reports, the agent's events and the
// reminders. A message is acknowledged only once it is fully handled.
func (b *Bridge) Serve(ctx context.Context, kh *KeyHolder, events <-chan Event) {
	if err := b.reconcile(ctx, reconnected); err != nil {
		log.Printf("reading the agent's pending requests: %v", err)
	}
	go b.CatchUp(ctx)
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	// Standing permissions apply within seconds of a grant.
	rules := time.NewTicker(2 * time.Second)
	defer rules.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-kh.Done():
			return
		case <-tick.C:
			b.Tick(ctx)
		case <-rules.C:
			b.RefreshRules(ctx)
		case e := <-events:
			switch e.Kind {
			case "reconnected":
				// OpenCode may have restarted, losing a turn it had not
				// begun or had begun without a reply: the same catch-up as
				// at the bridge's own start, whose guards stop it asking
				// twice.
				if err := b.reconcile(ctx, reconnected); err != nil {
					log.Printf("reading the agent's pending requests: %v", err)
				}
				go b.CatchUp(ctx)
			case "turn_ended":
				b.TurnEnded(ctx)
				if e.Outcome == "failed" {
					b.TurnFailed(ctx)
				}
				cause := requestsChanged
				if e.Outcome == "interrupted" {
					cause = turnStopped
				}
				if err := b.reconcile(ctx, cause); err != nil {
					log.Printf("reading the agent's pending requests: %v", err)
				}
			case "at_terminal":
				b.say(ctx, "", "terminal-"+e.ID, fmt.Sprintf("%s\n\nTo see to it at the terminal: %s attach %s", e.Text, b.cfg.Command, b.cfg.Agent))
			default:
				if err := b.Reconcile(ctx); err != nil {
					log.Printf("reading the agent's pending requests: %v", err)
				}
			}
		case ev := <-kh.Events:
			if left, ok := ev.(*khproto.OwnerLeft); ok {
				b.OwnerLeft(left.Room)
				if kh.Ack(left.EventID) != nil {
					return
				}
				continue
			}
			m, ok := ev.(*khproto.Message)
			if !ok {
				b.Notice(ctx, ev)
				continue
			}
			if err := b.HandleMessage(ctx, m); err != nil {
				// Not acknowledged: the key holder delivers it again
				// after the reconnection.
				log.Printf("could not hand %s to the agent: %v", m.EventID, err)
				b.setUnacked(false)
				return
			}
			if b.cfg.Durable != nil {
				if err := b.cfg.Durable(); err != nil {
					log.Printf("making %s's acceptance durable: %v", m.EventID, err)
				}
			}
			err := kh.Ack(m.EventID)
			b.setUnacked(false)
			if err != nil {
				return
			}
		}
	}
}

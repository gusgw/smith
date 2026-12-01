package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"smith/internal/opencode"
)

// OpenCode drives one OpenCode session for an agent.
type OpenCode struct {
	C         *opencode.Client
	SessionID string
	Directory string
}

// Start waits until the server answers, creates or adopts the agent's one
// session and applies the rules. Nothing is delivered before this succeeds;
// the wait is logged.
func (o *OpenCode) Start(ctx context.Context, allowed []string) error {
	start := time.Now()
	warned := time.Duration(0)
	for {
		_, err := o.C.Info(ctx)
		if err == nil {
			break
		}
		if waited := time.Since(start); waited-warned >= time.Minute {
			warned = waited.Truncate(time.Minute)
			log.Printf("still waiting for OpenCode after %s: %v", warned, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if _, err := o.C.CreateSession(ctx, opencode.CreateSession{ID: o.SessionID, Directory: o.Directory}); err != nil {
		return err
	}
	return o.SetRules(ctx, nil, allowed)
}

func (o *OpenCode) Prompt(ctx context.Context, eventID, text string, steer bool) error {
	delivery := "queue"
	if steer {
		delivery = "steer"
	}
	return o.C.Prompt(ctx, o.SessionID, opencode.Prompt{ID: opencode.PromptID(eventID), Text: text, Delivery: delivery})
}

func (o *OpenCode) Interrupt(ctx context.Context) error { return o.C.Interrupt(ctx, o.SessionID) }

func (o *OpenCode) Pending(ctx context.Context) ([]Request, error) {
	perms, err := o.C.Permissions(ctx, o.SessionID)
	if err != nil {
		return nil, err
	}
	var out []Request
	for _, p := range perms {
		var meta struct {
			Diff string `json:"diff"`
		}
		json.Unmarshal(p.Metadata, &meta)
		out = append(out, Request{ID: p.ID, Kind: "permission", Action: p.Action, Resources: p.Resources, Detail: meta.Diff})
	}
	forms, err := o.C.Forms(ctx, o.SessionID)
	if err != nil {
		return nil, err
	}
	for _, f := range forms {
		var raw struct {
			Fields []struct {
				Key         string `json:"key"`
				Title       string `json:"title"`
				Description string `json:"description"`
				Type        string `json:"type"`
				Options     []struct {
					Label string `json:"label"`
				} `json:"options"`
			} `json:"fields"`
		}
		json.Unmarshal(f.Raw, &raw)
		r := Request{ID: f.ID, Kind: "question"}
		for _, fld := range raw.Fields {
			q := Question{Key: fld.Key, Text: fld.Description, Multiple: fld.Type == "multiselect"}
			if q.Text == "" {
				q.Text = fld.Title
			}
			for _, opt := range fld.Options {
				q.Options = append(q.Options, opt.Label)
			}
			r.Questions = append(r.Questions, q)
		}
		out = append(out, r)
	}
	return out, nil
}

func notPending(err error) error {
	if errors.Is(err, opencode.ErrNotPending) {
		return ErrNotPending
	}
	return err
}

// Allow answers once. OpenCode's "always" is never sent: it would save a
// rule for the whole project.
func (o *OpenCode) Allow(ctx context.Context, id string) error {
	return notPending(o.C.ReplyPermission(ctx, o.SessionID, id, "once", ""))
}

func (o *OpenCode) Refuse(ctx context.Context, id, reason string) error {
	return notPending(o.C.ReplyPermission(ctx, o.SessionID, id, "reject", reason))
}

func (o *OpenCode) Answer(ctx context.Context, id string, answers map[string]any) error {
	return notPending(o.C.ReplyForm(ctx, o.SessionID, id, answers))
}

func (o *OpenCode) Cancel(ctx context.Context, id, message string) error {
	return notPending(o.C.CancelForm(ctx, o.SessionID, id, message))
}

func (o *OpenCode) SetRules(ctx context.Context, standing, commands []string) error {
	return o.C.SetPermissions(ctx, o.SessionID, DefaultRules(standing, commands))
}

func (o *OpenCode) Status(ctx context.Context) (Status, error) {
	msgs, err := o.C.Messages(ctx, o.SessionID)
	if err != nil || len(msgs) == 0 {
		return Status{}, err
	}
	s := Status{LastActivity: time.UnixMilli(max(msgs[0].Time.Created, msgs[0].Time.Completed))}
	for _, m := range msgs {
		if m.Type == "idle" {
			s.LastOutcome = m.Outcome
			break
		}
	}
	s.Busy = msgs[0].Type != "idle"
	if s.Busy {
		for _, m := range msgs {
			for _, p := range m.Content {
				if p.Type == "tool" && p.State.Status == "running" {
					s.Running = p.Name
				}
			}
			if s.Running != "" || m.Type == "user" {
				break
			}
		}
	}
	return s, nil
}

func (o *OpenCode) LastText(ctx context.Context) (string, string, error) {
	msgs, err := o.C.Messages(ctx, o.SessionID)
	if err != nil {
		return "", "", err
	}
	for _, m := range msgs {
		if m.Type == "user" {
			return "", "", nil // nothing since the last prompt
		}
		if m.Type == "assistant" && m.Text() != "" {
			return m.ID, m.Text(), nil
		}
	}
	return "", "", nil
}

func (o *OpenCode) FromRoom(ctx context.Context) (bool, error) {
	msgs, err := o.C.Messages(ctx, o.SessionID)
	if err != nil {
		return false, err
	}
	for _, m := range msgs {
		if m.Type == "user" {
			return strings.HasPrefix(m.ID, opencode.PromptIDPrefix), nil
		}
	}
	return false, nil
}

// replyToolName is the reply tool as OpenCode names it: the tool server's
// name, then the tool's.
const replyToolName = "matrix_reply"

func (o *OpenCode) CurrentTurn(ctx context.Context) (string, error) {
	msgs, err := o.C.Messages(ctx, o.SessionID)
	if err != nil {
		return "", err
	}
	for _, m := range msgs {
		if m.Type == "user" {
			return m.ID, nil
		}
	}
	return "", nil
}

func (o *OpenCode) Unstarted(ctx context.Context) (string, error) {
	msgs, err := o.C.Messages(ctx, o.SessionID)
	if err != nil || len(msgs) == 0 {
		return "", err
	}
	if m := msgs[0]; m.Type == "user" && strings.HasPrefix(m.ID, opencode.PromptIDPrefix) {
		return m.ID, nil
	}
	return "", nil
}

func (o *OpenCode) LastTurn(ctx context.Context) (string, string, bool, error) {
	msgs, err := o.C.Messages(ctx, o.SessionID)
	if err != nil || len(msgs) == 0 || msgs[0].Type != "idle" {
		return "", "", false, err // nothing yet, or still running
	}
	var id, text string
	for _, m := range msgs[1:] {
		if m.Type == "user" {
			break
		}
		if m.Type != "assistant" {
			continue
		}
		for _, p := range m.Content {
			if p.Type == "tool" && p.Name == replyToolName && p.State.Status == "completed" {
				return "", "", true, nil
			}
		}
		if id == "" && m.Text() != "" {
			id, text = m.ID, m.Text()
		}
	}
	return id, text, false, nil
}

// Watch follows OpenCode's events for the session, reconnecting, and sends
// the bridge what it needs. After each reconnect it sends "reconnected", so
// the bridge rebuilds its state from OpenCode's lists.
func (o *OpenCode) Watch(ctx context.Context, out chan<- Event) {
	types := []string{
		"session.execution.succeeded", "session.execution.failed", "session.execution.interrupted",
		"permission.asked", "permission.replied",
		"form.created", "form.replied", "form.cancelled",
	}
	for ctx.Err() == nil {
		send(ctx, out, Event{Kind: "reconnected"})
		err := o.C.Events(ctx, types, 45*time.Second, func(e opencode.Event) {
			if os.Getenv("BRIDGE_DEBUG_EVENTS") != "" {
				log.Printf("event %s for %q", e.Type, e.SessionID())
			}
			if sid := e.SessionID(); sid != "" && sid != o.SessionID {
				return
			}
			switch e.Type {
			case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
				send(ctx, out, Event{Kind: "turn_ended", Outcome: e.Type[len("session.execution."):]})
			default:
				send(ctx, out, Event{Kind: "requests_changed"})
			}
		})
		if ctx.Err() == nil {
			log.Printf("OpenCode's event stream ended (%v); reconnecting", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

func send(ctx context.Context, out chan<- Event, e Event) {
	select {
	case out <- e:
	case <-ctx.Done():
	}
}

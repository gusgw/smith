package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	// Model is the agent's model, which the session is switched to at the
	// start; empty leaves the session's own.
	Model string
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
	// The conversation moves to the agent's model, which may have changed
	// since a model was chosen for it at the terminal (issue #174).
	if o.Model != "" {
		if err := o.C.SwitchModel(ctx, o.SessionID, opencode.ProviderID, o.Model); err != nil {
			return fmt.Errorf("switching the conversation to %s: %w", o.Model, err)
		}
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
	var msgs []opencode.Message // read once, if a command's folder is wanted
	for _, p := range perms {
		// What OpenCode 2.2.6 says of a request beyond its resources: an
		// edit's changes, and the folder a search looks in.
		var meta struct {
			Files []struct {
				File      string `json:"file"`
				Patch     string `json:"patch"`
				Status    string `json:"status"`
				Additions int    `json:"additions"`
				Deletions int    `json:"deletions"`
			} `json:"files"`
			Root string `json:"root"`
			Path string `json:"path"`
		}
		json.Unmarshal(p.Metadata, &meta)
		r := Request{ID: p.ID, Kind: "permission", Action: p.Action, Resources: p.Resources}
		for _, f := range meta.Files {
			r.Changes = append(r.Changes, Change{Path: f.File, Status: f.Status, Patch: f.Patch,
				Additions: f.Additions, Deletions: f.Deletions})
		}
		switch p.Action {
		case "read", "edit":
			r.Paths = p.Resources
		case "external_directory":
			// The resource is a folder and everything in it: FOLDER/*.
			for _, res := range p.Resources {
				r.Paths = append(r.Paths, strings.TrimSuffix(res, "/*"))
			}
		case "grep", "glob":
			if r.Folder = meta.Path; r.Folder == "" {
				r.Folder = meta.Root
			}
		case "shell":
			// The request does not say where the command runs; the tool
			// call that asked does.
			if msgs == nil {
				if msgs, err = o.C.Messages(ctx, o.SessionID); err != nil {
					return nil, err
				}
			}
			r.Folder = workdir(msgs, p.Source.MessageID, p.Source.ID)
		}
		out = append(out, r)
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

// workdir is the folder a shell tool call asked to run in, or "" if it named
// none or the call is not found.
func workdir(msgs []opencode.Message, messageID, callID string) string {
	for _, m := range msgs {
		if m.ID != messageID {
			continue
		}
		for _, part := range m.Content {
			if part.Type == "tool" && part.ID == callID {
				var in struct {
					Workdir string `json:"workdir"`
				}
				json.Unmarshal(part.State.Input, &in)
				return in.Workdir
			}
		}
	}
	return ""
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
	s := Status{LastActivity: time.UnixMilli(lastActivity(msgs[0]))}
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
		s.Turn, s.Repeats, s.Repeated = repeats(msgs)
	}
	return s, nil
}

// repeats looks at the running turn, newest message first: the message it
// answers, and how many times in a row its newest tool call has been made
// with the same arguments.
func repeats(msgs []opencode.Message) (turn string, n int, what string) {
	var name, input string
	counting := true
	for _, m := range msgs {
		if m.Type == "user" {
			return m.ID, n, what
		}
		for i := len(m.Content) - 1; i >= 0 && counting; i-- {
			p := m.Content[i]
			if p.Type != "tool" {
				continue
			}
			switch {
			case n == 0:
				name, input = p.Name, string(p.State.Input)
				what = name + " " + callText(p.State.Input)
				n = 1
			case p.Name == name && string(p.State.Input) == input:
				n++
			default:
				counting = false
			}
		}
	}
	return "", n, what
}

// callText is a tool call's arguments for the room: a command itself, or
// the arguments as they are.
func callText(input json.RawMessage) string {
	var in struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(input, &in) == nil && in.Command != "" {
		return in.Command
	}
	return string(input)
}

// lastActivity is the latest time in a message: its own, or any of its tool
// calls'.
func lastActivity(m opencode.Message) int64 {
	last := m.Time.Last()
	for _, p := range m.Content {
		last = max(last, p.Time.Last())
	}
	return last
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

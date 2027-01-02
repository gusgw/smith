package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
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

	// asked is the session that each request was made in: the agent's, or
	// one that the agent made for a helper. helpers remembers of which
	// sessions that is true.
	mu      sync.Mutex
	asked   map[string]string
	helpers map[string]bool
	// elsewhere is set while the conversation is still in the folder it was
	// made for, which is no longer the agent's (see follow).
	elsewhere bool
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
	session, err := o.C.CreateSession(ctx, opencode.CreateSession{ID: o.SessionID, Directory: o.Directory})
	if err != nil {
		return err
	}
	if err := o.follow(ctx, session); err != nil {
		return err
	}
	// The conversation moves to the agent's model, which may have changed
	// since a model was chosen for it at the terminal.
	if o.Model != "" {
		if err := o.C.SwitchModel(ctx, o.SessionID, opencode.ProviderID, o.Model); err != nil {
			return fmt.Errorf("switching the conversation to %s: %w", o.Model, err)
		}
	}
	return o.SetRules(ctx, nil, allowed)
}

// follow moves an adopted conversation to the agent's folder, if it was
// made for another: an agent that has moved to another machine may have its
// project at another path there. OpenCode keeps the folder in
// its own record of the conversation, and takes no prompt for one whose
// folder is gone.
//
// Moving sets the agent going on whatever waits in its queue. If a restart
// cut a turn off, the move is therefore left to the bridge's first message
// to the agent (arrive), so that the turn cut off is taken up before the
// queue, as after any restart. If messages wait behind a turn that the owner
// stopped, it is left to the owner's next message: they were told that what
// waits does so until they write again (Parked). With nothing waiting, the
// conversation is moved at once.
func (o *OpenCode) follow(ctx context.Context, s opencode.Session) error {
	at := s.Location.Directory
	if at == "" || filepath.Clean(at) == filepath.Clean(o.Directory) {
		return nil
	}
	log.Printf("the conversation was made for %s, and the agent's folder is now %s", strconv.QuoteToGraphic(at), o.Directory)
	cut, err := o.Stranded(ctx)
	if err != nil {
		return err
	}
	queue, err := o.C.Queue(ctx, o.SessionID)
	if err != nil {
		return err
	}
	if cut != (Stranded{}) || len(queue) > 0 {
		o.mu.Lock()
		o.elsewhere = true
		o.mu.Unlock()
		return nil
	}
	return o.move(ctx)
}

// moveWait is how long a conversation may take to arrive in its new
// folder.
const moveWait = 30 * time.Second

// move moves the conversation to the agent's folder, and waits until
// OpenCode shows it there.
func (o *OpenCode) move(ctx context.Context) error {
	if err := o.C.Move(ctx, o.SessionID, o.Directory); err != nil {
		return fmt.Errorf("moving the conversation to %s: %w", o.Directory, err)
	}
	for deadline := time.Now().Add(moveWait); ; {
		s, err := o.C.GetSession(ctx, o.SessionID)
		if err != nil {
			return err
		}
		if filepath.Clean(s.Location.Directory) == filepath.Clean(o.Directory) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the conversation did not move to %s within %s", o.Directory, moveWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	o.mu.Lock()
	o.elsewhere = false
	o.mu.Unlock()
	log.Printf("moved the conversation to %s", o.Directory)
	return nil
}

// waitsElsewhere reports whether the conversation still waits to be moved.
func (o *OpenCode) waitsElsewhere() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.elsewhere
}

// arrive gives the agent a message while its conversation still waits in a
// folder that is gone, and moves the conversation. A message that joins
// what the agent is doing, as the bridge's own to an agent cut off in a
// turn, must come before the queue, which the move sets going. So it is
// admitted first, in the one way that OpenCode allows for a conversation
// whose folder is gone, and the move then sets the agent going on it. Any
// other message follows the move, behind the queue, where it belongs.
func (o *OpenCode) arrive(ctx context.Context, eventID, text string, steer bool) error {
	if !steer {
		if err := o.move(ctx); err != nil {
			return err
		}
		return o.C.Prompt(ctx, o.SessionID, opencode.Prompt{ID: opencode.PromptID(eventID), Text: text, Delivery: "queue"})
	}
	if err := o.C.Admit(ctx, o.SessionID, opencode.PromptID(eventID), text); err != nil {
		return err
	}
	if err := o.move(ctx); err != nil {
		return err
	}
	// The agent is at work a moment after the move, and until then it
	// still looks cut off.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if s, err := o.Stranded(ctx); err != nil || s == (Stranded{}) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

func (o *OpenCode) Prompt(ctx context.Context, eventID, text string, steer bool) error {
	if o.waitsElsewhere() {
		return o.arrive(ctx, eventID, text, steer)
	}
	delivery := "queue"
	if steer {
		delivery = "steer"
	}
	return o.C.Prompt(ctx, o.SessionID, opencode.Prompt{ID: opencode.PromptID(eventID), Text: text, Delivery: delivery})
}

func (o *OpenCode) Interrupt(ctx context.Context) error { return o.C.Interrupt(ctx, o.SessionID) }

func (o *OpenCode) Pending(ctx context.Context) ([]Request, error) {
	// A conversation that waits in a folder that is gone works on nothing,
	// and OpenCode will not list what it asks.
	if o.waitsElsewhere() {
		return nil, nil
	}
	sessions, err := o.working(ctx)
	if err != nil {
		return nil, err
	}
	var out []Request
	asked := map[string]string{}
	for _, s := range sessions {
		requests, err := o.pendingIn(ctx, s)
		if err != nil {
			return nil, err
		}
		for _, r := range requests {
			asked[r.ID] = s
		}
		out = append(out, requests...)
	}
	o.mu.Lock()
	o.asked = asked
	o.mu.Unlock()
	return out, nil
}

// pendingIn lists what waits for an answer in one session.
func (o *OpenCode) pendingIn(ctx context.Context, session string) ([]Request, error) {
	perms, err := o.C.Permissions(ctx, session)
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
			// The request does not say where the command runs, nor all of
			// it; the tool call that asked does.
			if msgs == nil {
				if msgs, err = o.C.Messages(ctx, session); err != nil {
					return nil, err
				}
			}
			r.Command, r.Folder = asWritten(msgs, p.Source.MessageID, p.Source.ID)
		}
		out = append(out, r)
	}
	forms, err := o.C.Forms(ctx, session)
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

// asWritten is the command of a shell tool call as the agent wrote it, and
// the folder it asked to run in, or "" if it named none; both are "" if the
// call is not found.
func asWritten(msgs []opencode.Message, messageID, callID string) (command, folder string) {
	for _, m := range msgs {
		if m.ID != messageID {
			continue
		}
		for _, part := range m.Content {
			if part.Type == "tool" && part.ID == callID {
				var in struct {
					Command string `json:"command"`
					Workdir string `json:"workdir"`
				}
				json.Unmarshal(part.State.Input, &in)
				return in.Command, in.Workdir
			}
		}
	}
	return "", ""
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
	return notPending(o.C.ReplyPermission(ctx, o.askedIn(id), id, "once", ""))
}

func (o *OpenCode) Refuse(ctx context.Context, id, reason string) error {
	return notPending(o.C.ReplyPermission(ctx, o.askedIn(id), id, "reject", reason))
}

func (o *OpenCode) Answer(ctx context.Context, id string, answers map[string]any) error {
	return notPending(o.C.ReplyForm(ctx, o.askedIn(id), id, answers))
}

func (o *OpenCode) Cancel(ctx context.Context, id, message string) error {
	return notPending(o.C.CancelForm(ctx, o.askedIn(id), id, message))
}

// askedIn is the session in which a request was made, as Pending last saw.
func (o *OpenCode) askedIn(request string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if s := o.asked[request]; s != "" {
		return s
	}
	return o.SessionID
}

// working lists the agent's session and those of the helpers that work for
// it now, or for one of its helpers. OpenCode gives each helper, which it
// calls a subagent, a session of its own, and what the helper asks is asked
// there. A session that the owner opened at the terminal is not a helper's:
// what it asks, it asks there.
func (o *OpenCode) working(ctx context.Context) ([]string, error) {
	active, err := o.C.Active(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{o.SessionID}
	for _, s := range active {
		if s == o.SessionID {
			continue
		}
		helper, err := o.isHelper(ctx, s)
		if err != nil {
			return nil, err
		}
		if helper {
			out = append(out, s)
		}
	}
	return out, nil
}

func (o *OpenCode) isHelper(ctx context.Context, session string) (bool, error) {
	o.mu.Lock()
	helper, known := o.helpers[session]
	o.mu.Unlock()
	if known {
		return helper, nil
	}
	for at, depth := session, 0; at != "" && depth < 10; depth++ {
		parent, err := o.C.Parent(ctx, at)
		if err != nil {
			return false, err
		}
		if at = parent; at == o.SessionID {
			helper = true
			break
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.helpers == nil {
		o.helpers = map[string]bool{}
	}
	o.helpers[session] = helper
	return helper, nil
}

func (o *OpenCode) SetRules(ctx context.Context, standing, commands []string) error {
	return o.C.SetPermissions(ctx, o.SessionID, DefaultRules(standing, commands))
}

func (o *OpenCode) Status(ctx context.Context) (Status, error) {
	msgs, err := o.untilUser(ctx)
	if err != nil || len(msgs) == 0 {
		return Status{}, err
	}
	active, err := o.C.Active(ctx)
	if err != nil {
		return Status{}, err
	}
	s := Status{LastActivity: time.UnixMilli(lastActivity(msgs[0]))}
	for _, m := range msgs {
		if m.Type == "idle" {
			s.LastOutcome = m.Outcome
			if m.Error != nil {
				s.LastReason = m.Error.Message
			}
			break
		}
	}
	s.Busy = slices.Contains(active, o.SessionID)
	if !s.Busy && cutOff(msgs) {
		s.LastOutcome, s.LastReason = "was cut off by a restart", ""
	}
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

// cutOff reports whether a conversation, newest message first, ends in the
// middle of a turn, though nothing works on it: OpenCode stopped there.
// Other records may follow a turn's end, such as that of the agent's model,
// which the bridge sets at every start.
func cutOff(msgs []opencode.Message) bool {
	for _, m := range msgs {
		switch m.Type {
		case "idle":
			return false
		case "user", "assistant", "synthetic":
			return true
		}
	}
	return false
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

// untilUser reads the conversation back to the newest message given to the
// agent. A long turn's own messages fill many pages.
func (o *OpenCode) untilUser(ctx context.Context) ([]opencode.Message, error) {
	return o.C.MessagesUntil(ctx, o.SessionID, func(msgs []opencode.Message) bool {
		return slices.ContainsFunc(msgs, func(m opencode.Message) bool { return m.Type == "user" })
	})
}

// roomLine finds the room in the line that the bridge puts above each
// message (Bridge.header), or above another agent's in a shared room
// (Bridge.peerText).
var roomLine = regexp.MustCompile(`^\[(?:Matrix message from \S+|Message from another agent, [^\n]*?,) in room (\S+), event `)

func (o *OpenCode) Ended(ctx context.Context, since string) ([]Answer, string, error) {
	// Back to the end that is known, or without one to the end before the
	// newest, and on to the message before it, which says where an answer
	// of the agent's own belongs.
	from := func(msgs []opencode.Message) int {
		ends := 0
		for i, m := range msgs {
			if m.Type != "idle" {
				continue
			}
			if ends++; m.ID == since || since == "" && ends == 2 {
				return i
			}
		}
		return -1
	}
	msgs, err := o.C.MessagesUntil(ctx, o.SessionID, func(msgs []opencode.Message) bool {
		i := from(msgs)
		return i >= 0 && slices.ContainsFunc(msgs[i:], func(m opencode.Message) bool { return m.Type == "user" })
	})
	if err != nil {
		return nil, "", err
	}
	end := slices.IndexFunc(msgs, func(m opencode.Message) bool { return m.Type == "idle" })
	if end < 0 {
		return nil, "", nil
	}
	start := from(msgs)
	if start < 0 {
		since = ""
		if start = from(msgs); start < 0 {
			start = len(msgs)
		}
	}
	// Oldest first from here.
	var out []Answer
	var turn Answer // the message in force
	take := func(m opencode.Message) {
		turn = Answer{Turn: m.ID, FromRoom: strings.HasPrefix(m.ID, opencode.PromptIDPrefix)}
		if r := roomLine.FindStringSubmatch(m.Prompt); r != nil {
			turn.Room = r[1]
		}
	}
	for i := len(msgs) - 1; i >= start; i-- {
		if msgs[i].Type == "user" {
			take(msgs[i])
		}
	}
	var last string // how the newest message of the agent's ended
	open := false
	for i := min(start, len(msgs)) - 1; i >= end; i-- {
		m := msgs[i]
		switch m.Type {
		case "user":
			// Words before more work, cut short by a message that the
			// owner put in between, are no answer.
			if open && last != "stop" {
				out[len(out)-1].Text = ""
			}
			take(m)
			out, open, last = append(out, turn), true, ""
		case "synthetic":
			// OpenCode's own message to the agent: the start of something
			// new when the agent had finished, and otherwise part of what
			// it is doing.
			if !open || last == "stop" {
				own := turn
				own.Own = true
				out, open, last = append(out, own), true, ""
			}
		case "assistant":
			if !open {
				continue
			}
			x := &out[len(out)-1]
			last = m.Finish
			if t := m.Text(); t != "" {
				x.TextID, x.Text = m.ID, t
			}
			for _, p := range m.Content {
				x.Replied = x.Replied || p.Type == "tool" && p.Name == replyToolName && p.State.Status == "completed"
			}
		case "idle":
			open, last = false, ""
		}
	}
	return out, msgs[end].ID, nil
}

func (o *OpenCode) Stranded(ctx context.Context) (Stranded, error) {
	var s Stranded
	active, err := o.C.Active(ctx)
	if err != nil || slices.Contains(active, o.SessionID) {
		return s, err
	}
	msgs, err := o.untilUser(ctx)
	if err != nil {
		return s, err
	}
	for i, m := range msgs {
		if m.Type == "idle" {
			// After a stop, what waits is meant to wait (Parked).
			if m.Outcome == "interrupted" {
				return s, nil
			}
			break
		}
		if m.Type == "user" {
			if strings.HasPrefix(m.ID, opencode.PromptIDPrefix) {
				s.Turn, s.Begun = m.ID, i > 0
			}
			break
		}
	}
	queue, err := o.C.Queue(ctx, o.SessionID)
	for _, q := range queue {
		if strings.HasPrefix(q.ID, opencode.PromptIDPrefix) {
			s.Queued = q.ID
			break
		}
	}
	return s, err
}

func (o *OpenCode) Release(ctx context.Context, queued string) error {
	if o.waitsElsewhere() {
		// Moving the conversation sets the agent going on its queue.
		return o.move(ctx)
	}
	return o.C.Release(ctx, o.SessionID, queued)
}

func (o *OpenCode) LastFailure(ctx context.Context) (Failure, error) {
	msgs, err := o.C.MessagesUntil(ctx, o.SessionID, func(msgs []opencode.Message) bool {
		i := slices.IndexFunc(msgs, func(m opencode.Message) bool { return m.Type == "idle" })
		return i >= 0 && (msgs[i].Outcome != "failed" ||
			slices.ContainsFunc(msgs[i:], func(m opencode.Message) bool { return m.Type == "user" }))
	})
	if err != nil {
		return Failure{}, err
	}
	// A newer turn may be running already, so the newest record of an end
	// need not be the newest message.
	var f Failure
	for _, m := range msgs {
		switch {
		case f.ID == "" && m.Type == "idle":
			if m.Outcome != "failed" {
				return Failure{}, nil
			}
			f.ID = m.ID
			if m.Error != nil {
				f.Reason = m.Error.Message
			}
		case f.ID != "" && m.Type == "user":
			f.FromRoom = strings.HasPrefix(m.ID, opencode.PromptIDPrefix)
			return f, nil
		}
	}
	return f, nil
}

func (o *OpenCode) FromRoom(ctx context.Context) (bool, error) {
	msgs, err := o.untilUser(ctx)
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
	msgs, err := o.untilUser(ctx)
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
			switch e.Type {
			case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
				// A helper's end settles what it asked.
				if sid := e.SessionID(); sid != "" && sid != o.SessionID {
					send(ctx, out, Event{Kind: "requests_changed"})
					return
				}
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

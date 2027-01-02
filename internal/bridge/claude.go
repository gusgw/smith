package bridge

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"smith/internal/channel"
	"smith/internal/name"
	"smith/internal/opencode"
)

// Claude drives the one conversation of an agent that runs Claude Code. It
// reaches Claude Code through the hub that the box's first program keeps
// (package channel): messages go in by Claude Code's channel, and its hooks
// tell what happens.
//
// Claude Code never says that it has a message, and cannot be asked what it
// has done. Its hooks alone tell, and one of them waits for the owner's
// answer when Claude Code asks something. So what OpenCode keeps of a conversation is kept here instead,
// in the bridge's own folder (claudeRecord): the messages that Claude Code
// has not taken up, its turns and how they ended, and what it asks.
type Claude struct {
	Socket string // the hub's, for the bridge
	// Tools do what the channel's tools are asked.
	Tools []opencode.Tool
	Now   func() time.Time

	path string
	mu   sync.Mutex // guards all below, and is held while the hub is sent to
	r    *claudeRecord
	conn net.Conn
	// open names the Claude Code that listens to the channel now: the number
	// of the hub's report that it does, or 0 if none listens.
	open int64
	// hold keeps the messages that wait until then: behind the bridge's own
	// about a turn that was cut off, and until Claude Code is at rest.
	hold time.Time
	last time.Time        // when Claude Code last did anything
	uses []channel.Report // the tools that run, oldest first
	// calls are the channel's tools at work here.
	calls map[string]bool
	// repeated is the newest tool call, and repeats how often in a row it
	// was made.
	repeated           string
	repeats            int
	standing, commands []string
	events             chan Event
}

// claudeRecord is what is kept of the conversation, over restarts.
type claudeRecord struct {
	Run     string          `json:"run"`  // the hub's life
	Seen    int64           `json:"seen"` // the last of its reports dealt with
	Waiting []claudeMessage `json:"waiting,omitempty"`
	Turns   []claudeTurn    `json:"turns,omitempty"` // newest last
	Asked   []claudeAsked   `json:"asked,omitempty"`
	Count   int             `json:"count"` // numbers turns and ends
}

// claudeMessage waits until Claude Code takes it up.
type claudeMessage struct {
	Event string    `json:"event"`
	Text  string    `json:"text"`
	At    time.Time `json:"at"`
	First bool      `json:"first,omitempty"` // the bridge's own, before the others
	Told  bool      `json:"told,omitempty"`  // the owner knows that it waits
	// Sent is the Claude Code that it was sent to last (Claude.open), in the
	// hub's life Run.
	Sent int64 `json:"sent,omitempty"`
}

// claudeTurn is what Claude Code did about one message. Turns that ended
// together have the same end, and only the newest of them the answer.
type claudeTurn struct {
	ID       string    `json:"id"`
	Run      string    `json:"run,omitempty"` // as Claude Code names it
	FromRoom bool      `json:"from_room,omitempty"`
	Own      bool      `json:"own,omitempty"`
	Room     string    `json:"room,omitempty"`
	Begun    bool      `json:"begun,omitempty"`
	Replied  bool      `json:"replied,omitempty"`
	Text     string    `json:"text,omitempty"`
	End      string    `json:"end,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	At       time.Time `json:"at"`
}

// claudeAsked is something that Claude Code asks and that waits for its
// answer: leave to use a tool, a question, or approval of a plan.
type claudeAsked struct {
	ID     string          `json:"id"` // the hub's
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"` // the tool's, whole
	Use    string          `json:"use,omitempty"`
	Folder string          `json:"folder,omitempty"`
	Helper bool            `json:"helper,omitempty"`
}

// How a turn ended, in the words of Status.
const (
	claudeDone    = "succeeded"
	claudeFailed  = "failed"
	claudeStopped = "interrupted"
	claudeCut     = "was cut off by a restart"
)

// Limits on what is kept of what the box tells: turns, the text of an
// answer, requests that wait, and the input of one.
const (
	maxTurns = 50
	maxText  = 256 << 10
	maxAsked = 50
	maxInput = 4 << 20
)

// tickEvery is how often it is seen whether a wait is over.
const tickEvery = 200 * time.Millisecond

// Waits that a test makes shorter.
var (
	// holdWait is how long messages wait behind the bridge's word about a
	// turn that was cut off, longer than WakeWait.
	holdWait = 30 * time.Second
	// restWait is how long after the end of a turn Claude Code takes a
	// message as the start of another, and no longer as part of the last.
	restWait = time.Second
	// untakenWait is how long a message waits before the owner is told.
	untakenWait = 2 * time.Minute
)

// Load reads the record in the bridge's folder, or starts an empty one.
func (c *Claude) Load(dir string) error {
	if c.Now == nil {
		c.Now = time.Now
	}
	c.calls, c.last = map[string]bool{}, c.Now()
	c.events = make(chan Event, 256)
	c.r = &claudeRecord{}
	c.path = filepath.Join(dir, "claude.json")
	return readRecord(c.path, c.r)
}

func (c *Claude) save() {
	if err := writeRecord(c.path, c.r); err != nil {
		log.Printf("writing the record of Claude Code's conversation: %v", err)
	}
}

// tell gives the bridge an event. The caller holds c.mu, so it never waits.
func (c *Claude) tell(e Event) {
	select {
	case c.events <- e:
	default:
		log.Printf("the bridge is behind; dropped %q", e.Kind)
	}
}

// Watch keeps the connection to the hub, and passes the bridge what happens,
// until ctx ends.
func (c *Claude) Watch(ctx context.Context, out chan<- Event) {
	var parts sync.WaitGroup
	defer parts.Wait()
	parts.Go(func() {
		for {
			select {
			case e := <-c.events:
				send(ctx, out, e)
			case <-ctx.Done():
				return
			}
		}
	})
	parts.Go(func() {
		t := time.NewTicker(tickEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				c.tick()
			case <-ctx.Done():
				return
			}
		}
	})
	said := false
	for ctx.Err() == nil {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "unix", c.Socket)
		if err == nil {
			said = false
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			err = c.listen(ctx, conn)
			stop()
			conn.Close()
		}
		if ctx.Err() == nil && !said {
			said = true
			log.Printf("the way to Claude Code is closed (%v); trying again", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (c *Claude) listen(ctx context.Context, conn net.Conn) error {
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 64<<20)
	for sc.Scan() {
		var u channel.Up
		if json.Unmarshal(sc.Bytes(), &u) != nil {
			continue
		}
		c.hear(ctx, conn, u)
	}
	c.mu.Lock()
	c.conn, c.open = nil, 0
	c.mu.Unlock()
	return sc.Err()
}

// say sends the hub something. The caller holds c.mu.
func (c *Claude) say(d channel.Down) error {
	if c.conn == nil {
		return errors.New("the way to Claude Code is closed")
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	c.conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
	_, err = c.conn.Write(append(b, '\n'))
	return err
}

// hear deals with one report of the hub's.
func (c *Claude) hear(ctx context.Context, conn net.Conn, u channel.Up) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u.Kind == channel.Hello {
		c.conn = conn
		if u.Run != c.r.Run {
			// The box has started again, and with it Claude Code.
			c.cut()
			c.r.Run, c.r.Seen = u.Run, 0
			for i := range c.r.Waiting {
				c.r.Waiting[i].Sent = 0
			}
			c.save()
		}
		if c.open = u.Open; c.open != 0 {
			c.opened()
		}
		return
	}
	if u.Kind == channel.Called && u.Call != nil {
		c.call(ctx, *u.Call)
		return
	}
	if u.Run != c.r.Run || u.N <= c.r.Seen {
		return
	}
	c.last = c.Now()
	keep := true
	switch {
	case u.Kind == channel.Opened:
		c.open = u.N
		c.opened()
	case u.Kind == channel.Closed:
		c.open = 0
		c.cut()
	case u.Kind == channel.Asked && u.Hook != nil:
		c.ask(u.Request, *u.Hook)
	case u.Kind == channel.Gone:
		keep = c.forget(func(a claudeAsked) bool { return a.ID == u.Request })
	case u.Kind == channel.Hook && u.Hook != nil:
		keep = c.hook(*u.Hook)
	}
	c.r.Seen = u.N
	if keep {
		c.save()
	}
	c.say(channel.Down{Kind: channel.Seen, N: u.N})
}

// opened is when a Claude Code listens that did not before, or a bridge
// finds one that does: what waits is sent, and the bridge catches up.
func (c *Claude) opened() {
	c.hold = time.Time{}
	if t := c.newest(); t != nil && t.Outcome == claudeCut && t.FromRoom {
		c.hold = c.Now().Add(holdWait)
	}
	c.flush()
	c.tell(Event{Kind: "reconnected"})
}

// flush sends the first message that waits, if Claude Code is at rest. A
// message that comes while it works is given to the model with the warning
// that it is not from its user and is not to be obeyed, so each has to begin
// a turn of its own.
func (c *Claude) flush() {
	if c.open == 0 || len(c.r.Waiting) == 0 || c.running() != nil || c.Now().Before(c.hold) {
		return
	}
	if m := &c.r.Waiting[0]; m.Sent != c.open {
		if c.say(channel.Down{Kind: channel.Message, Content: m.Text, Meta: map[string]string{"event": m.Event}}) == nil {
			m.Sent = c.open
			c.save()
		}
	}
}

// newest is the newest turn, and running the newest if it goes on.
func (c *Claude) newest() *claudeTurn {
	if n := len(c.r.Turns); n > 0 {
		return &c.r.Turns[n-1]
	}
	return nil
}

func (c *Claude) running() *claudeTurn {
	if t := c.newest(); t != nil && t.End == "" {
		return t
	}
	return nil
}

// begin begins a turn in a run of Claude Code's.
func (c *Claude) begin(run string, t claudeTurn) *claudeTurn {
	t.At, t.Run = c.Now(), run
	c.r.Turns = append(c.r.Turns, t)
	if n := len(c.r.Turns) - maxTurns; n > 0 {
		c.r.Turns = slices.Delete(c.r.Turns, 0, n)
	}
	c.repeated, c.repeats = "", 0
	return c.newest()
}

// own begins a turn of the agent's own, as when a command that it left in
// the background has ended. An answer of it belongs where the last one did.
func (c *Claude) own(run string) *claudeTurn {
	t := claudeTurn{Own: true}
	if before := c.newest(); before != nil {
		t.ID, t.FromRoom, t.Room = before.ID, before.FromRoom, before.Room
	}
	return c.begin(run, t)
}

// end ends the turn that runs, and those that it took up on the way.
func (c *Claude) end(run, outcome, text, reason string) {
	if c.running() == nil {
		if text == "" && reason == "" {
			return
		}
		c.own(run)
	}
	c.r.Count++
	end := fmt.Sprintf("end-%d", c.r.Count)
	for i := range c.r.Turns {
		if t := &c.r.Turns[i]; t.End == "" {
			t.End, t.Outcome = end, outcome
		}
	}
	t := c.newest()
	if len(text) > maxText {
		text = shorten(text, maxText)
	}
	t.Text, t.Reason = text, shorten(reason, maxText)
}

// cut is when Claude Code has gone, whatever it was doing.
func (c *Claude) cut() {
	if c.running() != nil {
		c.end("", claudeCut, "", "")
	}
	c.r.Asked, c.uses = nil, nil
}

// tag is the first line of a message as Claude Code takes it up, and its
// event names the message.
var (
	tag      = regexp.MustCompile(`^<channel source="(?:plugin:` + name.Name + `:)?` + name.Name + `"[^>]*>`)
	tagEvent = regexp.MustCompile(` event="([^"]*)"`)
)

// take is when Claude Code takes up a prompt: a message of the channel's,
// something of Claude Code's own, or what the owner typed at the terminal.
func (c *Claude) take(first, run string) {
	// Stopped, Claude Code takes up what waits at once, and tells of that
	// before it tells of the stop.
	if t := c.running(); t != nil && t.Run != "" && run != "" && t.Run != run {
		c.end(t.Run, claudeStopped, "", "")
		c.ended(claudeStopped, true)
	}
	t := tag.FindString(first)
	if t == "" {
		if strings.HasPrefix(first, "<") {
			if c.running() == nil {
				c.own(run)
			}
			return
		}
		c.r.Count++
		c.begin(run, claudeTurn{ID: fmt.Sprintf("terminal-%d", c.r.Count)})
		return
	}
	g := tagEvent.FindStringSubmatch(t)
	if g == nil {
		// The bridge's own word, about what goes on.
		if c.running() == nil {
			c.own(run)
		}
		return
	}
	event := html.UnescapeString(g[1])
	turn := claudeTurn{ID: opencode.PromptID(event), FromRoom: true}
	if i := slices.IndexFunc(c.r.Waiting, func(m claudeMessage) bool { return m.Event == event }); i >= 0 {
		if r := roomLine.FindStringSubmatch(c.r.Waiting[i].Text); r != nil {
			turn.Room = r[1]
		}
		c.r.Waiting = slices.Delete(c.r.Waiting, i, i+1)
	} else if slices.ContainsFunc(c.r.Turns, func(o claudeTurn) bool { return o.ID == turn.ID && o.End == "" }) {
		return
	}
	c.begin(run, turn)
}

// hook deals with what a hook told, and reports whether the record changed.
func (c *Claude) hook(r channel.Report) bool {
	switch r.Event {
	case "PreToolUse":
		c.uses = append(c.uses, r)
		if r.Helper != "" {
			return false
		}
		if call := r.Tool + " " + callText(r.Input); call == c.repeated {
			c.repeats++
		} else {
			c.repeated, c.repeats = call, 1
		}
		t := c.running()
		if t == nil {
			t = c.own(r.Run)
		} else if t.Begun {
			return false
		}
		t.Begun = true
	case "PostToolUse", "PostToolUseFailure":
		c.uses = slices.DeleteFunc(c.uses, func(u channel.Report) bool { return u.Use == r.Use })
		return c.forget(func(a claudeAsked) bool { return a.Use != "" && a.Use == r.Use })
	case "UserPromptSubmit":
		if r.Helper == "" {
			c.take(r.Prompt, r.Run)
		}
	case "Stop":
		c.end(r.Run, claudeDone, r.Last, "")
		c.ended(claudeDone, len(r.Background) > 0)
	case "StopFailure":
		c.end(r.Run, claudeFailed, "", cmp.Or(r.Details, r.Last, r.Error))
		c.ended(claudeFailed, false)
	case "Interrupt":
		// Of a run whose end is known, it says nothing new.
		if t := c.running(); t == nil || t.Run != r.Run {
			return false
		}
		c.end(r.Run, claudeStopped, "", "")
		c.ended(claudeStopped, false)
	case "SessionStart":
		// A conversation that is made shorter goes on.
		if r.Source != "compact" {
			c.cut()
		}
	case "SessionEnd":
		c.cut()
	default:
		return false
	}
	return true
}

// ended is what follows a turn's end: what it asked no longer waits, but for
// what helpers ask that work on.
func (c *Claude) ended(outcome string, helpers bool) {
	c.uses = slices.DeleteFunc(c.uses, func(u channel.Report) bool { return u.Helper == "" || !helpers })
	c.hold = c.Now().Add(restWait)
	c.forget(func(a claudeAsked) bool { return !a.Helper || !helpers })
	c.tell(Event{Kind: "turn_ended", Outcome: outcome})
}

// forget drops requests that no longer wait, with the hooks that wait for
// them, and reports whether any did.
func (c *Claude) forget(gone func(claudeAsked) bool) bool {
	n := len(c.r.Asked)
	for _, a := range c.r.Asked {
		if gone(a) {
			c.say(channel.Down{Kind: channel.Answer, Request: a.ID})
		}
	}
	if c.r.Asked = slices.DeleteFunc(c.r.Asked, gone); len(c.r.Asked) == n {
		return false
	}
	c.tell(Event{Kind: "requests_changed"})
	return true
}

// ask takes up something that Claude Code asks. What the owner has allowed
// already is answered at once.
func (c *Claude) ask(id string, r channel.Report) {
	a := claudeAsked{ID: id, Tool: r.Tool, Input: r.Input, Folder: r.Folder, Helper: r.Helper != ""}
	if len(a.Input) > maxInput || len(c.r.Asked) >= maxAsked {
		c.tell(Event{Kind: "at_terminal", ID: id, Text: fmt.Sprintf("Claude Code asks for your leave to use %s, with more than can be shown here.", shown(r.Tool, 100))})
		return
	}
	if req := a.request(); req.Kind == "permission" && c.permits(req) &&
		c.say(channel.Down{Kind: channel.Answer, Request: id, Decision: &channel.Decision{Behavior: "allow"}}) == nil {
		return
	}
	// The request does not say which use of the tool it is about.
	for _, u := range c.uses {
		if u.Tool == r.Tool && string(u.Input) == string(r.Input) && !slices.ContainsFunc(c.r.Asked, func(o claudeAsked) bool { return o.Use == u.Use }) {
			a.Use = u.Use
			break
		}
	}
	c.r.Asked = append(c.r.Asked, a)
	c.tell(Event{Kind: "requests_changed"})
}

// tick does what only time brings.
func (c *Claude) tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.Now()
	if !c.hold.IsZero() && !now.Before(c.hold) {
		c.hold = time.Time{}
		c.flush()
	}
	if c.running() != nil {
		return
	}
	for i := range c.r.Waiting {
		m := &c.r.Waiting[i]
		if m.Told || m.First || now.Sub(m.At) < untakenWait || now.Sub(c.last) < untakenWait {
			continue
		}
		m.Told = true
		why := "Claude Code has not taken up your message yet. Something may be open at its terminal, such as a question or a menu."
		if c.open == 0 {
			why = "Claude Code is not ready to take your message. It may be waiting at its terminal, for a login or an answer."
		}
		c.tell(Event{Kind: "at_terminal", ID: m.Event, Text: why + " Your message is kept, and is given to it as soon as it can take it."})
		c.save()
		return
	}
}

// call does what one of the channel's tools is asked, and tells its result.
// A call is told again at each connection until then.
func (c *Claude) call(ctx context.Context, call channel.Call) {
	if c.calls[call.ID] {
		return
	}
	c.calls[call.ID] = true
	go func() {
		text, err := "", fmt.Errorf("there is no tool %q", call.Tool)
		for _, t := range c.Tools {
			if t.Name != call.Tool {
				continue
			}
			var args map[string]any
			if err = json.Unmarshal(call.Arguments, &args); err == nil {
				text, err = t.Handler(ctx, args, "")
			}
		}
		d := channel.Down{Kind: channel.Result, Call: call.ID, Text: text}
		if err != nil {
			d.Text, d.Failed = err.Error(), true
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if t := c.running(); err == nil && t != nil {
			t.Replied = true
			c.save()
		}
		// If the connection is gone, the call comes again with the next.
		if c.say(d) != nil {
			delete(c.calls, call.ID)
		}
	}()
}

// Prompt keeps a message until Claude Code takes it up, and sends it when its
// turn comes. One that is to steer Claude Code stops what it does, and comes
// before all others.
func (c *Claude) Prompt(_ context.Context, eventID, text string, steer bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := opencode.PromptID(eventID)
	if slices.ContainsFunc(c.r.Waiting, func(m claudeMessage) bool { return m.Event == eventID }) ||
		slices.ContainsFunc(c.r.Turns, func(t claudeTurn) bool { return t.ID == id && !t.Own }) {
		return nil
	}
	own := strings.HasPrefix(text, "[From the bridge")
	m := claudeMessage{Event: eventID, Text: text, At: c.Now(), First: own}
	if steer {
		c.r.Waiting = slices.Insert(c.r.Waiting, 0, m)
		c.hold = time.Time{}
	} else {
		c.r.Waiting = append(c.r.Waiting, m)
	}
	if err := writeRecord(c.path, c.r); err != nil {
		c.r.Waiting = slices.DeleteFunc(c.r.Waiting, func(o claudeMessage) bool { return o.Event == eventID })
		return err
	}
	if steer && c.running() != nil {
		return c.say(channel.Down{Kind: channel.Interrupt})
	}
	c.flush()
	return nil
}

// reachWait is how long an answer, or a stop, waits for the way to Claude Code
// to open: the bridge may just have been started.
const reachWait = 10 * time.Second

func (c *Claude) reach(ctx context.Context) {
	for end := time.Now().Add(reachWait); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(20 * time.Millisecond) {
		c.mu.Lock()
		there := c.conn != nil
		c.mu.Unlock()
		if there {
			return
		}
	}
}

// Interrupt stops the turn that runs, as Esc at the terminal does.
func (c *Claude) Interrupt(ctx context.Context) error {
	c.reach(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running() == nil {
		return nil
	}
	return c.say(channel.Down{Kind: channel.Interrupt})
}

func (c *Claude) Pending(context.Context) ([]Request, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Request
	for _, a := range c.r.Asked {
		out = append(out, a.request())
	}
	return out, nil
}

// answer gives a decision on something that waits.
func (c *Claude) answer(ctx context.Context, id string, decide func(claudeAsked) (*channel.Decision, error)) error {
	c.reach(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.r.Asked, func(a claudeAsked) bool { return a.ID == id })
	if i < 0 {
		return ErrNotPending
	}
	a := c.r.Asked[i]
	d, err := decide(a)
	if err != nil {
		return err
	}
	if err := c.say(channel.Down{Kind: channel.Answer, Request: id, Decision: d}); err != nil {
		return err
	}
	c.r.Asked = slices.Delete(c.r.Asked, i, i+1)
	if d.Behavior == "deny" { // of a tool that is not used, no hook tells
		c.uses = slices.DeleteFunc(c.uses, func(u channel.Report) bool { return a.Use != "" && u.Use == a.Use })
	}
	c.last = c.Now()
	c.save()
	return nil
}

func (c *Claude) Allow(ctx context.Context, id string) error {
	return c.answer(ctx, id, func(a claudeAsked) (*channel.Decision, error) {
		d := &channel.Decision{Behavior: "allow"}
		if a.Tool == "ExitPlanMode" {
			d.Input = a.Input // without it, the terminal still waits
		}
		return d, nil
	})
}

func (c *Claude) Refuse(ctx context.Context, id, reason string) error {
	return c.answer(ctx, id, func(claudeAsked) (*channel.Decision, error) {
		return &channel.Decision{Behavior: "deny", Message: "Refused from the Matrix room: " + reason}, nil
	})
}

func (c *Claude) Cancel(ctx context.Context, id, message string) error {
	return c.Refuse(ctx, id, message)
}

// Answer answers a question: its input goes back with the answers in it.
func (c *Claude) Answer(ctx context.Context, id string, answers map[string]any) error {
	return c.answer(ctx, id, func(a claudeAsked) (*channel.Decision, error) {
		var in map[string]json.RawMessage
		if err := json.Unmarshal(a.Input, &in); err != nil {
			return nil, err
		}
		given := map[string]string{}
		for _, q := range a.request().Questions {
			text, _ := answers[q.Key].(string)
			given[q.Key] = chosen(q, text)
		}
		b, err := json.Marshal(given)
		if err != nil {
			return nil, err
		}
		in["answers"] = b
		b, err = json.Marshal(in)
		return &channel.Decision{Behavior: "allow", Input: b}, err
	})
}

// chosen turns several numbers, for a question that takes several answers,
// into the options that they name.
func chosen(q Question, text string) string {
	if !q.Multiple {
		return text
	}
	var out []string
	for _, w := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(w)
		if err != nil || n < 1 || n > len(q.Options) {
			return text
		}
		out = append(out, q.Options[n-1])
	}
	return strings.Join(out, ", ")
}

// SetRules keeps what the owner has allowed: Claude Code asks, and is
// answered at once.
func (c *Claude) SetRules(_ context.Context, standing, commands []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.standing, c.commands = standing, commands
	return nil
}

// permits reports whether the owner has allowed a request already, by a
// standing permission or with "run CODE".
func (c *Claude) permits(r Request) bool {
	if r.Action == "shell" && slices.Contains(c.commands, r.Resources[0]) {
		return true
	}
	return slices.ContainsFunc(c.standing, func(s string) bool {
		action, pattern, ok := strings.Cut(s, ":")
		if !ok || action != r.Action || len(r.Resources) != 1 {
			return false
		}
		res := r.Resources[0]
		if res == pattern {
			return true
		}
		// A pattern that leaves a part open must not let a second command
		// in by it, nor a path that leads elsewhere.
		if action == "shell" && strings.ContainsAny(res, ";&|<>$`()\n\r\\") || len(r.Paths) > 0 && filepath.Clean(res) != res {
			return false
		}
		p := strings.NewReplacer(`\*`, `.*`, `\?`, `.`).Replace(regexp.QuoteMeta(pattern))
		m, err := regexp.MatchString(`(?s)^`+p+`$`, res)
		return err == nil && m
	})
}

func (c *Claude) Status(context.Context) (Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Status{LastActivity: c.last, Queued: len(c.r.Waiting)}
	for i := len(c.r.Turns) - 1; i >= 0; i-- {
		if t := c.r.Turns[i]; t.End != "" {
			s.LastOutcome, s.LastReason = t.Outcome, t.Reason
			break
		}
	}
	if t := c.running(); t != nil {
		s.Busy, s.Turn, s.Repeats, s.Repeated = true, t.ID, c.repeats, c.repeated
		if n := len(c.uses); n > 0 {
			s.Running = c.uses[n-1].Tool
		}
	}
	return s, nil
}

func (c *Claude) LastFailure(context.Context) (Failure, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.r.Turns) - 1; i >= 0; i-- {
		if t := c.r.Turns[i]; t.End != "" {
			if t.Outcome != claudeFailed {
				break
			}
			return Failure{ID: t.End, Reason: t.Reason, FromRoom: t.FromRoom}, nil
		}
	}
	return Failure{}, nil
}

func (c *Claude) FromRoom(context.Context) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.newest()
	return t != nil && t.FromRoom, nil
}

func (c *Claude) CurrentTurn(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.newest(); t != nil {
		return t.ID, nil
	}
	return "", nil
}

func (c *Claude) Ended(_ context.Context, since string) ([]Answer, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	end, from := "", 0
	for i, t := range c.r.Turns {
		if t.End != "" {
			end = t.End
		}
		if t.End != "" && t.End == since {
			from = i + 1
		}
	}
	// Before the first look there is no end to go on from, and all that has
	// ended is new. An end that is not known any more leaves the newest.
	if from == 0 && since != "" {
		from = max(0, slices.IndexFunc(c.r.Turns, func(t claudeTurn) bool { return t.End == end }))
	}
	var out []Answer
	for _, t := range c.r.Turns[from:] {
		if t.End != "" {
			out = append(out, Answer{Turn: t.ID, Own: t.Own, FromRoom: t.FromRoom, Room: t.Room, Replied: t.Replied,
				TextID: t.End + "-" + t.ID, Text: t.Text})
		}
	}
	return out, end, nil
}

func (c *Claude) Stranded(context.Context) (Stranded, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var s Stranded
	t := c.newest()
	// Without a Claude Code that listens, nothing can be set going.
	if c.open == 0 || c.running() != nil || slices.ContainsFunc(c.r.Waiting, func(m claudeMessage) bool { return m.First }) {
		return s, nil
	}
	if t != nil && t.Outcome == claudeCut && t.FromRoom {
		s.Turn = t.ID
		s.Begun = slices.ContainsFunc(c.r.Turns, func(o claudeTurn) bool { return o.End == t.End && o.Begun })
	}
	for _, m := range c.r.Waiting {
		if m.Sent != c.open {
			s.Queued = m.Event
			break
		}
	}
	return s, nil
}

func (c *Claude) Release(context.Context, string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = time.Time{}
	c.flush()
	return nil
}

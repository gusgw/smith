// Package bridge connects an agent's granted rooms to the agent: the
// owner's messages become prompts, the agent's replies and permission
// requests go to the room, and the owner's answers and commands come back.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"smith/internal/khproto"
	"smith/internal/opencode"
	"smith/internal/tally"
)

// Room is where the bridge posts: the key holder, or a fake in tests.
type Room interface {
	Send(ctx context.Context, s khproto.Send) (string, error)
	SendFile(ctx context.Context, s khproto.SendFile) (string, error)
	SendPoll(ctx context.Context, s khproto.SendPoll) (string, error)
	EndPoll(ctx context.Context, s khproto.EndPoll) (string, error)
}

// Config describes the agent the bridge serves.
type Config struct {
	Agent     string // the agent's name, for messages and grant hints
	Command   string // the command line's name, for grant hints
	Owner     string // the owner's Matrix id
	Directory string // the agent's working folder in the box
	Pin       string // the hosts its model is pinned to, in words, if any
	Program   string // what the agent runs, such as OpenCode
	// AllowsFile holds the owner's standing permissions, one ACTION:PATTERN
	// per line, written by the root service when an allow grant changes.
	AllowsFile string
	// FoldersFile holds the folders the owner has granted, one PATH or
	// PATH:ro per line, written by the root service when a folder grant
	// changes. A request says where each of its paths lies among them.
	FoldersFile string
	// BacklogMessages and BacklogAge say what counts as a backlog: more
	// waiting messages than the one, or any that waited longer than the
	// other. Zero means DefaultBacklogMessages and DefaultBacklogAge.
	BacklogMessages int
	BacklogAge      time.Duration
	// InboxDir is the folder where the bridge puts the owner's files, and
	// InboxBox the same folder as the box sees it, read-only. A file is
	// kept InboxDays days, or DefaultInboxDays if that is zero.
	InboxDir, InboxBox string
	InboxDays          int
	// Speech transcribes the owner's voice messages; nil if no
	// speech-to-text endpoint is set.
	Speech *Speech
	// OutboxDir is the folder where the agent puts files for the owner,
	// and OutboxBox the same folder as the box sees it. SendDir is where
	// the bridge leaves a file for the key holder to send. A file larger
	// than MaxFileBytes is not sent, nor one that holds a secret listed in
	// SecretsFile, which the root service writes.
	OutboxDir, OutboxBox, SendDir string
	MaxFileBytes                  int64
	SecretsFile                   string
	Now                           func() time.Time
	// JudgeSocket is the socket of the agent's judge, which is told of each
	// permission request and records what it would have decided; empty if
	// the agent has none. JudgeWait is how long the bridge waits for it to
	// take a request, or JudgeWait's own default if zero.
	JudgeSocket string
	JudgeWait   time.Duration
	// SharedFile lists the rooms that the agent shares with other agents
	// of its owner's, and for each the agents that share it: a line ROOM,
	// and a line ROOM NAME ACCOUNT for each of them. The root service
	// writes it when such a grant changes. SharedMessages, SharedPair and
	// SharedLife are the budgets of an exchange between agents there; zero
	// means DefaultSharedMessages, DefaultSharedPair and DefaultSharedLife.
	SharedFile                 string
	SharedMessages, SharedPair int
	SharedLife                 time.Duration
	// Durable makes the agent's acceptance of a message last through a
	// power cut before the message is acknowledged: OpenCode's database is
	// safe from a crash, not from a cut. Nil does
	// nothing.
	Durable func() error
}

// WakeWait is how long a message the agent never began to answer must stay
// so before the bridge wakes the agent for it, so that a turn just starting
// is not mistaken for one that never will.
var WakeWait = 5 * time.Second

// Timing of reminders and expiry.
var (
	FirstReminder  = 10 * time.Minute
	SecondReminder = 60 * time.Minute
	Expiry         = 4 * time.Hour
	RunAllowance   = 12 * time.Hour
)

// Bridge serves one agent.
type Bridge struct {
	cfg     Config
	agent   Agent
	state   *State
	records *Records

	// passing is held while the agent's answers are passed on, or the
	// agent is set going again: catch-ups can overlap, as at the bridge's
	// start and its first connection to OpenCode. It comes before mu.
	passing sync.Mutex

	mu   sync.Mutex // guards state, room, noPolls, unacked, repeats, said and the rules' record
	room Room
	// said are the owner's newest messages to the agent, for the judge, and
	// resting the month for which the room is being told that the judge
	// rests. judging counts what is on its way to the judge.
	said    []said
	resting string
	judging sync.WaitGroup
	// noPolls is set when the key holder cannot post polls.
	noPolls bool
	// unacked is set from handing a message from a room to the agent until
	// it is safely accepted and acknowledged; replies wait for it.
	unacked bool
	// repeats is the number of identical replies refused since the owner's
	// last message; the replies sent are in the state.
	repeats int
	// toolsUp is closed once OpenCode has connected to the reply tool.
	toolsUp   chan struct{}
	toolsOnce sync.Once
	// rules records the rules last given to the agent, and allowsErr and
	// foldersErr the last failure to read the standing permissions and the
	// granted folders, each logged once.
	rules, allowsErr, foldersErr string
	refusal                      struct {
		code string
		at   time.Time
	}
	// stopped is when the owner last stopped the agent's turn from the
	// room, and relisted the requests last listed again, and when.
	stopped time.Time
	// active is the latest moment the bridge itself knows the agent was
	// not stuck: the bridge's own start, or a request settled.
	active time.Time
	// releasing is set while held messages are being passed on.
	releasing bool
	// swept is when the inbox was last cleared of old files, and sends
	// when the agent's files of the last hour were sent.
	swept    time.Time
	sends    []time.Time
	relisted struct {
		codes string
		at    time.Time
	}
	// self is the agent's own Matrix id, and sharedKeys whether its key
	// holder handles rooms shared between agents; shared is the record of
	// the exchanges there, and sharedErr the last failure to read the list
	// of such rooms, logged once (shared.go).
	self       string
	sharedKeys bool
	giving     sync.Mutex // held while other agents' messages are given
	shared     *sharedRecord
	sharedErr  string
}

// New returns a bridge. The room is set when the key holder connects.
func New(cfg Config, agent Agent, state *State, records *Records) *Bridge {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Program == "" {
		cfg.Program = "OpenCode"
	}
	return &Bridge{cfg: cfg, agent: agent, state: state, records: records, toolsUp: make(chan struct{}),
		active: cfg.Now(), shared: loadShared(sharedDir(state))}
}

// SetOwner records the owner's Matrix id, which the key holder reports.
func (b *Bridge) SetOwner(owner string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cfg.Owner = owner
}

// SetRoom sets or clears where the bridge posts.
func (b *Bridge) SetRoom(r Room) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.room, b.noPolls = r, false
}

func (b *Bridge) send(ctx context.Context, s khproto.Send) (string, error) {
	// The key holder may be restarting: wait for it while the caller's
	// time allows, rather than fail at once.
	var r Room
	if s.Room == "" {
		s.Room = b.roomNow(ctx)
	}
	for {
		b.mu.Lock()
		r = b.room
		b.mu.Unlock()
		if r != nil {
			break
		}
		select {
		case <-ctx.Done():
			return "", errors.New("the key holder is not connected")
		case <-time.After(200 * time.Millisecond):
		}
	}
	if s.Room == "" {
		return "", errors.New("no room to send to yet")
	}
	// Edits and formatted messages are the bridge's own, and short.
	if len(s.Body) <= MaxPart || s.Replaces != "" || s.HTML != "" {
		return r.Send(ctx, s)
	}
	// A longer message goes in numbered parts, in order. Each part's request
	// id is made from the message's, so that a part sent again after a
	// restart is still sent once. The first part's event id stands for all.
	parts := splitText(s.Body, MaxPart-len("(99/99) "))
	var first string
	for i, text := range parts {
		part := s
		part.Request = fmt.Sprintf("%s-part%d", s.Request, i+1)
		part.Body = fmt.Sprintf("(%d/%d) %s", i+1, len(parts), text)
		id, err := r.Send(ctx, part)
		if err != nil {
			return first, fmt.Errorf("part %d of %d: %w", i+1, len(parts), err)
		}
		if i == 0 {
			first = id
		}
	}
	return first, nil
}

// MaxPart is the most text one message carries. A Matrix event may be at
// most 65,536 bytes, and encryption makes the text about a third longer.
const MaxPart = 16000

// splitText cuts text into pieces of at most n bytes, at a break between
// paragraphs if it can, else between lines, else between words, and never
// inside a character.
func splitText(text string, n int) []string {
	var parts []string
	for len(text) > n {
		cut := -1
		for _, sep := range []string{"\n\n", "\n", " "} {
			if i := strings.LastIndex(text[:n], sep); i > n/2 {
				cut = i
				break
			}
		}
		if cut < 0 {
			cut = n
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		parts = append(parts, strings.TrimRight(text[:cut], " \n"))
		text = strings.TrimLeft(text[cut:], " \n")
	}
	if text != "" {
		parts = append(parts, text)
	}
	return parts
}

func randomID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// say posts a short notice from the bridge itself.
func (b *Bridge) say(ctx context.Context, room, request, text string) {
	if _, err := b.send(ctx, khproto.Send{Request: request, Room: room, Body: text}); err != nil {
		log.Printf("posting a notice: %v", err)
	}
}

// HandleMessage takes one message from the owner. It returns nil once the
// message is fully handled, after which the caller acknowledges it; an
// error means it was not, and it will come again.
func (b *Bridge) HandleMessage(ctx context.Context, m *khproto.Message) error {
	// A room shared between agents has rules of its own, and so has
	// whatever another agent wrote (shared.go).
	if room := b.sharedRoom(m.Room); room != nil || m.Peer || m.Shared {
		return b.handleShared(ctx, m, room)
	}
	return b.handle(ctx, m, nil)
}

// handle takes a message of the owner's that is for this agent. In a room
// shared between agents, address gives the message's text without the
// names that it begins with.
func (b *Bridge) handle(ctx context.Context, m *khproto.Message, address func(string) string) error {
	msgtype, text := textOf(m)
	b.mu.Lock()
	b.state.LastRoom = m.Room
	err := b.state.Save()
	b.mu.Unlock()
	if err != nil {
		return err
	}
	// A vote in a request's poll answers that request and nothing else.
	// It waits in a backlog as a typed answer would.
	if m.Vote != nil {
		if len(m.Vote) == 0 {
			log.Printf("passed over %s: a vote with no choice", m.EventID)
			return nil
		}
		if kept, err := b.keepBack(ctx, m, "", false); kept || err != nil {
			return err
		}
		return b.pass(ctx, m, "", false)
	}
	// Only the owner's own typed words can be a command or an answer: a
	// file's caption never is, nor what a machine heard in a recording.
	var body string
	promptOnly := false
	switch {
	case slices.Contains([]string{"m.text", "m.notice", "m.emote"}, msgtype):
		body = stripReplyFallback(text)
		if address != nil {
			body = address(body)
		}
		if strings.TrimSpace(body) == "" {
			log.Printf("passed over %s: it is empty", m.EventID)
			return nil
		}
	case slices.Contains(fileTypes, msgtype):
		var ok bool
		if body, ok, err = b.takeFile(ctx, m, msgtype); err != nil || !ok {
			return err
		}
		promptOnly = true
	default:
		log.Printf("passed over %s: messages of type %q are not handled", m.EventID, msgtype)
		b.say(ctx, m.Room, "notype-"+m.EventID, "That kind of message cannot be passed on to the agent, which has not seen it.")
		return nil
	}
	if kept, err := b.keepBack(ctx, m, body, promptOnly); kept || err != nil {
		return err
	}
	return b.pass(ctx, m, body, promptOnly)
}

// pass acts on a message as it arrives: a command or an answer is carried
// out, and anything else becomes a prompt for the agent.
func (b *Bridge) pass(ctx context.Context, m *khproto.Message, body string, promptOnly bool) error {
	if m.Vote != nil {
		return b.vote(ctx, m)
	}
	if !promptOnly {
		if handled, err := b.command(ctx, m, body); handled || err != nil {
			return err
		}
	}
	if !promptOnly {
		b.noteSaid(m.EventID, body)
	}
	b.newPrompt(m.EventID)
	b.setUnacked(true)
	b.noteRoom(m.EventID, m.Room)
	return b.agent.Prompt(ctx, m.EventID, b.header(m)+body, false)
}

// setUnacked records whether a message from a room is in the agent's hands
// but not yet safely accepted and acknowledged.
func (b *Bridge) setUnacked(v bool) {
	b.mu.Lock()
	b.unacked = v
	b.mu.Unlock()
}

// AdmitWait is the longest a reply waits for the message that started its
// turn to be safely accepted and acknowledged.
var AdmitWait = 30 * time.Second

// waitAdmitted holds a reply until the message that started its turn is
// on disk in OpenCode and acknowledged to the key holder, which takes
// milliseconds. Sent sooner, a reply could go out for a message that a power
// cut then makes the key holder deliver again, to be answered twice (found
// by test/poweroff).
func (b *Bridge) waitAdmitted(ctx context.Context) {
	deadline := time.Now().Add(AdmitWait)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		b.mu.Lock()
		waiting := b.unacked
		b.mu.Unlock()
		if !waiting {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Parked explains what OpenCode does after a stop: messages queued behind
// the stopped turn wait for the owner's next message, as OpenCode's
// session/execution.ts does. NotParked is what Claude Code does.
const (
	Parked    = "Any messages you sent while it was busy wait until you write again."
	NotParked = "It now takes up any messages you sent while it was busy."
)

func (b *Bridge) parked() string {
	if b.claude() {
		return NotParked
	}
	return Parked
}

// claude reports whether the agent runs Claude Code.
func (b *Bridge) claude() bool { _, ok := b.agent.(*Claude); return ok }

// MaxRepeats is how many identical replies are held back before the
// agent's turn is stopped.
const MaxRepeats = 3

// newPrompt starts the record of replies afresh for a new message.
func (b *Bridge) newPrompt(turn string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state.Turn = turn
	b.state.Sent = nil
	b.state.SentFiles = nil
	b.state.Save()
	b.repeats = 0
}

// header tells the model where a message comes from, because OpenCode never
// shows it the prompt's details.
func (b *Bridge) header(m *khproto.Message) string {
	t := time.UnixMilli(m.TS).UTC().Format("2006-01-02 15:04 UTC")
	return fmt.Sprintf("[Matrix message from %s in room %s, event %s, at %s]\n", m.Sender, m.Room, m.EventID, t) + b.sharedNote(m.Room)
}

// stripReplyFallback removes the quoted lines Matrix clients put at the top
// of a reply, so that quoted text is never taken as an answer.
func stripReplyFallback(body string) string {
	lines := strings.Split(body, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], ">") {
		i++
	}
	if i > 0 && i < len(lines) && lines[i] == "" {
		i++
	}
	return strings.Join(lines[i:], "\n")
}

var (
	answerRe   = regexp.MustCompile(`(?is)^\s*(yes|no|run|cancel|always)\s+([a-z]{2})\b\s*(.*)$`)
	questionRe = regexp.MustCompile(`(?is)^\s*([a-z]{2})\s+(.+)$`)
)

// command handles room commands and answers, which never reach the model.
// It reports whether the body was one.
func (b *Bridge) command(ctx context.Context, m *khproto.Message, body string) (bool, error) {
	text := strings.TrimSpace(body)
	reply := func(s string) { b.say(ctx, m.Room, "re-"+m.EventID, s) }
	switch {
	case strings.EqualFold(text, "!status"):
		reply(b.statusText(ctx) + b.sharedStatus(m.Room))
		return true, nil
	case strings.EqualFold(text, "!stop"):
		if err := b.agent.Interrupt(ctx); err != nil {
			reply("I could not stop the agent: " + err.Error())
		} else {
			b.mu.Lock()
			b.stopped = b.cfg.Now()
			b.mu.Unlock()
			reply("Stopped the agent's current turn. " + b.parked())
		}
		return true, nil
	case len(text) > 5 && strings.EqualFold(text[:5], "!now "):
		b.noteSaid(m.EventID, text[5:])
		b.newPrompt(m.EventID)
		b.setUnacked(true)
		b.noteRoom(m.EventID, m.Room)
		return true, b.agent.Prompt(ctx, m.EventID, b.header(m)+strings.TrimSpace(text[5:]), true)
	}
	if g := answerRe.FindStringSubmatch(text); g != nil {
		code := strings.ToUpper(g[2])
		b.mu.Lock()
		p := b.state.Pending[code]
		b.mu.Unlock()
		if p != nil && p.Kind == "backlog" {
			return true, b.answerBacklog(ctx, m, strings.ToLower(g[1]), p)
		}
		if p != nil {
			b.answer(ctx, m, strings.ToLower(g[1]), p, strings.TrimSpace(g[3]))
			return true, nil
		}
		if strings.EqualFold(g[1], "always") || b.state.Used[code] {
			reply(fmt.Sprintf("No request is waiting with code %s.", code))
			return true, nil
		}
	}
	if g := questionRe.FindStringSubmatch(text); g != nil {
		code := strings.ToUpper(g[1])
		b.mu.Lock()
		p := b.state.Pending[code]
		b.mu.Unlock()
		if p != nil && p.Kind == "question" {
			b.answerQuestion(ctx, m, p, strings.TrimSpace(g[2]))
			return true, nil
		}
	}
	return false, nil
}

func (b *Bridge) answer(ctx context.Context, m *khproto.Message, verb string, p *Pending, rest string) {
	reply := func(s string) { b.say(ctx, m.Room, "re-"+m.EventID, s) }
	if verb == "always" {
		reply(fmt.Sprintf("Permanent permissions are made at the terminal: %s grant %s allow PATTERN. The request %s is still waiting for yes, run or no.",
			b.cfg.Command, b.cfg.Agent, p.Code))
		return
	}
	if p.Kind == "question" {
		if verb != "cancel" {
			reply(fmt.Sprintf("%s is a question: answer with %s and the number of your choice, or cancel %s.", p.Code, p.Code, p.Code))
			return
		}
		msg := rest
		if msg == "" {
			msg = "The owner cancelled the question."
		}
		b.settle(ctx, p, "cancelled", b.agent.Cancel(ctx, p.RequestID, msg))
		return
	}
	var err error
	var outcome string
	switch verb {
	case "yes":
		err, outcome = b.agent.Allow(ctx, p.RequestID), "allowed once"
	case "run":
		var req Request
		if r := b.find(ctx, p.RequestID); r != nil {
			req = *r
		}
		if !req.exact() {
			reply(fmt.Sprintf("run applies only to a single command that is shown whole and holds no * or ?, which would allow others too; answer yes %s or no %s.", p.Code, p.Code))
			return
		}
		b.mu.Lock()
		b.state.Allowed = append(b.state.Allowed, Allowed{Command: req.Resources[0], Until: b.cfg.Now().Add(RunAllowance)})
		allowed := b.state.allowedCommands(b.cfg.Now())
		b.state.Save()
		b.mu.Unlock()
		if err = b.applyRules(ctx, allowed); err == nil {
			err = b.agent.Allow(ctx, p.RequestID)
		}
		outcome = "allowed until the box stops, for 12 hours at most"
	case "no":
		reason := rest
		if reason == "" {
			reason = "The owner refused."
		}
		b.mu.Lock()
		b.refusal.code, b.refusal.at = p.Code, b.cfg.Now()
		b.mu.Unlock()
		err, outcome = b.agent.Refuse(ctx, p.RequestID, reason), "refused"
	case "cancel":
		reply(fmt.Sprintf("%s is a permission request: answer yes, run or no.", p.Code))
		return
	}
	b.settle(ctx, p, outcome, err)
}

// settle records an answer, updates the request's message and forgets it.
func (b *Bridge) settle(ctx context.Context, p *Pending, outcome string, err error) {
	switch {
	case errors.Is(err, ErrNotPending):
		outcome = "no longer waiting: answered at the terminal, or cancelled"
	case err != nil:
		b.say(ctx, p.Room, randomID("err-"), fmt.Sprintf("Answering %s failed: %v", p.Code, err))
		return
	}
	b.mu.Lock()
	delete(b.state.Pending, p.Code)
	b.state.Save()
	b.active = b.cfg.Now()
	b.mu.Unlock()
	b.records.Add(p, outcome)
	b.tellJudge(p, outcome)
	b.update(ctx, p, outcome)
}

// update ends a request's poll and edits its message to show how it was
// settled.
func (b *Bridge) update(ctx context.Context, p *Pending, outcome string) {
	body := fmt.Sprintf("%s — %s.", p.Summary, outcome)
	b.endPoll(ctx, p, body)
	if p.Posted == "" {
		return
	}
	if _, err := b.send(ctx, khproto.Send{Request: requestID("settled", p), Room: p.Room, Body: body, Replaces: p.Posted}); err != nil {
		log.Printf("updating the message for %s: %v", p.Code, err)
	}
}

func (b *Bridge) find(ctx context.Context, id string) *Request {
	reqs, err := b.agent.Pending(ctx)
	if err != nil {
		return nil
	}
	for i := range reqs {
		if reqs[i].ID == id {
			return &reqs[i]
		}
	}
	return nil
}

func (b *Bridge) answerQuestion(ctx context.Context, m *khproto.Message, p *Pending, text string) {
	answers := map[string]any{}
	parts := []string{text}
	if len(p.Questions) > 1 {
		parts = strings.Split(text, ";")
	}
	if len(parts) != len(p.Questions) {
		b.say(ctx, m.Room, "re-"+m.EventID, fmt.Sprintf("%s has %d questions: give the answers separated by semicolons.", p.Code, len(p.Questions)))
		return
	}
	for i, q := range p.Questions {
		a := strings.TrimSpace(parts[i])
		if n, err := strconv.Atoi(a); err == nil && n >= 1 && n <= len(q.Options) {
			a = q.Options[n-1]
		}
		answers[q.Key] = a
	}
	b.settle(ctx, p, "answered: "+text, b.agent.Answer(ctx, p.RequestID, answers))
}

// Why a reconciliation is made, which says why a request has gone.
const (
	requestsChanged = ""
	turnStopped     = "stopped"
	reconnected     = "reconnected"
)

// Reconcile rebuilds the bridge's view from the agent's own lists: it posts
// requests not yet posted and settles those that have gone.
func (b *Bridge) Reconcile(ctx context.Context) error { return b.reconcile(ctx, requestsChanged) }

// reconcile is Reconcile for a cause. After a stopped turn or a
// reconnection, it also lists again the requests that still wait, so that
// the owner knows which codes still stand.
func (b *Bridge) reconcile(ctx context.Context, cause string) error {
	reqs, err := b.agent.Pending(ctx)
	if err != nil {
		return err
	}
	b.mu.Lock()
	before := map[string]bool{}
	for code, p := range b.state.Pending {
		before[code] = p.Posted != ""
	}
	if cause == requestsChanged && b.cfg.Now().Sub(b.stopped) < time.Minute {
		cause = turnStopped
	}
	b.mu.Unlock()
	live := map[string]bool{}
	for _, r := range reqs {
		live[r.ID] = true
		b.mu.Lock()
		p := b.state.byRequest(r.ID)
		b.mu.Unlock()
		switch {
		case p == nil:
			b.ask(ctx, r)
		case p.Posted == "":
			b.post(ctx, p, r) // posted before a crash, or not at all
		}
	}
	// The question about held messages is the bridge's own, not the
	// agent's: it never goes this way, and is posted if it was not.
	b.mu.Lock()
	var gone []*Pending
	held := b.state.backlog()
	for _, p := range b.state.Pending {
		if p != held && !live[p.RequestID] {
			gone = append(gone, p)
		}
	}
	refusal := b.refusal
	b.mu.Unlock()
	if held != nil && held.Posted == "" {
		b.postBacklog(ctx, held)
	}
	for _, p := range gone {
		outcome := "no longer waiting: answered at the terminal, or cancelled"
		switch {
		// OpenCode refuses with one request all that wait; Claude Code does not.
		case refusal.code != "" && !b.claude() && b.cfg.Now().Sub(refusal.at) < time.Minute:
			outcome = "refused together with " + refusal.code
		case cause == turnStopped:
			outcome = "withdrawn: the agent's turn was stopped"
		case cause == reconnected:
			outcome = "no longer waiting after a reconnection; the agent asks again if it still needs it"
		}
		b.settle(ctx, p, outcome, nil)
	}
	if cause != requestsChanged {
		b.relist(ctx, before)
	}
	return nil
}

// relist posts, once for each room, the requests that waited before a
// stopped turn or a reconnection and still wait. The same list is not
// posted twice within a minute, as when the bridge's two connections are
// made one after the other at its start.
func (b *Bridge) relist(ctx context.Context, before map[string]bool) {
	b.mu.Lock()
	byRoom := map[string][]string{}
	var codes []string
	for code := range b.state.Pending {
		if before[code] {
			codes = append(codes, code)
		}
	}
	slices.Sort(codes)
	for _, code := range codes {
		p := b.state.Pending[code]
		byRoom[p.Room] = append(byRoom[p.Room], p.Summary)
	}
	key := strings.Join(codes, " ")
	now := b.cfg.Now()
	again := key == b.relisted.codes && now.Sub(b.relisted.at) < time.Minute
	if len(codes) > 0 && !again {
		b.relisted.codes, b.relisted.at = key, now
	}
	b.mu.Unlock()
	if len(codes) == 0 || again {
		return
	}
	for room, summaries := range byRoom {
		b.say(ctx, room, randomID("relist-"), "Still waiting for your answer:\n  "+strings.Join(summaries, "\n  "))
	}
}

// ask puts a new request to the owner: every request, always. An agent's
// judge, if it has one, is told of the request beside that, for its record
// of what it would have decided. Nothing here waits for it, and it tells
// the bridge no verdict, so that nothing it concludes can answer a request.
func (b *Bridge) ask(ctx context.Context, r Request) {
	room := b.roomNow(ctx)
	b.mu.Lock()
	code := newCode(b.state.Used, b.state.Pending)
	b.state.Used[code] = true
	p := &Pending{Code: code, Kind: r.Kind, RequestID: r.ID, Room: room,
		Summary: summary(code, r), Created: b.cfg.Now(), Questions: r.Questions}
	b.state.Pending[code] = p
	err := b.state.Save()
	b.mu.Unlock()
	if err != nil {
		log.Printf("saving the request %s: %v", code, err)
		return
	}
	b.records.Add(p, tally.Asked)
	b.consult(p, r)
	b.post(ctx, p, r)
}

func (b *Bridge) post(ctx context.Context, p *Pending, r Request) {
	body, htmlBody := b.requestText(p, r)
	if hint := b.sharedAnswer(p); hint != "" {
		body += "\n" + hint
		htmlBody += "<p>" + html.EscapeString(hint) + "</p>"
	}
	if len(body)+len(htmlBody) > maxMessage {
		htmlBody = ""
	}
	id, err := b.send(ctx, khproto.Send{Request: requestID("ask", p), Room: p.Room, Body: body, HTML: htmlBody})
	var refused *SendError
	if errors.As(err, &refused) && !refused.Retry {
		// As it is, it can never be posted. The owner must still know that
		// the agent waits, and that there is more to see.
		log.Printf("posting the request %s: %v; posting it in short", p.Code, err)
		id, err = b.send(ctx, khproto.Send{Request: requestID("ask-short", p), Room: p.Room, Body: fmt.Sprintf(
			"The agent waits for your answer (code %s): %s\n\nThe whole request could not be posted here (%s). Look at it at the terminal, with %s attach %s, before you allow it. Answer \"yes %s\" to allow it once, or \"no %s\" with a reason to refuse.",
			p.Code, visible(p.Summary), refused.Reason, b.cfg.Command, b.cfg.Agent, p.Code, p.Code)})
	}
	if err != nil {
		log.Printf("posting the request %s: %v", p.Code, err)
		return
	}
	b.mu.Lock()
	p.Posted = id
	b.state.Save()
	b.mu.Unlock()
	b.offerPoll(ctx, p, &r)
}

func summary(code string, r Request) string {
	if r.Kind == "question" {
		return fmt.Sprintf("Question %s", code)
	}
	return fmt.Sprintf("Permission %s: %s %s", code, r.Action, shorten(visible(strings.Join(r.Resources, " ")), 200))
}

// shorten cuts s to at most n bytes, between characters.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// requestText shows what will happen: the real command or path, where each
// path lies among the granted folders, the folder a command runs in, an
// edit's diff, and the answers.
func (b *Bridge) requestText(p *Pending, r Request) (string, string) {
	var t, h strings.Builder
	if r.Kind == "question" {
		fmt.Fprintf(&t, "The agent asks (code %s):\n", p.Code)
		fmt.Fprintf(&h, "<p>The agent asks (code <b>%s</b>):</p>", p.Code)
		for _, q := range r.Questions {
			fmt.Fprintf(&t, "\n%s\n", q.Text)
			fmt.Fprintf(&h, "<p>%s</p><ol>", html.EscapeString(q.Text))
			for i, o := range q.Options {
				fmt.Fprintf(&t, "  %d. %s\n", i+1, o)
				fmt.Fprintf(&h, "<li>%s</li>", html.EscapeString(o))
			}
			h.WriteString("</ol>")
		}
		how := fmt.Sprintf("Answer \"%s 1\" with the number of your choice, or your own words, or \"cancel %s\".", p.Code, p.Code)
		if len(r.Questions) > 1 {
			how = fmt.Sprintf("Answer \"%s\" followed by your answers separated by semicolons, or \"cancel %s\".", p.Code, p.Code)
		}
		fmt.Fprintf(&t, "\n%s", how)
		fmt.Fprintf(&h, "<p>%s</p>", html.EscapeString(how))
		return t.String(), h.String()
	}
	what := map[string]string{"shell": "run a command", "read": "read a file", "edit": "change a file",
		"external_directory": "work outside its folder", "webfetch": "fetch a web page", "plan": "carry out its plan"}[r.Action]
	if what == "" {
		what = "use " + r.Action
	}
	fmt.Fprintf(&t, "Permission needed (code %s): the agent wants to %s.\n\n", p.Code, what)
	fmt.Fprintf(&h, "<p>Permission needed (code <b>%s</b>): the agent wants to %s.</p>", p.Code, html.EscapeString(what))
	folders := b.folders()
	left := maxShownAll
	// A command as it will run, where the parts that need permission are not
	// all of it.
	if whole := strings.TrimSpace(r.Command); whole != "" && (len(r.Resources) != 1 || whole != strings.TrimSpace(r.Resources[0])) {
		text := shown(whole, maxShown)
		left -= len(text)
		fmt.Fprintf(&t, "%s\n\nWhat needs your permission in it:\n\n", indented(text))
		fmt.Fprintf(&h, "<pre><code>%s</code></pre><p>What needs your permission in it:</p>", html.EscapeString(text))
	}
	for i, res := range r.Resources {
		if left <= 0 {
			more := fmt.Sprintf("[%d more are not shown]", len(r.Resources)-i)
			fmt.Fprintf(&t, "    %s\n", more)
			fmt.Fprintf(&h, "<p>%s</p>", more)
			break
		}
		text := shown(res, min(maxShown, left))
		left -= len(text)
		fmt.Fprintf(&t, "%s\n", indented(text))
		fmt.Fprintf(&h, "<pre><code>%s</code></pre>", html.EscapeString(text))
		if i < len(r.Paths) && r.Paths[i] != "" {
			where := visible(place(folders, b.abs(r.Paths[i])))
			left -= len(where)
			fmt.Fprintf(&t, "    (%s)\n", where)
			fmt.Fprintf(&h, "<p>(%s)</p>", html.EscapeString(where))
		}
	}
	// The agent's own folder needs no saying where it lies; another does.
	in := filepath.Clean(b.cfg.Directory)
	if r.Folder != "" && b.abs(r.Folder) != in {
		in = b.abs(r.Folder)
		where := place(folders, in)
		fmt.Fprintf(&t, "\nin %s (%s)\n", in, where)
		fmt.Fprintf(&h, "<p>in <code>%s</code> (%s)</p>", html.EscapeString(in), html.EscapeString(where))
	} else {
		fmt.Fprintf(&t, "\nin %s\n", in)
		fmt.Fprintf(&h, "<p>in <code>%s</code></p>", html.EscapeString(in))
	}
	if len(r.Changes) > 0 {
		change := shown(changeText(r.Changes), 2000)
		fmt.Fprintf(&t, "\n%s\n", change)
		fmt.Fprintf(&h, "<pre><code>%s</code></pre>", html.EscapeString(change))
	}
	how := fmt.Sprintf("Answer \"yes %s\" to allow it once, \"run %s\" to allow this command until the box stops, or \"no %s\" with a reason to refuse.", p.Code, p.Code, p.Code)
	if len(r.Resources) == 1 && strings.TrimSpace(r.Command) != strings.TrimSpace(r.Resources[0]) && r.Command != "" {
		how = strings.Replace(how, "this command", "what needs permission, in any command,", 1)
	}
	if !r.exact() {
		how = fmt.Sprintf("Answer \"yes %s\" to allow it once, or \"no %s\" with a reason to refuse.", p.Code, p.Code)
	}
	fmt.Fprintf(&t, "\n%s", how)
	fmt.Fprintf(&h, "<p>%s</p>", html.EscapeString(how))
	if r.grantable() {
		// Made to be pasted into a terminal of the owner's, outside the box.
		grant := fmt.Sprintf("To allow it always: %s grant %s allow %s", b.cfg.Command, b.cfg.Agent, shellQuote(r.Action+":"+r.Resources[0]))
		fmt.Fprintf(&t, "\n%s", grant)
		fmt.Fprintf(&h, "<p>%s</p>", html.EscapeString(grant))
	}
	return t.String(), h.String()
}

// RefreshRules gives the agent's session its rules again if they have
// changed: a standing permission granted or revoked, or a "run" allowance
// that has run out.
func (b *Bridge) RefreshRules(ctx context.Context) {
	b.mu.Lock()
	before := len(b.state.Allowed)
	allowed := b.state.allowedCommands(b.cfg.Now())
	if len(b.state.Allowed) != before {
		b.state.Save()
	}
	b.mu.Unlock()
	if err := b.applyRules(ctx, allowed); err != nil {
		log.Printf("updating the agent's permission rules: %v", err)
	}
}

// applyRules gives the session its rules, unless they are the ones it has.
func (b *Bridge) applyRules(ctx context.Context, allowed []string) error {
	standing := b.standing()
	key := strings.Join(standing, "\n") + "\x00" + strings.Join(allowed, "\n")
	b.mu.Lock()
	same := key == b.rules
	b.mu.Unlock()
	if same {
		return nil
	}
	if err := b.agent.SetRules(ctx, standing, allowed); err != nil {
		return err
	}
	b.mu.Lock()
	b.rules = key
	b.mu.Unlock()
	if len(standing) > 0 {
		log.Printf("the agent's standing permissions: %s", strings.Join(standing, "; "))
	}
	return nil
}

// standing reads the owner's standing permissions. If they cannot be read,
// there are none: the agent asks.
func (b *Bridge) standing() []string {
	if b.cfg.AllowsFile == "" {
		return nil
	}
	data, err := os.ReadFile(b.cfg.AllowsFile)
	msg := ""
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		msg = err.Error()
	}
	b.mu.Lock()
	if msg != b.allowsErr && msg != "" {
		log.Printf("reading the standing permissions: %s", msg)
	}
	b.allowsErr = msg
	b.mu.Unlock()
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Tick sends reminders at 10 and 60 minutes, refuses a request left for
// four hours, drops held messages left for a day and expired "run"
// allowances, and posts an alert if the agent seems stuck.
func (b *Bridge) Tick(ctx context.Context) {
	b.givePeers(ctx) // whatever event may have been missed
	now := b.cfg.Now()
	b.mu.Lock()
	var due []*Pending
	for _, p := range b.state.Pending {
		due = append(due, p)
	}
	b.mu.Unlock()
	b.RefreshRules(ctx)
	b.Alert(ctx)
	b.mu.Lock()
	sweep := now.Sub(b.swept) >= time.Hour
	if sweep {
		b.swept = now
	}
	b.mu.Unlock()
	if sweep {
		b.SweepInbox()
	}
	for _, p := range due {
		age := now.Sub(p.Created)
		expiry, fate := Expiry, "It is refused after four hours."
		if p.Kind == "backlog" {
			expiry, fate = BacklogExpiry, "They are dropped after a day."
		}
		switch {
		case age >= expiry && p.Kind == "backlog":
			b.settleBacklog(ctx, p, "dropped after a day without an answer; send again what you still want")
		case age >= expiry:
			var err error
			if p.Kind == "question" {
				err = b.agent.Cancel(ctx, p.RequestID, "Nobody answered within four hours.")
			} else {
				err = b.agent.Refuse(ctx, p.RequestID, "Nobody answered within four hours, so the request was refused.")
			}
			b.settle(ctx, p, "expired after four hours and refused", err)
		case age >= SecondReminder && p.Reminded < 2, age >= FirstReminder && p.Reminded < 1:
			n := 1
			if age >= SecondReminder {
				n = 2
			}
			b.mu.Lock()
			p.Reminded = n
			b.state.Save()
			b.mu.Unlock()
			b.say(ctx, p.Room, requestID(fmt.Sprintf("remind-%d", n), p),
				fmt.Sprintf("Still waiting for an answer to %s (%s). %s", p.Code, p.Summary, fate))
		}
	}
}

// ToolsConnected records that OpenCode has connected to the reply tool.
func (b *Bridge) ToolsConnected() { b.toolsOnce.Do(func() { close(b.toolsUp) }) }

// Notice tells the owner about a message the key holder held, lost or
// refused.
func (b *Bridge) Notice(ctx context.Context, n any) {
	switch m := n.(type) {
	case *khproto.Held:
		if m.Sender != "" {
			b.say(ctx, m.Room, "held-"+m.EventID, fmt.Sprintf("A message from %s is held, and not passed on to this agent: %s.", b.agentName(m.Room, m.Sender), m.Reason))
			return
		}
		text := fmt.Sprintf("A message of yours cannot be read yet (%s). I will pass it on when I can.", m.Reason)
		if strings.Contains(m.Reason, "accept the change at the terminal") {
			text = fmt.Sprintf("A message of yours is held: %s. At the terminal, run %s accept %s to see the change and accept it.",
				m.Reason, b.cfg.Command, b.cfg.Agent)
		}
		if strings.Contains(m.Reason, "compare emoji") {
			text = fmt.Sprintf("A message of yours is held: %s. At the terminal, run %s verify %s; then it will be passed on.",
				m.Reason, b.cfg.Command, b.cfg.Agent)
		}
		// The key holder's self-check.
		if strings.HasPrefix(m.Reason, "the self-check found") {
			text = "A message of yours had not been passed on to the agent, and the self-check has found it. It is being passed on now."
		}
		if strings.HasPrefix(m.Reason, "it has waited") {
			text = fmt.Sprintf("A message of yours has not reached the agent yet: %s. At the terminal, %s status and %s logs %s show what is wrong.",
				m.Reason, b.cfg.Command, b.cfg.Command, b.cfg.Agent)
		}
		b.say(ctx, m.Room, "held-"+m.EventID, text)
	case *khproto.Lost:
		if m.Sender != "" {
			b.say(ctx, m.Room, "lost-"+m.EventID, fmt.Sprintf("A message from %s could not be read and has been given up (%s). It was never passed on to this agent.", b.agentName(m.Room, m.Sender), m.Reason))
			return
		}
		b.say(ctx, m.Room, "lost-"+m.EventID, fmt.Sprintf("A message of yours could not be read and has been given up (%s). Please send it again.", m.Reason))
	case *khproto.Refused:
		b.say(ctx, m.Room, "refused-"+m.EventID, fmt.Sprintf("A message was refused and not passed on: %s.", m.Reason))
	}
}

func (b *Bridge) statusText(ctx context.Context) string {
	s, err := b.agent.Status(ctx)
	if err != nil {
		return "I could not read the agent's state: " + err.Error()
	}
	var t strings.Builder
	switch {
	case s.Busy && s.Running != "":
		fmt.Fprintf(&t, "Working: running %s.", s.Running)
	case s.Busy:
		t.WriteString("Working.")
	default:
		t.WriteString("Idle.")
		if s.LastOutcome != "" {
			fmt.Fprintf(&t, " The last turn %s.", s.LastOutcome)
		}
		if reason := b.failureReason(s.LastReason); reason != "" {
			fmt.Fprintf(&t, " The reason given: %s", reason)
		}
	}
	if !s.LastActivity.IsZero() {
		fmt.Fprintf(&t, " Last activity %s ago.", b.cfg.Now().Sub(s.LastActivity).Round(time.Second))
	}
	b.mu.Lock()
	var codes []string
	for c := range b.state.Pending {
		codes = append(codes, c)
	}
	b.mu.Unlock()
	if len(codes) > 0 {
		fmt.Fprintf(&t, " Waiting for your answer: %s.", strings.Join(codes, ", "))
	}
	return t.String()
}

// ReplyTool is the matrix_reply tool the agent uses to answer the owner.
// It names its room, defaulting to the room of the latest message; a send
// that fails reaches the model as a tool error.
func (b *Bridge) ReplyTool() opencode.Tool {
	return opencode.Tool{
		Name: "reply",
		Description: "Send a message to the owner in a Matrix room. This is the only way to reach the owner. " +
			"room is the room id from the message you are answering; it defaults to the room of the latest message. " +
			"In a room that the owner shares with other agents of theirs, to names the agents that the message is also for.",
		InputSchema: map[string]any{
			"properties": map[string]any{
				"text": map[string]any{"type": "string", "description": "The message, in plain text."},
				"room": map[string]any{"type": "string", "description": "The room id, such as !abc:example.org."},
				"to": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "Only in a room that the owner shares with other agents of theirs: the names of the agents that the message is also for, which wakes them. " +
						"Leave it out to answer the owner alone."},
			},
			"required": []string{"text"},
		},
		Handler: func(ctx context.Context, args map[string]any, _ string) (string, error) {
			text, _ := args["text"].(string)
			room, _ := args["room"].(string)
			to := toNames(args["to"])
			if strings.TrimSpace(text) == "" {
				return "", errors.New("text is empty")
			}
			// The same text to the same room again, for the same message,
			// is not sent: a model can fall into repeating itself.
			// After a few refusals the turn is stopped.
			b.waitAdmitted(ctx)
			// The same reply to the same message is the same request,
			// whichever run of the turn sends it: OpenCode can run a turn
			// again after a power cut.
			turn, err := b.agent.CurrentTurn(ctx)
			b.mu.Lock()
			if err != nil || turn == "" {
				turn = b.state.Turn
			}
			turn = b.standsFor(turn)
			target := room
			if target == "" {
				target = b.roomOf(turn)
			}
			// A message to other agents is another message than the same
			// words to the owner alone.
			addressed := ""
			if len(to) > 0 {
				addressed = "\x00to " + strings.ToLower(strings.Join(to, " "))
			}
			sum := sha256.Sum256([]byte(target + "\x00" + strings.TrimSpace(text) + addressed))
			req := sha256.Sum256([]byte(turn + "\x00" + hex.EncodeToString(sum[:])))
			key := hex.EncodeToString(req[:20])
			request := "reply-" + key
			if b.state.Sent[key] > 0 {
				b.repeats++
				stop := b.repeats == MaxRepeats
				b.mu.Unlock()
				if stop {
					log.Printf("the agent repeated the same reply %d times; stopping its turn", MaxRepeats)
					go func() {
						ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
						defer cancel()
						b.agent.Interrupt(ctx)
						b.say(ctx, "", randomID("repeat-"), fmt.Sprintf(
							"(The agent kept sending the same reply, so its turn was stopped after %d repeats were held back. %s)", MaxRepeats, b.parked()))
					}()
				}
				return "Not sent: you already sent exactly this message to this room in answer to the same message of the owner's. Do not send it again.", nil
			}
			b.mu.Unlock()
			ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			send, done := khproto.Send{Request: request, Room: target, Body: text}, "sent"
			var giveBack func()
			if len(to) > 0 {
				if send, done, giveBack, err = b.toAgents(ctx, send, target, to); err != nil {
					return "", err
				}
			}
			if _, err := b.send(ctx, send); err != nil {
				if giveBack != nil {
					giveBack()
				}
				return "", err
			}
			b.mu.Lock()
			b.setAnswered(turn)
			if b.state.Sent == nil {
				b.state.Sent = map[string]int{}
			}
			b.state.Sent[key]++
			b.state.Save()
			b.mu.Unlock()
			return done, nil
		},
	}
}

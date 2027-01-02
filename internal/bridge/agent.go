package bridge

import (
	"context"
	"errors"
	"time"
)

// Agent is what the bridge needs from a coding agent: OpenCode, or Claude
// Code (Claude).
type Agent interface {
	// Prompt admits a message. The Matrix event id makes admission
	// idempotent: the same event admitted twice is one message.
	// steer joins the running turn instead of waiting for it to end.
	Prompt(ctx context.Context, eventID, text string, steer bool) error
	Interrupt(ctx context.Context) error
	// Pending lists the permission requests and questions waiting for an
	// answer.
	Pending(ctx context.Context) ([]Request, error)
	// Allow answers a permission request once; Refuse refuses it, with a
	// reason the agent sees.
	Allow(ctx context.Context, requestID string) error
	Refuse(ctx context.Context, requestID, reason string) error
	// Answer answers a question; Cancel cancels it with a message.
	Answer(ctx context.Context, requestID string, answers map[string]any) error
	Cancel(ctx context.Context, requestID, message string) error
	// SetRules replaces the session's permission rules: the defaults, the
	// owner's standing permissions (allow grants, each ACTION:PATTERN), and
	// the commands allowed for now with "run CODE".
	SetRules(ctx context.Context, standing, commands []string) error
	Status(ctx context.Context) (Status, error)
	// LastFailure describes the end of the newest turn to have ended, if it
	// ended by failing; otherwise its ID is empty.
	LastFailure(ctx context.Context) (Failure, error)
	// FromRoom reports whether the newest message to the agent came from a
	// room, through the bridge, rather than from the owner at the terminal.
	FromRoom(ctx context.Context) (bool, error)
	// Ended lists the agent's answers in the runs that ended after the one
	// whose end was called since, oldest first, and says what the newest
	// end is called, or "" if none has ended. Without since, or if it is
	// not found, it lists those of the newest run that ended.
	Ended(ctx context.Context, since string) (answers []Answer, end string, err error)
	// Stranded says what waits for the agent while nothing works on it, as
	// after a restart.
	Stranded(ctx context.Context) (Stranded, error)
	// Release sets the agent going on a message that waits in its queue.
	Release(ctx context.Context, queued string) error
	// CurrentTurn returns the id of the message the running turn answers:
	// the newest one the agent has begun on, since messages that wait their
	// turn are not yet in the session.
	CurrentTurn(ctx context.Context) (string, error)
}

// ErrNotPending means a request was already answered or no longer exists.
var ErrNotPending = errors.New("not pending")

// Request is a permission request or a question from the agent.
type Request struct {
	ID        string
	Kind      string // "permission" or "question"
	Action    string // for a permission: shell, read, edit and so on
	Resources []string
	// Opaque is set if the tool is none that the bridge knows, and the one
	// resource is all that the tool is given, whatever that holds.
	Opaque bool
	// Command is the whole of a shell command as the agent wrote it, if
	// known. OpenCode divides it at pipes and the like, asks about the
	// parts, which are the resources, and leaves some out, such as cd.
	Command string
	// Paths names, for each resource in turn, the file or folder it stands
	// for, as the agent wrote it, or "" if it stands for none, as a
	// command does. The room is told where each lies.
	Paths []string
	// Folder is the folder a command runs in or a search looks in, if the
	// agent named one; otherwise it is the agent's own.
	Folder string
	// Changes are what an edit would change, file by file.
	Changes   []Change
	Questions []Question
}

// Change is what an edit would do to one file.
type Change struct {
	Path                 string
	Status               string // "added", "modified" or "deleted"
	Patch                string // a unified diff
	Additions, Deletions int
}

// Question is one question in a form, with its set answers.
type Question struct {
	Key      string   `json:"key"`
	Text     string   `json:"text"`
	Options  []string `json:"options"`
	Multiple bool     `json:"multiple,omitempty"`
}

// Answer is what the agent did about one message, or about something it
// learned by itself, as when a command that it left in the background ended.
type Answer struct {
	Turn     string // the message, or for its own the last one before it
	Own      bool
	FromRoom bool   // the message came from a room
	Room     string // which, if the message says so
	Replied  bool   // the agent used the reply tool, successfully
	// Text is its answer in plain text, and TextID what that is called.
	TextID, Text string
}

// Stranded is what waits for an agent on which nothing works.
type Stranded struct {
	Turn   string // a message from a room that was taken up and not finished
	Begun  bool   // the agent had begun to answer it
	Queued string // the first message from a room in the queue
}

// Failure is how a turn failed. The reason is as the model endpoint or
// OpenCode gave it, and may hold a secret: see failureReason.
type Failure struct {
	ID       string // of OpenCode's record of the turn's end
	Reason   string
	FromRoom bool // the turn answered a message from a room
}

// Status is the agent's state, for !status and for the alert when it seems
// stuck.
type Status struct {
	Busy         bool
	Running      string // the tool running now, if any
	LastActivity time.Time
	LastOutcome  string // how the last turn ended
	LastReason   string // why, if it failed; see Failure
	// Turn is the message the running turn answers. Repeats is how many
	// times in a row the turn's newest tool call has been made with the
	// same arguments, and Repeated says what it is.
	Turn    string
	Repeats int
	// Queued is how many messages wait, by the bridge's own record, for an
	// agent that keeps no queue of its own.
	Queued   int
	Repeated string
}

// Event is something the agent tells the bridge.
type Event struct {
	Kind    string // "turn_ended", "requests_changed", "reconnected" or "at_terminal"
	Outcome string // for turn_ended
	// ID and Text are, for at_terminal, something that the owner must see to
	// at the agent's terminal, and what it is called, so that it is said once.
	ID, Text string
}

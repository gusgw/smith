package channel

import "encoding/json"

// Three parties speak of one Claude Code: the channel's program and the
// hooks, which Claude Code starts inside the box; the hub, which the box's
// first program keeps; and the bridge, outside. What they say is one JSON
// object to a line.

// Up is what the box tells the bridge. Each is numbered, and told again at
// each connection until the bridge has said that it saw it.
type Up struct {
	// Run names one life of the hub, in which the numbers count up.
	Run  string `json:"run,omitempty"`
	N    int64  `json:"n,omitempty"`
	Kind string `json:"kind"`
	// Open is, in a hello, the number of the report that the Claude Code
	// that listens now opened the channel, or 0 if none listens.
	Open int64 `json:"open,omitempty"`
	// Hook is what a hook told. Request names, for one that asks, its
	// request, and for Gone the request that waits no longer.
	Hook    *Report `json:"hook,omitempty"`
	Request string  `json:"request,omitempty"`
	Call    *Call   `json:"call,omitempty"`
}

// The kinds of Up. Hello comes first at each connection, and its number is
// the last one given.
const (
	Hello  = "hello"
	Opened = "opened" // Claude Code listens to the channel
	Closed = "closed" // it no longer does
	Hook   = "hook"   // something happened in Claude Code
	Asked  = "asked"  // it asks whether a tool may be used, or a question
	Gone   = "gone"   // what it asked was answered at the terminal, or dropped
	Called = "call"   // the model uses one of the channel's tools
)

// Call is one use of a tool, which waits for its result.
type Call struct {
	ID        string          `json:"id"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Down is what the bridge tells the box.
type Down struct {
	Kind string `json:"kind"`
	N    int64  `json:"n,omitempty"`
	// Content and Meta are a message's.
	Content string            `json:"content,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
	// Request and Decision answer what Claude Code asked. Without a decision,
	// nobody need wait for one any more.
	Request  string    `json:"request,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
	// Call, Text and Failed are the result of a tool.
	Call   string `json:"call,omitempty"`
	Text   string `json:"text,omitempty"`
	Failed bool   `json:"failed,omitempty"`
}

// The kinds of Down.
const (
	Seen      = "seen"      // everything up to N
	Message   = "message"   // for the model
	Answer    = "answer"    // to a permission request
	Result    = "result"    // of a tool
	Interrupt = "interrupt" // stop the turn that runs
)

// Decision is what a hook tells Claude Code of its request, as its manual
// has it.
type Decision struct {
	Behavior string `json:"behavior"` // "allow" or "deny"
	// Message tells the model why it was refused.
	Message string `json:"message,omitempty"`
	// Input takes the place of the tool's: a question's answers are in it.
	Input json.RawMessage `json:"updatedInput,omitempty"`
}

// joining is the first line of whoever joins the hub from inside the box.
// The token shows that it is not a command of the agent's: those cannot read
// the file that holds it.
type joining struct {
	Token string  `json:"token"`
	Hook  *Report `json:"hook,omitempty"` // a hook's one report; else the channel joins
}

// Report is what the bridge is told of what happens in Claude Code: of what
// a hook is given (https://code.claude.com/docs/en/hooks), the part that the
// bridge needs, and none of what the owner types at the terminal or what a
// tool answers.
type Report struct {
	Event   string `json:"hook_event_name"`
	Session string `json:"session_id,omitempty"`
	// Helper is set for what a helper of Claude Code's does, which it calls
	// a subagent.
	Helper string `json:"agent_id,omitempty"`
	Folder string `json:"cwd,omitempty"`
	// Run is the same for all that Claude Code does in one go, from a prompt
	// until it ends, with the messages that it takes up on the way.
	Run string `json:"prompt_id,omitempty"`
	// Prompt is, for a prompt, its first line if it is a channel's message
	// or Claude Code's own; what the owner types is left out.
	Prompt string          `json:"prompt,omitempty"`
	Tool   string          `json:"tool_name,omitempty"`
	Use    string          `json:"tool_use_id,omitempty"`
	Input  json.RawMessage `json:"tool_input,omitempty"`
	// Last is the last that the model said in the turn, and for a failed
	// turn the failure in words.
	Last       string            `json:"last_assistant_message,omitempty"`
	Error      string            `json:"error,omitempty"`
	Details    string            `json:"error_details,omitempty"`
	Source     string            `json:"source,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	Background []json.RawMessage `json:"background_tasks,omitempty"`
}

// Package channel is a channel of Claude Code's: the way in which messages
// reach a session that is running, and answers leave it
// (https://code.claude.com/docs/en/channels-reference). Claude Code starts
// the channel's program and speaks the Model Context Protocol with it, one
// JSON object to a line, with a notification of its own for a message.
//
// A channel can carry permission requests too, but shortened, and an answer
// without a reason. They go by a hook instead, which has the whole of a
// request and may answer it (Hub).
//
// A notification has no answer: that a message was written to Claude Code
// does not show that it was taken up.
package channel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"
)

// Tool is one that the channel offers to the model.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Meta        map[string]any  `json:"_meta,omitempty"`
}

// Server speaks for the channel. Its functions are called one at a time, but
// for Call, which may take long: several calls may run at once.
type Server struct {
	Name, Version string
	// Instructions tell the model what the messages are, and how to answer.
	Instructions string
	Tools        []Tool
	// Call does what a tool is asked, and returns what the model is told.
	Call func(tool string, arguments json.RawMessage) (string, error)
	// Ready is called once, when Claude Code listens.
	Ready func()

	mu  sync.Mutex
	out io.Writer
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *failure        `json:"error,omitempty"`
}

type failure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ErrNotOpen means that nobody listens to the channel yet.
var ErrNotOpen = errors.New("the channel is not open")

// Protocol is the newest revision of the protocol that the channel speaks. A
// later one, 2026-07-28, has no notifications from a server, and Claude Code
// takes no messages from a channel that speaks it.
const Protocol = "2025-11-25"

func (s *Server) send(m message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.out == nil {
		return ErrNotOpen
	}
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.out.Write(append(b, '\n'))
	return err
}

// metaKey is what Claude Code takes as the name of a message's attribute;
// it drops any other without a word.
var metaKey = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// Message sends the model a message, with attributes that say where it came
// from.
func (s *Server) Message(content string, meta map[string]string) error {
	for k := range meta {
		if !metaKey.MatchString(k) {
			return fmt.Errorf("%q cannot name an attribute", k)
		}
	}
	if meta == nil {
		// Claude Code drops a message whose attributes are null.
		meta = map[string]string{}
	}
	return s.send(message{Method: "notifications/claude/channel", Params: map[string]any{"content": content, "meta": meta}})
}

// Serve speaks with Claude Code until it closes the channel.
func (s *Server) Serve(in io.Reader, out io.Writer) error {
	s.mu.Lock()
	s.out = out
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.out = nil
		s.mu.Unlock()
	}()
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	ready := false
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.Method == "" {
			continue
		}
		var err error
		switch m.Method {
		case "initialize":
			err = s.send(message{ID: m.ID, Result: s.hello(m.Params)})
		case "notifications/initialized":
			if !ready && s.Ready != nil {
				s.Ready()
			}
			ready = true
		case "ping":
			err = s.send(message{ID: m.ID, Result: struct{}{}})
		case "tools/list":
			tools := s.Tools
			if tools == nil {
				tools = []Tool{}
			}
			err = s.send(message{ID: m.ID, Result: map[string]any{"tools": tools}})
		case "tools/call":
			go func() { s.send(message{ID: m.ID, Result: s.call(m.Params)}) }()
		default:
			if m.ID != nil {
				err = s.send(message{ID: m.ID, Error: &failure{Code: -32601, Message: "no such method: " + m.Method}})
			}
		}
		if err != nil {
			return err
		}
	}
	return sc.Err()
}

// hello answers Claude Code's first request. Of the protocol's revisions,
// it takes the one that Claude Code names, unless that is a later one.
func (s *Server) hello(params json.RawMessage) any {
	var p struct {
		Version string `json:"protocolVersion"`
	}
	json.Unmarshal(params, &p)
	if p.Version == "" || p.Version > Protocol {
		p.Version = Protocol
	}
	return map[string]any{
		"protocolVersion": p.Version,
		"serverInfo":      map[string]string{"name": s.Name, "version": s.Version},
		"instructions":    s.Instructions,
		"capabilities": map[string]any{
			"tools":        struct{}{},
			"experimental": map[string]any{"claude/channel": struct{}{}},
		},
	}
}

func (s *Server) call(params json.RawMessage) any {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	text, err := "", error(nil)
	if err = json.Unmarshal(params, &p); err == nil {
		if s.Call == nil {
			err = fmt.Errorf("no tool called %s", p.Name)
		} else {
			text, err = s.Call(p.Name, p.Arguments)
		}
	}
	if err != nil {
		text = err.Error()
	}
	return map[string]any{"isError": err != nil, "content": []map[string]string{{"type": "text", "text": text}}}
}

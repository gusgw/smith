// Package standin is a stand-in model endpoint for tests. It speaks the
// OpenAI-compatible chat interface (GET /v1/models and POST
// /v1/chat/completions, streamed or not) and Anthropic's Messages interface
// (POST /v1/messages, in messages.go), and plays back a script of replies,
// so that tests repeat exactly and need no model and no token.
package standin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ToolCall is one call the scripted reply asks the client to make.
type ToolCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// Reply is one scripted answer. If When is set, the reply is used only when
// the last user message contains it; otherwise replies are used in order.
type Reply struct {
	When      string     `json:"when,omitempty"`
	Text      string     `json:"text,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// Status, if set, refuses the request with this HTTP status, giving
	// Text as the reason.
	Status int `json:"status,omitempty"`
	// Keep leaves a reply with When in the script, to be used every time
	// its words come.
	Keep bool `json:"keep,omitempty"`
	// DelayMS makes the reply wait so many milliseconds, and Tokens is how
	// many tokens it reports as used in all, 2 unless set.
	DelayMS int `json:"delay_ms,omitempty"`
	Tokens  int `json:"tokens,omitempty"`
}

// Script is the list of replies the server plays back.
type Script struct {
	Replies []Reply `json:"replies"`
	// Fallback is used when no reply is left or matches.
	Fallback string `json:"fallback,omitempty"`
	// Untooled answers requests that offer the model no tools, such as a
	// client asking for a conversation title, without using up the script.
	// It defaults to "Test session".
	Untooled string `json:"untooled,omitempty"`
	// Plain are replies to requests that offer no tools, such as a judge's:
	// one with When is used when the last user message contains it, and
	// the others in order. When none is left or matches, Untooled answers.
	Plain []Reply `json:"plain,omitempty"`
}

// Server is the stand-in endpoint. Its zero value is not usable; use New.
type Server struct {
	model string
	mu    sync.Mutex
	next  int
	scr   Script
	log   []json.RawMessage
	auth  []string // the Authorization header of each chat request
	ids   int
}

// New returns a server that reports the given model name.
func New(model string, s Script) *Server { return &Server{model: model, scr: s} }

// SetScript replaces the script and starts it from the beginning.
func (s *Server) SetScript(scr Script) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scr, s.next = scr, 0
}

// Auth returns the Authorization header of every chat request so far.
func (s *Server) Auth() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auth...)
}

// Requests returns the bodies of every chat request received so far.
func (s *Server) Requests() []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]json.RawMessage(nil), s.log...)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
		writeJSON(w, map[string]any{"object": "list", "data": []any{
			map[string]any{"id": s.model, "object": "model", "owned_by": "standin"}}})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
		s.chat(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
		s.messages(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/count_tokens"):
		writeJSON(w, map[string]int{"input_tokens": 1})
	case r.Method == http.MethodPost && r.URL.Path == "/_standin/script":
		var scr Script
		if err := json.NewDecoder(r.Body).Decode(&scr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.SetScript(scr)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/_standin/requests":
		writeJSON(w, s.Requests())
	case r.Method == http.MethodGet && r.URL.Path == "/_standin/auth":
		writeJSON(w, s.Auth())
	default:
		http.NotFound(w, r)
	}
}

type chatRequest struct {
	Model    string            `json:"model"`
	Stream   bool              `json:"stream"`
	Tools    []json.RawMessage `json:"tools"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	s.mu.Unlock()
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req chatRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply, id := s.pick(raw, lastUser(req), len(req.Tools) > 0)
	if !wait(r, reply) {
		return
	}
	if reply.Status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.Status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": reply.Text}})
		return
	}
	if req.Stream {
		s.stream(w, reply, id)
		return
	}
	msg := map[string]any{"role": "assistant", "content": reply.Text}
	finish := "stop"
	if len(reply.ToolCalls) > 0 {
		msg["tool_calls"] = toolCalls(reply.ToolCalls, id)
		finish = "tool_calls"
	}
	writeJSON(w, map[string]any{
		"id": id, "object": "chat.completion", "model": s.model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   map[string]int{"prompt_tokens": used(reply) - 1, "completion_tokens": 1, "total_tokens": used(reply)},
	})
}

// wait holds a reply back for as long as it says, and reports whether the
// one who asked is still there.
func wait(r *http.Request, reply Reply) bool {
	if reply.DelayMS <= 0 {
		return true
	}
	select {
	case <-time.After(time.Duration(reply.DelayMS) * time.Millisecond):
		return true
	case <-r.Context().Done():
		return false
	}
}

// used is how many tokens a reply reports.
func used(reply Reply) int {
	if reply.Tokens > 1 {
		return reply.Tokens
	}
	return 2
}

func (s *Server) pick(raw json.RawMessage, last string, tooled bool) (Reply, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, raw)
	s.ids++
	id := fmt.Sprintf("standin-%d", s.ids)
	if !tooled {
		for i, r := range s.scr.Plain {
			if r.When != "" && strings.Contains(last, r.When) {
				if !r.Keep {
					s.scr.Plain = append(s.scr.Plain[:i:i], s.scr.Plain[i+1:]...)
				}
				return r, id
			}
		}
		for i, r := range s.scr.Plain {
			if r.When == "" {
				s.scr.Plain = append(s.scr.Plain[:i:i], s.scr.Plain[i+1:]...)
				return r, id
			}
		}
		text := s.scr.Untooled
		if text == "" {
			text = "Test session"
		}
		return Reply{Text: text}, id
	}
	for i := s.next; i < len(s.scr.Replies); i++ {
		r := s.scr.Replies[i]
		if r.When == "" && i == s.next {
			s.next++
			return r, id
		}
		if r.When != "" && strings.Contains(last, r.When) {
			s.scr.Replies = append(s.scr.Replies[:i:i], s.scr.Replies[i+1:]...)
			return r, id
		}
	}
	return Reply{Text: s.scr.Fallback}, id
}

func lastUser(req chatRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != "user" {
			continue
		}
		if t, ok := m.Content.(string); ok {
			return t
		}
		b, _ := json.Marshal(m.Content)
		return string(b)
	}
	return ""
}

func toolCalls(calls []ToolCall, id string) []any {
	out := make([]any, len(calls))
	for i, c := range calls {
		args, _ := json.Marshal(c.Arguments)
		out[i] = map[string]any{"id": fmt.Sprintf("%s-call-%d", id, i), "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": string(args)}}
	}
	return out
}

func (s *Server) stream(w http.ResponseWriter, reply Reply, id string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	send := func(delta map[string]any, finish any) {
		chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "model": s.model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	send(map[string]any{"role": "assistant"}, nil)
	for _, word := range splitKeep(reply.Text) {
		send(map[string]any{"content": word}, nil)
	}
	finish := "stop"
	for i, c := range toolCalls(reply.ToolCalls, id) {
		call := c.(map[string]any)
		call["index"] = i
		send(map[string]any{"tool_calls": []any{call}}, nil)
		finish = "tool_calls"
	}
	send(map[string]any{}, finish)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// splitKeep splits text into pieces that keep their spaces, so that the
// streamed pieces join back into exactly the original text.
func splitKeep(text string) []string {
	var out []string
	for len(text) > 0 {
		i := strings.IndexByte(text[1:], ' ')
		if i < 0 {
			out = append(out, text)
			break
		}
		out = append(out, text[:i+1])
		text = text[i+1:]
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

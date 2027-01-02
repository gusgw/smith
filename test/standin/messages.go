package standin

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// The stand-in also speaks Anthropic's Messages interface (POST
// /v1/messages, streamed or not), which Claude Code uses, and plays back
// the same script: a reply's text becomes a text block and each of its tool
// calls a tool_use block. The headers by which a request gave its key are
// kept with the others, for tests to read.

type messagesRequest struct {
	Model    string            `json:"model"`
	Stream   bool              `json:"stream"`
	Tools    []json.RawMessage `json:"tools"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
}

// messages answers one request in Anthropic's form.
func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	key := r.Header.Get("Authorization")
	if key == "" {
		key = r.Header.Get("X-Api-Key")
	}
	s.auth = append(s.auth, key)
	s.mu.Unlock()
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req messagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	last := ""
	for i := len(req.Messages) - 1; i >= 0 && last == ""; i-- {
		if m := req.Messages[i]; m.Role == "user" {
			if t, ok := m.Content.(string); ok {
				last = t
			} else {
				b, _ := json.Marshal(m.Content)
				last = string(b)
			}
		}
	}
	reply, id := s.pick(raw, last, len(req.Tools) > 0)
	if !wait(r, reply) {
		return
	}
	if reply.Status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.Status)
		json.NewEncoder(w).Encode(map[string]any{"type": "error",
			"error": map[string]any{"type": "invalid_request_error", "message": reply.Text}})
		return
	}
	var blocks []map[string]any
	if reply.Text != "" || len(reply.ToolCalls) == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": reply.Text})
	}
	stop := "end_turn"
	for i, c := range reply.ToolCalls {
		input := c.Arguments
		if input == nil {
			input = map[string]any{}
		}
		blocks = append(blocks, map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%s_%d", id, i),
			"name": c.Name, "input": input})
		stop = "tool_use"
	}
	usage := map[string]int{"input_tokens": used(reply) - 1, "output_tokens": 1}
	message := map[string]any{"id": "msg_" + id, "type": "message", "role": "assistant", "model": req.Model,
		"content": blocks, "stop_reason": stop, "stop_sequence": nil, "usage": usage}
	if !req.Stream {
		writeJSON(w, message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	send := func(event string, data map[string]any) {
		data["type"] = event
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	// The message opens empty, and each block arrives in pieces.
	opening := map[string]any{}
	for k, v := range message {
		opening[k] = v
	}
	opening["content"], opening["stop_reason"] = []any{}, nil
	send("message_start", map[string]any{"message": opening})
	for i, b := range blocks {
		if b["type"] == "text" {
			send("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "text", "text": ""}})
			for _, word := range splitKeep(b["text"].(string)) {
				send("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "text_delta", "text": word}})
			}
		} else {
			send("content_block_start", map[string]any{"index": i, "content_block": map[string]any{
				"type": "tool_use", "id": b["id"], "name": b["name"], "input": map[string]any{}}})
			input, _ := json.Marshal(b["input"])
			send("content_block_delta", map[string]any{"index": i, "delta": map[string]any{
				"type": "input_json_delta", "partial_json": string(input)}})
		}
		send("content_block_stop", map[string]any{"index": i})
	}
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]int{"output_tokens": 1}})
	send("message_stop", map[string]any{})
}

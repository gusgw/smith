package standin

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// In Anthropic's form, a scripted tool call comes back as a tool_use block
// with the reason for stopping that a client acts on, and the key the
// request gave is kept.
func TestAMessageWithAToolCallNotStreamed(t *testing.T) {
	s := New("m", Script{Replies: []Reply{{Text: "Looking.", ToolCalls: []ToolCall{{Name: "Bash", Arguments: map[string]any{"command": "ls -l"}}}}}})
	srv := httptest.NewServer(s)
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/messages", strings.NewReader(
		`{"model":"claude-test","tools":[{"name":"Bash"}],"messages":[{"role":"user","content":[{"type":"text","text":"list"}]}]}`))
	req.Header.Set("X-Api-Key", "made-up")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			ID    string         `json:"id"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Model != "claude-test" || out.StopReason != "tool_use" || len(out.Content) != 2 || out.Content[0].Text != "Looking." ||
		out.Content[1].Type != "tool_use" || out.Content[1].Name != "Bash" || out.Content[1].ID == "" || out.Content[1].Input["command"] != "ls -l" {
		t.Fatalf("unexpected reply: %+v", out)
	}
	if auth := s.Auth(); len(auth) != 1 || auth[0] != "made-up" {
		t.Fatalf("keys kept: %q", auth)
	}
}

// Streamed in Anthropic's form, the text joins back, a tool call's
// arguments arrive as JSON, and the events come in the order a client
// expects, ending with the message's end.
func TestAStreamedMessageArrivesInOrder(t *testing.T) {
	srv := httptest.NewServer(New("m", Script{Replies: []Reply{{Text: "the quick brown fox",
		ToolCalls: []ToolCall{{Name: "Bash", Arguments: map[string]any{"command": "true"}}}}}}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(
		`{"model":"m","stream":true,"tools":[{"name":"Bash"}],"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var events []string
	var text, input, stop strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line, isData := strings.CutPrefix(sc.Text(), "data: ")
		if !isData {
			continue
		}
		var ev struct {
			Type  string `json:"type"`
			Delta struct {
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		if len(events) == 0 || events[len(events)-1] != ev.Type {
			events = append(events, ev.Type)
		}
		text.WriteString(ev.Delta.Text)
		input.WriteString(ev.Delta.PartialJSON)
		stop.WriteString(ev.Delta.StopReason)
	}
	want := "message_start content_block_start content_block_delta content_block_stop " +
		"content_block_start content_block_delta content_block_stop message_delta message_stop"
	if got := strings.Join(events, " "); got != want {
		t.Errorf("events: %s", got)
	}
	if text.String() != "the quick brown fox" || input.String() != `{"command":"true"}` || stop.String() != "tool_use" {
		t.Errorf("text %q, arguments %q, stopped for %q", text.String(), input.String(), stop.String())
	}
}

// A request that offers no tools, as a client makes for a conversation's
// title, does not use up the script in this form either.
func TestAMessageWithoutToolsDoesNotUseTheScript(t *testing.T) {
	srv := httptest.NewServer(New("m", Script{Replies: []Reply{{Text: "scripted"}}, Fallback: "done"}))
	defer srv.Close()
	read := func(body string) string {
		resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			StopReason string                  `json:"stop_reason"`
			Content    []struct{ Text string } `json:"content"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Content) != 1 || out.StopReason != "end_turn" {
			t.Fatalf("%+v %v", out, err)
		}
		return out.Content[0].Text
	}
	if got := read(`{"messages":[{"role":"user","content":"name this"}]}`); got != "Test session" {
		t.Fatalf("a request without tools got %q", got)
	}
	for _, want := range []string{"scripted", "done"} {
		if got := read(`{"tools":[{"name":"Bash"}],"messages":[{"role":"user","content":"go"}]}`); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

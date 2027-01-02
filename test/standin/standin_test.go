package standin

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestPlainRepliesInOrderThenFallback(t *testing.T) {
	srv := httptest.NewServer(New("test-model", Script{Replies: []Reply{{Text: "one"}, {Text: "two"}}, Fallback: "done"}))
	defer srv.Close()
	for _, want := range []string{"one", "two", "done"} {
		var out struct {
			Choices []struct {
				Message      struct{ Content string } `json:"message"`
				FinishReason string                   `json:"finish_reason"`
			} `json:"choices"`
		}
		resp := post(t, srv.URL, `{"model":"test-model","tools":[{"type":"function"}],"messages":[{"role":"user","content":"hi"}]}`)
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := out.Choices[0].Message.Content; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestToolCallNotStreamed(t *testing.T) {
	srv := httptest.NewServer(New("m", Script{Replies: []Reply{{ToolCalls: []ToolCall{{Name: "bash", Arguments: map[string]any{"command": "ls -l"}}}}}}))
	defer srv.Close()
	resp := post(t, srv.URL, `{"tools":[{"type":"function"}],"messages":[{"role":"user","content":"list"}]}`)
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct{ Name, Arguments string } `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	c := out.Choices[0]
	if c.FinishReason != "tool_calls" || len(c.Message.ToolCalls) != 1 || c.Message.ToolCalls[0].Function.Name != "bash" ||
		c.Message.ToolCalls[0].Function.Arguments != `{"command":"ls -l"}` {
		t.Fatalf("unexpected reply: %+v", c)
	}
}

func TestStreamedTextJoinsBackAndEndsWithDone(t *testing.T) {
	text := "the quick brown fox"
	srv := httptest.NewServer(New("m", Script{Replies: []Reply{{Text: text}}}))
	defer srv.Close()
	resp := post(t, srv.URL, `{"stream":true,"tools":[{"type":"function"}],"messages":[{"role":"user","content":"x"}]}`)
	defer resp.Body.Close()
	var got strings.Builder
	var finish string
	done := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := strings.TrimPrefix(sc.Text(), "data: ")
		if line == "" || line == sc.Text() {
			continue
		}
		if line == "[DONE]" {
			done = true
			break
		}
		var chunk struct {
			Choices []struct {
				Delta        struct{ Content string } `json:"delta"`
				FinishReason *string                  `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			t.Fatal(err)
		}
		got.WriteString(chunk.Choices[0].Delta.Content)
		if f := chunk.Choices[0].FinishReason; f != nil {
			finish = *f
		}
	}
	if got.String() != text || finish != "stop" || !done {
		t.Fatalf("got %q finish %q done %v", got.String(), finish, done)
	}
}

func TestWhenMatchesLastUserMessage(t *testing.T) {
	s := New("m", Script{Replies: []Reply{{When: "weather", Text: "sunny"}, {Text: "first"}}})
	srv := httptest.NewServer(s)
	defer srv.Close()
	resp := post(t, srv.URL, `{"tools":[{"type":"function"}],"messages":[{"role":"user","content":"what is the weather"}]}`)
	var out struct {
		Choices []struct{ Message struct{ Content string } } `json:"choices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if out.Choices[0].Message.Content != "sunny" || len(s.Requests()) != 1 {
		t.Fatalf("got %+v, %d requests", out, len(s.Requests()))
	}
}

func TestRequestsWithoutToolsDoNotUseTheScript(t *testing.T) {
	srv := httptest.NewServer(New("m", Script{Replies: []Reply{{Text: "scripted"}}}))
	defer srv.Close()
	read := func(body string) string {
		resp := post(t, srv.URL, body)
		defer resp.Body.Close()
		var out struct {
			Choices []struct{ Message struct{ Content string } } `json:"choices"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Choices[0].Message.Content
	}
	if got := read(`{"messages":[{"role":"user","content":"name this"}]}`); got != "Test session" {
		t.Fatalf("untooled request got %q", got)
	}
	if got := read(`{"tools":[{"type":"function"}],"messages":[{"role":"user","content":"go"}]}`); got != "scripted" {
		t.Fatalf("tooled request got %q", got)
	}
}

// A request that offers no tools, such as a judge's, is answered from the
// plain replies: one whose words the last user message holds, kept if it
// says so, and the others in order; then the usual answer. A reply reports
// the tokens it is given.
func TestPlainRepliesToRequestsWithoutTools(t *testing.T) {
	srv := httptest.NewServer(New("m", Script{Untooled: "usual", Plain: []Reply{
		{When: "push", Text: "kept", Keep: true, Tokens: 40}, {When: "once", Text: "used once"}, {Text: "first"}, {Text: "second"}}}))
	defer srv.Close()
	for _, c := range []struct {
		say, want string
		tokens    int
	}{{"git push", "kept", 40}, {"x", "first", 2}, {"only once", "used once", 2}, {"only once", "second", 2}, {"a push again", "kept", 40}, {"x", "usual", 2}} {
		var out struct {
			Choices []struct {
				Message struct{ Content string } `json:"message"`
			} `json:"choices"`
			Usage struct {
				Total int `json:"total_tokens"`
			} `json:"usage"`
		}
		resp := post(t, srv.URL, `{"messages":[{"role":"system","content":"push once"},{"role":"user","content":"`+c.say+`"}]}`)
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := out.Choices[0].Message.Content; got != c.want || out.Usage.Total != c.tokens {
			t.Errorf("%q: got %q and %d tokens, want %q and %d", c.say, got, out.Usage.Total, c.want, c.tokens)
		}
	}
}

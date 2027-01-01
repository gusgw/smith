package channel

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// claude stands in for Claude Code: it writes lines to the channel and reads
// what comes back.
type claude struct {
	t  *testing.T
	in *io.PipeWriter
	sc *bufio.Scanner
}

func open(t *testing.T, s *Server) claude {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- s.Serve(inR, outW); outW.Close() }()
	t.Cleanup(func() {
		inW.Close()
		go io.Copy(io.Discard, outR)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the channel ended with %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("the channel did not end with its input")
		}
	})
	return claude{t, inW, bufio.NewScanner(outR)}
}

func (c claude) say(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

func (c claude) hear() map[string]any {
	c.t.Helper()
	if !c.sc.Scan() {
		c.t.Fatalf("nothing more: %v", c.sc.Err())
	}
	var m map[string]any
	if err := json.Unmarshal(c.sc.Bytes(), &m); err != nil || m["jsonrpc"] != "2.0" {
		c.t.Fatalf("%v: %s", err, c.sc.Text())
	}
	return m
}

func text(v any) string { b, _ := json.Marshal(v); return string(b) }

// The lines are those that Claude Code 2.1.352 wrote to a channel on
// 1 January 2027, and the channel's are of the forms it took.
func TestAChannelCarriesMessagesAndAnswers(t *testing.T) {
	ready := make(chan bool, 2)
	s := &Server{Name: "x", Version: "1", Instructions: "Answer with the reply tool.",
		Tools: []Tool{{Name: "reply", Description: "Answer", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Call: func(tool string, args json.RawMessage) (string, error) {
			if tool != "reply" {
				return "", errors.New("no tool called " + tool)
			}
			return "sent " + string(args), nil
		},
		Ready: func() { ready <- true }}
	if err := s.Message("too soon", nil); !errors.Is(err, ErrNotOpen) {
		t.Fatalf("a message before the channel is open: %v", err)
	}
	c := open(t, s)
	c.say(`{"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"claude-code","version":"2.1.352"}},"jsonrpc":"2.0","id":0}`)
	m := c.hear()
	r := text(m["result"])
	for _, want := range []string{`"protocolVersion":"2025-11-25"`, `"claude/channel":{}`, `"tools":{}`, "Answer with the reply tool."} {
		if !strings.Contains(r, want) {
			t.Errorf("the greeting lacks %s: %s", want, r)
		}
	}
	if text(m["id"]) != "0" {
		t.Errorf("the greeting answers %v", m["id"])
	}
	c.say(`{"method":"notifications/initialized","jsonrpc":"2.0"}`)
	<-ready
	c.say(`{"method":"tools/list","jsonrpc":"2.0","id":1}`)
	if r := text(c.hear()["result"]); !strings.Contains(r, `"name":"reply"`) || !strings.Contains(r, `"inputSchema":{"type":"object"}`) {
		t.Errorf("the tools: %s", r)
	}
	go s.Message("write the file", map[string]string{"room": "!r"})
	if got := text(c.hear()); got != `{"jsonrpc":"2.0","method":"notifications/claude/channel","params":{"content":"write the file","meta":{"room":"!r"}}}` {
		t.Errorf("a message: %s", got)
	}
	go s.Message("no attributes", nil)
	if got := text(c.hear()["params"]); got != `{"content":"no attributes","meta":{}}` {
		t.Errorf("a message without attributes, which Claude Code would drop: %s", got)
	}
	c.say(`{"method":"tools/call","params":{"name":"reply","arguments":{"text":"done"}},"jsonrpc":"2.0","id":2}`)
	if r := text(c.hear()["result"]); !strings.Contains(r, `"isError":false`) || !strings.Contains(r, `sent {\"text\":\"done\"}`) {
		t.Errorf("a call: %s", r)
	}
	c.say(`{"method":"tools/call","params":{"name":"other"},"jsonrpc":"2.0","id":3}`)
	if r := text(c.hear()["result"]); !strings.Contains(r, `"isError":true`) {
		t.Errorf("a tool that is not there: %s", r)
	}
	c.say(`{"method":"resources/list","jsonrpc":"2.0","id":4}`)
	if r := text(c.hear()["error"]); !strings.Contains(r, "no such method") {
		t.Errorf("a method that is not there: %s", r)
	}
	if err := s.Message("x", map[string]string{"room-name": "y"}); err == nil {
		t.Error("an attribute that Claude Code would drop was sent")
	}
}

// Claude Code takes no messages from a channel that speaks the revision of
// the protocol that has no notifications, so the channel never agrees to it.
func TestAChannelKeepsToARevisionWithNotifications(t *testing.T) {
	for asked, want := range map[string]string{"2025-06-18": "2025-06-18", "2026-07-28": Protocol, "": Protocol} {
		c := open(t, &Server{Name: "x"})
		c.say(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"` + asked + `"}}`)
		if r := text(c.hear()["result"]); !strings.Contains(r, `"protocolVersion":"`+want+`"`) {
			t.Errorf("asked for %q: %s", asked, r)
		}
	}
}

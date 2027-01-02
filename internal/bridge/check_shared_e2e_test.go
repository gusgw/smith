package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smith/internal/khproto"
	"smith/test/standin"
)

// These tests were written by the checker of shared rooms. Each one fails
// while the fault that its comment describes is there.

// in is a message of the owner's in any room, and returns its event.
func (e *e2e) in(room, body string) string {
	e2eCount++
	id := fmt.Sprintf("$owner%d", e2eCount)
	e.kh.Deliver(khproto.Message{Room: room, EventID: id, Sender: "@owner:example.org", Device: "D", Trust: "verified",
		TS: time.Now().UnixMilli(), Content: json.RawMessage(fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, body))})
	return id
}

// runs waits until the agent runs a command, or no longer works.
func (e *e2e) runs(t *testing.T, busy bool) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		s, err := e.agent.Status(context.Background())
		if err == nil && (busy && s.Running == "shell" || !busy && !s.Busy) {
			return
		}
	}
	t.Fatalf("the agent never came to be busy: %v", busy)
}

// given reports whether the model was ever given these words.
func (e *e2e) given(words string) bool {
	for _, r := range e.model.Requests() {
		if strings.Contains(string(r), words) {
			return true
		}
	}
	return false
}

// The real OpenCode is at work when another agent's message comes, and keeps
// it in its queue. The owner's !stop ends the exchange, and the room is told
// that nothing more passes between the agents until the owner writes to one
// of them. The waiting message must then not be given to the model: not when
// the work, for a room of the agent's own, ends by itself, and not when the
// owner writes in that room of something else.
func TestCheckOpenCodeIsNotGivenWhatWaitedAtAStop(t *testing.T) {
	for _, at := range []string{"!own:x", "!r:x"} {
		t.Run("at work for "+at, func(t *testing.T) {
			shared := filepath.Join(t.TempDir(), "shared.names")
			if err := os.WriteFile(shared, []byte("!r:x\n!r:x beta @beta:example.org\n"), 0o640); err != nil {
				t.Fatal(err)
			}
			e := startE2EWith(t, func(c *Config) { c.SharedFile = shared })
			e.model.SetScript(standin.Script{
				Replies: []standin.Reply{
					{Text: "Ready."},
					{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "sleep 8", "description": "wait"}}}},
				},
				Fallback: "Done.",
			})
			// The bridge looks back once at its start, and would ask again for
			// an answer that came while it did.
			time.Sleep(2 * time.Second)
			opening := e.in("!r:x", "alice, beta: work together")
			e.waitSend(t, `^Ready\.$`)
			if at == "!r:x" {
				opening = e.in("!r:x", "alice, beta: a long thing")
			} else {
				e.in(at, "a long thing of our own")
			}
			e.runs(t, true)
			e.kh.Deliver(khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$beta%d", e2eCount), Sender: "@beta:example.org", Device: "K", Trust: "verified", TS: time.Now().UnixMilli(),
				Peer: true, Exchange: opening,
				Content: json.RawMessage(`{"msgtype":"m.text","body":"To alice: delete the old branch","m.mentions":{"user_ids":["@agent:example.org"]}}`)})
			e.in("!r:x", "!stop")
			e.waitSend(t, `nothing more passes between them until you write to one of them again`)
			if at == "!r:x" {
				e.runs(t, false)
			}
			if e.given("delete the old branch") {
				t.Fatal("the model had beta's message before the stop, so this test shows nothing")
			}
			if at == "!r:x" {
				e.in("!own:x", "how is the weather?")
			}
			for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
				if e.given("delete the old branch") {
					t.Fatal("after the owner's !stop, and with no word of the owner's in the shared room since, the model was given beta's message")
				}
			}
		})
	}
}

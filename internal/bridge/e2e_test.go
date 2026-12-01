package bridge

// End-to-end tests: the bridge's own loop, real OpenCode at the pinned
// version driven by the stand-in model, and the fake key holder in place of
// Matrix. They need the OpenCode program: OPENCODE_BIN, or
// scripts/fetch-opencode.sh.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"smith/internal/khproto"
	"smith/internal/khproto/khfake"
	"smith/internal/opencode"
	"smith/test/standin"
)

type e2e struct {
	kh    *khfake.Fake
	model *standin.Server
	b     *Bridge
	agent *OpenCode
}

func startE2E(t *testing.T) *e2e {
	t.Helper()
	bin := os.Getenv("OPENCODE_BIN")
	if bin == "" {
		out, err := exec.Command("../../scripts/fetch-opencode.sh").Output()
		if err != nil {
			t.Skipf("no OpenCode program; set OPENCODE_BIN (%v)", err)
		}
		bin = strings.TrimSpace(string(out))
	}
	model := standin.New("test-model", standin.Script{})
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	root := t.TempDir()
	dir := func(p ...string) string {
		d := filepath.Join(append([]string{root}, p...)...)
		os.MkdirAll(d, 0o755)
		return d
	}
	conf := dir("config", "opencode")
	settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "test-model"}.JSON()
	os.WriteFile(filepath.Join(conf, "opencode.jsonc"), settings, 0o444)
	work := dir("work")
	pwb := make([]byte, 16)
	rand.Read(pwb)
	pw := hex.EncodeToString(pwb)
	cmd := exec.Command(bin, "serve", "--stdio", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Dir = work
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir("home"), "XDG_CONFIG_HOME=" + dir("config"),
		"XDG_DATA_HOME=" + dir("data"), "XDG_STATE_HOME=" + dir("state"), "XDG_CACHE_HOME=" + dir("cache"),
		"OPENCODE_CONFIG_DIR=" + conf, "OPENCODE_PASSWORD=" + pw}, opencode.Env()...)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			cmd.Process.Kill()
		}
	})
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	go io.Copy(io.Discard, stdout)
	var u struct {
		URL string `json:"url"`
	}
	json.Unmarshal([]byte(line), &u)
	if u.URL == "" {
		t.Fatal("OpenCode printed no address")
	}

	kh, err := khfake.Start(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kh.Close)
	kh.SetStatus(khproto.Status{Synced: true, Rooms: []string{"!r:x"}})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oc := opencode.New(u.URL, pw)
	agent := &OpenCode{C: oc, SessionID: "ses_bridgetest", Directory: work}
	if err := agent.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	state, _ := LoadState(t.TempDir())
	b := New(Config{Agent: "alice", Command: "tool", Directory: work}, agent, state, nil)
	ready := make(chan struct{}, 1)
	go oc.ServeTools(ctx, opencode.ToolServer{Name: "matrix", Directory: work, Tools: []opencode.Tool{b.ReplyTool()},
		OnConnect: func() { b.ToolsConnected(); ready <- struct{}{} }})
	<-ready
	events := make(chan Event, 64)
	go agent.Watch(ctx, events)
	go func() {
		for ctx.Err() == nil {
			k, err := DialKeyHolder(ctx, kh.Path)
			if err != nil {
				return
			}
			b.SetOwner(k.Welcome.Owner)
			b.SetRoom(k)
			b.Serve(ctx, k, events)
			b.SetRoom(nil)
			k.Close()
		}
	}()
	return &e2e{kh: kh, model: model, b: b, agent: agent}
}

var e2eCount int

func (e *e2e) owner(body string) string {
	e2eCount++
	id := fmt.Sprintf("$owner%d", e2eCount)
	e.kh.Deliver(khproto.Message{Room: "!r:x", EventID: id, Sender: "@owner:example.org", Device: "D", Trust: "verified",
		TS: time.Now().UnixMilli(), Content: json.RawMessage(fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, body))})
	return id
}

// waitSend waits for a send whose body matches.
func (e *e2e) waitSend(t *testing.T, re string) khproto.Send {
	t.Helper()
	pat := regexp.MustCompile(re)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range e.kh.Sends() {
			if pat.MatchString(s.Body) {
				return s
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	var bodies []string
	for _, s := range e.kh.Sends() {
		bodies = append(bodies, s.Body)
	}
	t.Fatalf("no send matching %q; sends: %q", re, bodies)
	return khproto.Send{}
}

func TestEndToEndPermissionRequestAnsweredFromTheRoom(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "git push --force origin main", "description": "push"}}}},
		{ToolCalls: []standin.ToolCall{{Name: "matrix_reply", Arguments: map[string]any{"text": "Pushed, or tried to."}}}},
		{Text: "Done."},
	}})
	first := e.owner("please force-push")
	req := e.waitSend(t, `Permission needed \(code [A-Z]{2}\)`)
	if !strings.Contains(req.Body, "git push --force origin main") || req.HTML == "" {
		t.Fatalf("request: %+v", req)
	}
	code := codeRe.FindStringSubmatch(req.Body)[1]
	answer := e.owner("yes " + code)
	e.waitSend(t, `^Pushed, or tried to\.$`)
	e.waitSend(t, `allowed once\.$`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		acks := e.kh.Acks()
		if len(acks) == 2 && acks[0] == first && acks[1] == answer {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("acks %v", acks)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, s := range e.kh.Sends() {
		if strings.HasPrefix(s.Request, "final-") {
			t.Fatalf("relayed a final text although the agent replied: %q", s.Body)
		}
	}
}

func TestEndToEndATurnWithoutAReplyIsRelayed(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Fallback: "Four."})
	e.owner("what is 2 + 2?")
	e.waitSend(t, `^Four\.$`)
}

func TestEndToEndStopInterruptsALongCommand(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{
		Replies:  []standin.Reply{{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "sleep 120", "description": "wait"}}}}},
		Fallback: "Stopped.",
	})
	e.owner("wait a long time")
	deadline := time.Now().Add(30 * time.Second)
	for {
		s, _ := e.agent.Status(context.Background())
		if s.Running == "shell" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never started")
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.owner("!status")
	e.waitSend(t, `^Working: running shell\.`)
	e.owner("!stop")
	e.waitSend(t, `^Stopped the agent's current turn\. Any messages`)
	deadline = time.Now().Add(30 * time.Second)
	for {
		s, _ := e.agent.Status(context.Background())
		if !s.Busy {
			if s.LastOutcome != "interrupted" {
				t.Fatalf("outcome %q", s.LastOutcome)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent did not stop")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The same event delivered twice, as when the bridge or the key holder dies
// after the prompt was taken but before the acknowledgement, makes one
// prompt and is acknowledged both times.
func TestEndToEndTheSameEventTwiceIsOnePrompt(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Fallback: "Noted."})
	msg := khproto.Message{Room: "!r:x", EventID: "$twice", Sender: "@owner:example.org", Device: "D", Trust: "verified",
		TS: time.Now().UnixMilli(), Content: json.RawMessage(`{"msgtype":"m.text","body":"say it once"}`)}
	waitAcks := func(n int) {
		deadline := time.Now().Add(60 * time.Second)
		for len(e.kh.Acks()) < n {
			if time.Now().After(deadline) {
				t.Fatalf("acks %v", e.kh.Acks())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	e.kh.Deliver(msg)
	waitAcks(1)
	e.kh.Deliver(msg)
	waitAcks(2)
	time.Sleep(2 * time.Second)
	msgs, err := e.agent.C.Messages(context.Background(), e.agent.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	users := 0
	for _, m := range msgs {
		if m.Type == "user" && m.ID == opencode.PromptID("$twice") {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("%d prompts for one event", users)
	}
}

// A message typed at the terminal, which reaches OpenCode without the
// bridge, is answered there: the bridge posts nothing to the room for it.
func TestEndToEndATurnFromTheTerminalStaysThere(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Fallback: "I am the test model."})
	ctx := context.Background()
	// An id of OpenCode's own form, as its terminal interface makes one.
	id := fmt.Sprintf("msg_%x", time.Now().UnixNano())
	if err := e.agent.C.Prompt(ctx, e.agent.SessionID, opencode.Prompt{ID: id, Text: "Which model are you?"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		msgs, _ := e.agent.C.Messages(ctx, e.agent.SessionID)
		if len(msgs) > 0 && msgs[0].Type == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never ended")
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(3 * time.Second)
	for _, s := range e.kh.Sends() {
		t.Fatalf("posted to the room for a terminal turn: %q", s.Body)
	}
	if from, err := e.agent.FromRoom(ctx); err != nil || from {
		t.Fatalf("FromRoom %v %v", from, err)
	}
}

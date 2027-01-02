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
	"sync"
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
	// outbox is where the agent puts files for the owner, and sendDir
	// where the bridge leaves them for the key holder.
	outbox, sendDir string
}

// shortDir is a folder with a short name, whatever the test is called, for
// a socket, whose path has at most 108 characters.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startE2E(t *testing.T) *e2e { return startE2EWith(t, nil) }

// startE2EWith is startE2E with the bridge's settings changed before the
// bridge is made.
func startE2EWith(t *testing.T, configure func(*Config)) *e2e {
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
	settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "test-model"}.JSON()
	work := dir("work")
	url, pw, _ := runOpenCode(t, bin, root, settings)

	kh, err := khfake.Start(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kh.Close)
	kh.SetStatus(khproto.Status{Synced: true, Rooms: []string{"!r:x"}})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oc := opencode.New(url, pw)
	agent := &OpenCode{C: oc, SessionID: "ses_bridgetest", Directory: work}
	if err := agent.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	state, _ := LoadState(t.TempDir())
	outbox, sendDir := dir("outbox"), dir("files-out")
	cfg := Config{Agent: "alice", Command: "tool", Directory: work, OutboxDir: outbox, OutboxBox: outbox, SendDir: sendDir}
	if configure != nil {
		configure(&cfg)
	}
	b := New(cfg, agent, state, nil)
	// No list of granted secrets is set, so none is looked for.
	ready := make(chan struct{}, 1)
	go oc.ServeTools(ctx, opencode.ToolServer{Name: "matrix", Directory: work, Tools: []opencode.Tool{b.ReplyTool(), b.FileTool()},
		OnConnect: func() { b.ToolsConnected(); ready <- struct{}{} }})
	<-ready
	// As the program does before it serves, so that the rules a test sets are
	// not replaced by the bridge's first ones.
	b.RefreshRules(ctx)
	events := make(chan Event, 64)
	go agent.Watch(ctx, events)
	go func() {
		for ctx.Err() == nil {
			k, err := DialKeyHolder(ctx, kh.Path)
			if err != nil {
				return
			}
			b.SetOwner(k.Welcome.Owner)
			b.SetKeyHolder(k.Welcome.UserID, k.Welcome.Shared)
			b.SetRoom(k)
			b.Serve(ctx, k, events)
			b.SetRoom(nil)
			k.Close()
		}
	}()
	return &e2e{kh: kh, model: model, b: b, agent: agent, outbox: outbox, sendDir: sendDir}
}

// runOpenCode serves OpenCode from the folders under root with the given
// settings, as the box does, and returns its address and password. stop
// ends it, and so does the test's end. Started again with the same root, it
// finds the same sessions.
func runOpenCode(t *testing.T, bin, root string, settings []byte) (url, pw string, stop func()) {
	t.Helper()
	return runOpenCodeIn(t, bin, root, "work", settings)
}

// runOpenCodeIn is runOpenCode in another folder under root than work, as
// when the agent's folder has changed since the conversation was made.
func runOpenCodeIn(t *testing.T, bin, root, folder string, settings []byte) (url, pw string, stop func()) {
	t.Helper()
	dir := func(p ...string) string {
		d := filepath.Join(append([]string{root}, p...)...)
		os.MkdirAll(d, 0o755)
		return d
	}
	conf := dir("config", "opencode")
	os.Remove(filepath.Join(conf, "opencode.jsonc"))
	os.WriteFile(filepath.Join(conf, "opencode.jsonc"), settings, 0o444)
	pwb := make([]byte, 16)
	rand.Read(pwb)
	pw = hex.EncodeToString(pwb)
	cmd := exec.Command(bin, "serve", "--stdio", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Dir = dir(folder)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir("home"), "XDG_CONFIG_HOME=" + dir("config"),
		"XDG_DATA_HOME=" + dir("data"), "XDG_STATE_HOME=" + dir("state"), "XDG_CACHE_HOME=" + dir("cache"),
		"OPENCODE_CONFIG_DIR=" + conf, "OPENCODE_PASSWORD=" + pw}, opencode.Env()...)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop = func() {
		once.Do(func() {
			stdin.Close()
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				cmd.Process.Kill()
				<-done
			}
		})
	}
	t.Cleanup(stop)
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	go io.Copy(io.Discard, stdout)
	var u struct {
		URL string `json:"url"`
	}
	json.Unmarshal([]byte(line), &u)
	if u.URL == "" {
		t.Fatal("OpenCode printed no address")
	}
	return u.URL, pw, stop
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

// A turn that the model endpoint refuses is reported in the room with the
// endpoint's reason, once, and the next message takes up the one that went
// unanswered.
func TestEndToEndAFailedTurnIsReported(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		{Status: 404, Text: "No endpoints found for example/withdrawn-2512."},
		{ToolCalls: []standin.ToolCall{{Name: "matrix_reply", Arguments: map[string]any{"text": "Both read."}}}},
		{Text: "Done."},
	}})
	e.owner("the first question")
	e.waitSend(t, `^The agent's turn failed before it finished\. The reason given:\n\n    No endpoints found for example/withdrawn-2512\.\n\nThe agent still has your message`)
	e.owner("!status")
	e.waitSend(t, `The last turn failed\. The reason given: No endpoints found for example/withdrawn-2512\.`)
	e.owner("the second question")
	e.waitSend(t, `^Both read\.$`)
	var both bool
	for _, r := range e.model.Requests() {
		both = both || strings.Contains(string(r), "the first question") && strings.Contains(string(r), "the second question")
	}
	if !both {
		t.Fatal("the message whose turn failed was not in the next turn")
	}
	// A bridge that starts again finds the failure behind it, and says
	// nothing more.
	e.b.CatchUp(context.Background())
	var told int
	for _, s := range e.kh.Sends() {
		if strings.HasPrefix(s.Request, "failed-") {
			told++
		}
	}
	if told != 1 {
		t.Fatalf("the failure was reported %d times", told)
	}
}

// The same request answered by the poll's button: the vote allows the
// command, which runs, and the poll is ended.
func TestEndToEndPermissionRequestAnsweredByThePoll(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "git push --force origin main", "description": "push"}}}},
		{ToolCalls: []standin.ToolCall{{Name: "matrix_reply", Arguments: map[string]any{"text": "Pushed, or tried to."}}}},
		{Text: "Done."},
	}})
	e.owner("please force-push")
	e.waitSend(t, `Permission needed \(code [A-Z]{2}\)`)
	var poll khproto.SendPoll
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if polls := e.kh.Polls(); len(polls) == 1 {
			poll = polls[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no poll was posted")
		}
	}
	yes := poll.Answers[0].ID
	if !strings.HasSuffix(yes, "-yes") || poll.Answers[0].Text != "Allow once" {
		t.Fatalf("the poll: %+v", poll)
	}
	e2eCount++
	e.kh.Deliver(khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$owner%d", e2eCount), Sender: "@owner:example.org",
		Device: "D", Trust: "verified", TS: time.Now().UnixMilli(), Vote: []string{yes},
		Content: json.RawMessage(fmt.Sprintf(`{"org.matrix.msc3381.poll.response":{"answers":[%q]}}`, yes))})
	e.waitSend(t, `^Pushed, or tried to\.$`)
	e.waitSend(t, `allowed once\.$`)
	for deadline := time.Now().Add(30 * time.Second); len(e.kh.Ends()) != 1; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the poll was not ended")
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

// With the real OpenCode: an edit's request carries its diff and says where
// the file lies, and a command's request names the folder it really runs
// in, which the request itself does not carry.
func TestEndToEndARequestShowsTheDiffAndTheRealFolder(t *testing.T) {
	e := startE2E(t)
	ctx := context.Background()
	rules := append(DefaultRules(nil, nil), opencode.Rule{Action: "edit", Resource: "*", Effect: "ask"})
	if err := e.agent.C.SetPermissions(ctx, e.agent.SessionID, rules); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "write", Arguments: map[string]any{"path": "notes/a.txt", "content": "hello\nworld\n"}}}},
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "git push --force origin main",
			"workdir": elsewhere, "description": "push"}}}},
		{Text: "Done."},
	}})
	e.owner("write the notes, then push")
	edit := e.waitSend(t, `Permission needed \(code [A-Z]{2}\): the agent wants to change a file`)
	for _, want := range []string{"    notes/a.txt\n    (inside the granted folder " + e.agent.Directory + ")\n",
		"A new file (+2 -0 lines):\n@@ -0,0 +1,2 @@\n+hello\n+world\n"} {
		if !strings.Contains(edit.Body, want) {
			t.Fatalf("no %q in the edit's request:\n%s", want, edit.Body)
		}
	}
	e.owner("yes " + codeRe.FindStringSubmatch(edit.Body)[1])
	push := e.waitSend(t, `the agent wants to run a command`)
	if want := "    git push --force origin main\n\nin " + elsewhere + " (outside the granted folders)\n"; !strings.Contains(push.Body, want) {
		t.Fatalf("no %q in the command's request:\n%s", want, push.Body)
	}
	e.owner("no " + codeRe.FindStringSubmatch(push.Body)[1] + " not from there")
	e.waitSend(t, `refused\.$`)
}

// With the real OpenCode: stopping a turn that waits for permission takes
// the request away, and its message in the room says why.
func TestEndToEndAStoppedTurnWithdrawsItsRequest(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{
		Replies: []standin.Reply{{ToolCalls: []standin.ToolCall{{Name: "shell",
			Arguments: map[string]any{"command": "git push --force origin main", "description": "push"}}}}},
		Fallback: "Stopped.",
	})
	e.owner("please force-push")
	req := e.waitSend(t, `Permission needed \(code [A-Z]{2}\)`)
	code := codeRe.FindStringSubmatch(req.Body)[1]
	e.owner("!stop")
	update := e.waitSend(t, `^Permission `+code+`: .* — withdrawn: the agent's turn was stopped\.$`)
	if update.Replaces == "" {
		t.Fatalf("not an update of the request's message: %+v", update)
	}
	e.owner("yes " + code)
	e.waitSend(t, `^No request is waiting with code `+code+`\.$`)
}

// With the real OpenCode: the status names the running turn and counts the
// same call made again and again, and the alert follows.
func TestEndToEndTheSameCallAgainAndAgainIsAlerted(t *testing.T) {
	e := startE2E(t)
	var replies []standin.Reply
	for range RepeatAlert + 2 {
		replies = append(replies, standin.Reply{ToolCalls: []standin.ToolCall{{Name: "shell",
			Arguments: map[string]any{"command": "sleep 2", "description": "wait"}}}})
	}
	e.model.SetScript(standin.Script{Replies: replies, Fallback: "Done."})
	e.owner("wait, again and again")
	ctx := context.Background()
	deadline := time.Now().Add(60 * time.Second)
	for {
		s, _ := e.agent.Status(ctx)
		if s.Busy && s.Repeats >= RepeatAlert {
			if s.Repeated != "shell sleep 2" || s.Turn == "" {
				t.Fatalf("status %+v", s)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the repeats were never counted: %+v", s)
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.b.Alert(ctx)
	e.b.Alert(ctx)
	e.waitSend(t, `^The agent has made the same call \d+ times in a row, and may be going round in circles:\n\n    shell sleep 2\n\n!status`)
	alerts := 0
	for _, s := range e.kh.Sends() {
		if strings.HasPrefix(s.Request, "alert-") {
			alerts++
		}
	}
	if alerts != 1 {
		t.Fatalf("%d alerts for one turn", alerts)
	}
	e.owner("!stop")
	e.waitSend(t, `^Stopped the agent's current turn\.`)
}

// With the real OpenCode and the bridge's own loop: a message that waited
// two hours is acknowledged and kept back, and reaches the agent only when
// the owner says so.
func TestEndToEndAMessageThatWaitedIsKeptBack(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Fallback: "Here I am."})
	e.kh.Deliver(khproto.Message{Room: "!r:x", EventID: "$stale", Sender: "@owner:example.org", Device: "D", Trust: "verified",
		TS: time.Now().Add(-2 * time.Hour).UnixMilli(), Content: json.RawMessage(`{"msgtype":"m.text","body":"are you there?"}`)})
	ask := e.waitSend(t, `^1 message from you waited while the agent was away, the oldest for 2 hours \(code [A-Z]{2}\)`)
	deadline := time.Now().Add(30 * time.Second)
	for len(e.kh.Acks()) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("the kept message was not acknowledged")
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
	for _, s := range e.kh.Sends() {
		if s.Body == "Here I am." {
			t.Fatal("the agent answered before the owner said to pass the message on")
		}
	}
	e.owner("yes " + codeRe.FindStringSubmatch(ask.Body)[1])
	e.waitSend(t, `^Here I am\.$`)
	e.waitSend(t, `^Waiting messages [A-Z]{2} — passed on to the agent\.$`)
}

// With the real OpenCode: the agent is offered the tool for sending a file
// beside the reply tool, and a call to it leaves the file for the key
// holder and asks for it to be sent to the room.
func TestEndToEndTheAgentSendsAFile(t *testing.T) {
	e := startE2E(t)
	if err := os.WriteFile(filepath.Join(e.outbox, "summary.txt"), []byte("All done.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "matrix_send_file", Arguments: map[string]any{"path": "summary.txt", "caption": "The summary."}}}},
		{ToolCalls: []standin.ToolCall{{Name: "matrix_reply", Arguments: map[string]any{"text": "Sent you the summary."}}}},
		{Text: "Done."},
	}})
	e.owner("send me the summary")
	e.waitSend(t, `^Sent you the summary\.$`)
	files := e.kh.Files()
	if len(files) != 1 || files[0].Room != "!r:x" || files[0].Name != "summary.txt" || files[0].MimeType != "text/plain" || files[0].Caption != "The summary." {
		t.Fatalf("asked of the key holder: %+v", files)
	}
	data, err := os.ReadFile(filepath.Join(e.sendDir, files[0].File))
	if err != nil || string(data) != "All done.\n" {
		t.Fatalf("left for the key holder: %q, %v", data, err)
	}
}

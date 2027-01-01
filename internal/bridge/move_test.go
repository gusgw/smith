package bridge

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"smith/internal/opencode"
	"smith/test/standin"
)

// An agent that has moved to another machine may find its project at
// another path there, while OpenCode's record of its conversation, which
// moved with it, names the old one. These tests run the real
// OpenCode on such a record: the same data, started again in a folder with
// another name, the old one gone.

// kinds lists the kinds of a conversation's messages, oldest first.
func kinds(t *testing.T, o *OpenCode) []string {
	t.Helper()
	msgs, err := o.C.MessagesUntil(context.Background(), o.SessionID, func([]opencode.Message) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range slices.Backward(msgs) {
		out = append(out, m.Type)
	}
	return out
}

// The bridge moves an adopted conversation to the agent's folder with
// OpenCode's own move: the conversation is kept whole, OpenCode records the
// change in it, and the model is told where it now works. A start in the
// same folder moves nothing.
func TestAConversationFollowsItsFolder(t *testing.T) {
	bin := openCodeBin(t)
	model := standin.New("m", standin.Script{Fallback: "Done."})
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	root := t.TempDir()
	settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "m"}.JSON()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// start runs OpenCode in a folder under root, and the bridge's side of
	// the conversation for that folder.
	start := func(folder string) (*OpenCode, func()) {
		t.Helper()
		url, pw, stop := runOpenCodeIn(t, bin, root, folder, settings)
		agent := &OpenCode{C: opencode.New(url, pw), SessionID: "ses_movetest", Directory: filepath.Join(root, folder), Model: "m"}
		if err := agent.Start(ctx, nil); err != nil {
			t.Fatal(err)
		}
		return agent, stop
	}
	// turn gives the agent one message and waits for the end of its turn.
	turn := func(agent *OpenCode, text string) {
		t.Helper()
		if err := agent.Prompt(ctx, "$"+text, text, false); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			msgs, err := agent.C.Messages(ctx, agent.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if i := slices.IndexFunc(msgs, func(m opencode.Message) bool { return m.Type == "user" && m.Prompt == text }); i > 0 && msgs[0].Type == "idle" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the turn for %q did not end", text)
			}
		}
	}
	switched := func(agent *OpenCode) int {
		n := 0
		for _, k := range kinds(t, agent) {
			if k == "location-switched" {
				n++
			}
		}
		return n
	}

	agent, stop := start("here")
	turn(agent, "what was said on the old machine")
	stop()
	here, there := filepath.Join(root, "here"), filepath.Join(root, "there")
	if err := os.Rename(here, there); err != nil {
		t.Fatal(err)
	}

	agent, stop = start("there")
	s, err := agent.C.GetSession(ctx, agent.SessionID)
	if err != nil || s.Location.Directory != there {
		t.Fatalf("the conversation is in %q, want %q (%v)", s.Location.Directory, there, err)
	}
	if n := switched(agent); n != 1 {
		t.Fatalf("OpenCode recorded %d moves of the conversation, want 1: %v", n, kinds(t, agent))
	}
	before := len(model.Requests())
	turn(agent, "what is said on the new one")
	asked := model.Requests()[before:]
	if len(asked) == 0 {
		t.Fatal("the moved conversation asked nothing of the model")
	}
	last := string(asked[len(asked)-1])
	for _, want := range []string{"what was said on the old machine", "what is said on the new one", "Working directory: " + there} {
		if !strings.Contains(last, want) {
			t.Errorf("the model was not given %q after the move", want)
		}
	}
	stop()

	// Started again where it is, nothing moves.
	agent, stop = start("there")
	defer stop()
	if n := switched(agent); n != 1 {
		t.Errorf("a start in the same folder moved the conversation again: %v", kinds(t, agent))
	}
}

// What the bridge relies on in OpenCode, once a conversation's folder is
// gone and OpenCode has started again: it takes no prompt for the
// conversation, but does take a message of the caller's own, without
// setting anything going; it moves the conversation only to a folder that
// exists; and the move sets the agent going on that message.
func TestOpenCodeAndAFolderThatIsGone(t *testing.T) {
	bin := openCodeBin(t)
	model := standin.New("m", standin.Script{Replies: []standin.Reply{{Text: "Before the move."}, {Text: "After the move."}}})
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	root := t.TempDir()
	settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "m"}.JSON()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const sid = "ses_gonetest"
	here, there := filepath.Join(root, "here"), filepath.Join(root, "there")
	ended := func(c *opencode.Client, turns int) []opencode.Message {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
			msgs, err := c.Messages(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, m := range msgs {
				if m.Type == "idle" {
					n++
				}
			}
			if n >= turns {
				return msgs
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d turns did not end", turns)
			}
		}
	}

	url, pw, stop := runOpenCodeIn(t, bin, root, "here", settings)
	c := opencode.New(url, pw)
	if s, err := c.CreateSession(ctx, opencode.CreateSession{ID: sid, Directory: here}); err != nil || s.Location.Directory != here {
		t.Fatalf("a new conversation is in %q, want %q (%v)", s.Location.Directory, here, err)
	}
	if err := c.Prompt(ctx, sid, opencode.Prompt{ID: opencode.PromptID("$before"), Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	ended(c, 1)
	stop()
	if err := os.Rename(here, there); err != nil {
		t.Fatal(err)
	}

	url, pw, stop = runOpenCodeIn(t, bin, root, "there", settings)
	defer stop()
	c = opencode.New(url, pw)
	if s, err := c.CreateSession(ctx, opencode.CreateSession{ID: sid, Directory: there}); err != nil || s.Location.Directory != here {
		t.Fatalf("the adopted conversation is in %q, want its old folder %q (%v)", s.Location.Directory, here, err)
	}
	err := c.Prompt(ctx, sid, opencode.Prompt{ID: opencode.PromptID("$gone"), Text: "are you there?"})
	var refused *opencode.Error
	if !errors.As(err, &refused) || refused.Status != 404 || !strings.Contains(refused.Body, "Location not found") {
		t.Fatalf("a prompt for a conversation whose folder is gone: %v, want HTTP 404, Location not found", err)
	}
	own := opencode.PromptID("$own")
	for range 2 { // a second with the same name is no error
		if err := c.Admit(ctx, sid, own, "go on in the new folder"); err != nil {
			t.Fatalf("admitting a message of our own: %v", err)
		}
	}
	if active, err := c.Active(ctx); err != nil || slices.Contains(active, sid) {
		t.Fatalf("admitting a message set the agent going (%v)", err)
	}
	if err := c.Move(ctx, sid, filepath.Join(root, "nowhere")); err == nil {
		t.Fatal("moved a conversation to a folder that does not exist")
	}
	if err := c.Move(ctx, sid, there); err != nil {
		t.Fatal(err)
	}
	msgs := ended(c, 2)
	if s, err := c.GetSession(ctx, sid); err != nil || s.Location.Directory != there {
		t.Fatalf("after the move the conversation is in %q, want %q (%v)", s.Location.Directory, there, err)
	}
	var order []string
	for _, m := range slices.Backward(msgs) {
		order = append(order, m.Type)
	}
	// The earlier turn, the move, then our message and its answer.
	moved, ours := slices.Index(order, "location-switched"), slices.Index(order, "synthetic")
	if moved < 0 || ours < moved || !slices.Contains(order[:moved], "user") || msgs[1].Text() != "After the move." {
		t.Fatalf("the conversation after the move: %v", order)
	}
	if i := slices.IndexFunc(msgs, func(m opencode.Message) bool { return m.Type == "synthetic" }); msgs[i].ID != own {
		t.Errorf("our message is called %q, want %q", msgs[i].ID, own)
	}
	// Admitted twice under one name, it is one message.
	if n := len(slices.DeleteFunc(slices.Clone(order), func(kind string) bool { return kind != "synthetic" })); n != 1 {
		t.Errorf("our message is in the conversation %d times: %v", n, order)
	}
}

// The agent is stopped while it runs a command, with another message
// waiting, and is started on another machine with its project at another
// path. Both messages are answered, the interrupted one first, as after
// any restart, and the conversation is in the new folder.
func TestAMoveLosesNoMessage(t *testing.T) {
	wait := WakeWait
	WakeWait = 300 * time.Millisecond
	t.Cleanup(func() { WakeWait = wait })
	m := newMachine(t)
	m.folder = "here"
	m.model.SetScript(standin.Script{Replies: []standin.Reply{
		when("first question", shell("sleep 30")),
		when("restarted while you worked", reply("The first answer.")), when("restarted while you worked", standin.Reply{Text: "Done."}),
		when("second question", reply("The second answer.")), when("second question", standin.Reply{Text: "Done."}),
	}, Fallback: "(nothing scripted)"})
	m.on(t)
	m.owner("first question")
	m.running(t, "shell")
	second := m.owner("second question")
	m.until(t, "the second acknowledgement", func() bool { return slices.Contains(m.kh.Acks(), second) })
	m.off()
	there := filepath.Join(m.root, "there")
	if err := os.Rename(filepath.Join(m.root, "here"), there); err != nil {
		t.Fatal(err)
	}
	m.folder = "there"
	m.on(t)
	m.until(t, "both answers", func() bool { return len(m.said()) >= 2 })
	m.idle(t)
	if got := m.said(); !slices.Equal(got, []string{"The first answer.", "The second answer."}) {
		t.Errorf("the room was sent %q", got)
	}
	s, err := m.agent.C.GetSession(context.Background(), m.agent.SessionID)
	if err != nil || s.Location.Directory != there {
		t.Errorf("the conversation is in %q, want %q (%v)", s.Location.Directory, there, err)
	}
}

// Only a message that waits is left when the agent moves: moving the
// conversation sets the agent going on it.
func TestAMoveSetsTheQueueGoing(t *testing.T) {
	wait := WakeWait
	WakeWait = 300 * time.Millisecond
	t.Cleanup(func() { WakeWait = wait })
	m := newMachine(t)
	m.folder = "here"
	m.model.SetScript(standin.Script{Replies: []standin.Reply{{Text: "One."}, {Text: "Two."}}})
	m.on(t)
	<-m.b.toolsUp
	time.Sleep(time.Second)
	m.owner("one")
	m.until(t, "the first answer", func() bool { return len(m.said()) == 1 })
	m.idle(t)
	ctx := context.Background()
	// Admitted, and not begun, as when the agent is stopped at that moment.
	id := opencode.PromptID("$waiting")
	begin := false
	if err := m.agent.C.Prompt(ctx, m.agent.SessionID, opencode.Prompt{ID: id, Text: "[Matrix message from @o:x in room !r:x, event $w, at now]\ntwo",
		Delivery: "queue", Resume: &begin}); err != nil {
		t.Fatal(err)
	}
	m.off()
	there := filepath.Join(m.root, "there")
	if err := os.Rename(filepath.Join(m.root, "here"), there); err != nil {
		t.Fatal(err)
	}
	m.folder = "there"
	m.on(t)
	m.until(t, "the second answer", func() bool { return len(m.said()) == 2 })
	if got := m.said(); !slices.Equal(got, []string{"One.", "Two."}) {
		t.Errorf("the room was sent %q", got)
	}
	if s, err := m.agent.C.GetSession(ctx, m.agent.SessionID); err != nil || s.Location.Directory != there {
		t.Errorf("the conversation is in %q, want %q (%v)", s.Location.Directory, there, err)
	}
}

// What waits behind a turn that the owner stopped waits until they write
// again, as the room was told, and a stopped turn is not taken up again.
// That holds when the agent starts again, and it holds when it starts on
// another machine with its project in another folder, though moving the
// conversation there would set the agent going. Once the owner writes, the
// conversation is moved, and what waited is answered first.
func TestAMoveLeavesAStoppedAgentStopped(t *testing.T) {
	wait := WakeWait
	WakeWait = 300 * time.Millisecond
	t.Cleanup(func() { WakeWait = wait })
	for _, c := range []struct {
		name    string
		waiting bool
		folder  string
	}{{"alone", false, "there"}, {"waiting", true, "there"}, {"restart", true, "here"}} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t)
			m.folder = "here"
			m.model.SetScript(standin.Script{Replies: []standin.Reply{
				when("first question", shell("sleep 30")),
				when("second question", reply("The second answer.")), when("second question", standin.Reply{Text: "Done."}),
				when("third question", reply("The third answer.")), when("third question", standin.Reply{Text: "Done."}),
			}, Fallback: "(nothing scripted)"})
			m.on(t)
			m.owner("first question")
			m.running(t, "shell")
			if c.waiting {
				second := m.owner("second question")
				m.until(t, "the second acknowledgement", func() bool { return slices.Contains(m.kh.Acks(), second) })
			}
			m.owner("!stop")
			m.until(t, "the word that what waits does so", func() bool {
				return slices.ContainsFunc(m.said(), func(s string) bool { return strings.Contains(s, Parked) })
			})
			m.idle(t)
			m.off()
			if c.folder != "here" {
				if err := os.Rename(filepath.Join(m.root, "here"), filepath.Join(m.root, c.folder)); err != nil {
					t.Fatal(err)
				}
			}
			m.folder = c.folder
			asked, said := len(m.model.Requests()), len(m.said())
			m.on(t)
			<-m.b.toolsUp
			time.Sleep(4 * time.Second)
			if n := len(m.model.Requests()) - asked; n > 0 {
				t.Fatalf("nobody wrote to the agent, and it set off (%d requests of the model): %q", n, m.said()[said:])
			}
			m.owner("third question")
			want := []string{"The second answer.", "The third answer."}
			if !c.waiting {
				want = want[1:]
			}
			m.until(t, "the answers", func() bool { return len(m.said()) >= said+len(want) })
			m.idle(t)
			if got := m.said()[said:]; !slices.Equal(got, want) {
				t.Errorf("once the owner wrote, the room was sent %q, want %q", got, want)
			}
			s, err := m.agent.C.GetSession(context.Background(), m.agent.SessionID)
			if err != nil || s.Location.Directory != filepath.Join(m.root, c.folder) {
				t.Errorf("the conversation is in %q (%v)", s.Location.Directory, err)
			}
		})
	}
}

// What travels with an agent is OpenCode's own record of its conversation,
// as it is on disk. This shows that the program puts neither the model's
// key nor OpenCode's password there: after a turn with a key of its own,
// neither is in any file that OpenCode keeps, though the key reached the
// model endpoint.
func TestOpenCodesRecordHoldsNoKeyOfOurs(t *testing.T) {
	bin := openCodeBin(t)
	model := standin.New("m", standin.Script{Fallback: "Done."})
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	root := t.TempDir()
	const key = "model-key-0123456789abcdef-for-this-test"
	tokenFile := filepath.Join(root, "model-token")
	if err := os.WriteFile(tokenFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", TokenFile: tokenFile, Model: "m"}.JSON()
	url, pw, stop := runOpenCode(t, bin, root, settings)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	agent := &OpenCode{C: opencode.New(url, pw), SessionID: "ses_keytest", Directory: filepath.Join(root, "work"), Model: "m"}
	if err := agent.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.Prompt(ctx, "$key", "hello", false); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if msgs, _ := agent.C.Messages(ctx, agent.SessionID); len(msgs) > 1 && msgs[0].Type == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn did not end")
		}
	}
	if auth := model.Auth(); len(auth) == 0 || !strings.Contains(auth[len(auth)-1], key) {
		t.Fatalf("the key did not reach the model endpoint, so this shows nothing: %q", auth)
	}
	stop()
	files := 0
	for _, part := range []string{"data", "state", "cache"} {
		err := filepath.WalkDir(filepath.Join(root, part), func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			for what, secret := range map[string]string{"the model's key": key, "OpenCode's password": pw} {
				if bytes.Contains(b, []byte(secret)) {
					t.Errorf("%s holds %s", path, what)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "data", "opencode", "opencode.db")); err != nil || files == 0 {
		t.Fatalf("OpenCode's record is not where it is taken from (%v)", err)
	}
}

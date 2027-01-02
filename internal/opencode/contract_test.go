package opencode_test

// Contract tests: they run the pinned OpenCode release against the stand-in
// model and check every behaviour the bridge relies on. They
// need the OpenCode program: OPENCODE_BIN, or scripts/fetch-opencode.sh,
// which downloads and checks the pinned release once.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"smith/internal/attach"
	"smith/internal/opencode"
	"smith/test/standin"
)

const wait = 60 * time.Second

func opencodeBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("OPENCODE_BIN"); p != "" {
		return p
	}
	out, err := exec.Command("../../scripts/fetch-opencode.sh").Output()
	if err != nil {
		t.Skipf("no OpenCode program; set OPENCODE_BIN (%v)", err)
	}
	return strings.TrimSpace(string(out))
}

func pinnedVersion(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../internal/pin/opencode.pin")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^VERSION=(\S+)`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no VERSION in opencode.pin")
	}
	return string(m[1])
}

// server is one running OpenCode with its own stand-in model.
type server struct {
	c     *opencode.Client
	model *standin.Server
	work  string
}

type serverOptions struct {
	allowProjectConfig bool
	workFiles          map[string]string  // files to create in the work folder
	settings           *opencode.Settings // a real endpoint instead of the stand-in
	env                []string           // more of OpenCode's environment
	root               string             // its folders, if not new ones
	instructions       []string           // files of instructions
}

func startServer(t *testing.T, cleanup func(func()), opts serverOptions) *server {
	t.Helper()
	bin := opencodeBinary(t)
	model := standin.New("test-model", standin.Script{})
	ms := httptest.NewServer(model)
	cleanup(ms.Close)

	root := opts.root
	if root == "" {
		var err error
		if root, err = os.MkdirTemp("", "opencode-contract-"); err != nil {
			t.Fatal(err)
		}
		cleanup(func() { os.RemoveAll(root) })
	}
	dir := func(parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	confDir := dir("config", "opencode")
	use := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "test-model", Instructions: opts.instructions}
	if opts.settings != nil {
		use = *opts.settings
	}
	settings, err := use.JSON()
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(confDir, "opencode.jsonc")) // an earlier start's
	if err := os.WriteFile(filepath.Join(confDir, "opencode.jsonc"), settings, 0o444); err != nil {
		t.Fatal(err)
	}
	work := dir("work")
	for name, content := range opts.workFiles {
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pw := make([]byte, 16)
	rand.Read(pw)
	password := hex.EncodeToString(pw)

	cmd := exec.Command(bin, "serve", "--stdio", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Dir = work
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir("home"),
		"XDG_CONFIG_HOME=" + dir("config"),
		"XDG_DATA_HOME=" + dir("data"),
		"XDG_STATE_HOME=" + dir("state"),
		"XDG_CACHE_HOME=" + dir("cache"),
		"OPENCODE_CONFIG_DIR=" + confDir,
		"OPENCODE_PASSWORD=" + password,
	}
	cmd.Env = append(cmd.Env, opts.env...)
	for _, e := range opencode.Env() {
		if opts.allowProjectConfig && strings.HasPrefix(e, "OPENCODE_DISABLE_PROJECT_CONFIG=") {
			continue
		}
		cmd.Env = append(cmd.Env, e)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	errFile, err := os.Create(filepath.Join(root, "opencode.err"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = errFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Closing standard input is how the server is told to stop.
	cleanup(func() {
		stdin.Close()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			cmd.Process.Kill()
			<-done
		}
		errFile.Close()
	})

	urlc := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		var v struct {
			URL string `json:"url"`
		}
		json.Unmarshal([]byte(line), &v)
		urlc <- v.URL
		io_discard(stdout)
	}()
	select {
	case u := <-urlc:
		if u == "" {
			t.Fatalf("OpenCode printed no address; stderr in %s", errFile.Name())
		}
		return &server{c: opencode.New(u, password), model: model, work: work}
	case err := <-done:
		b, _ := os.ReadFile(errFile.Name())
		t.Fatalf("OpenCode exited: %v\n%s", err, b)
	case <-time.After(wait):
		t.Fatal("OpenCode did not start")
	}
	return nil
}

func io_discard(r interface{ Read([]byte) (int, error) }) {
	buf := make([]byte, 4096)
	for {
		if _, err := r.Read(buf); err != nil {
			return
		}
	}
}

// One server is shared by the tests that need nothing special, because
// starting OpenCode takes a few seconds. Each test uses its own session.
var (
	sharedOnce    sync.Once
	shared        *server
	sharedCleanup []func()
	sharedMu      sync.Mutex // tests that use the shared model run one at a time
)

func TestMain(m *testing.M) {
	code := m.Run()
	for i := len(sharedCleanup) - 1; i >= 0; i-- {
		sharedCleanup[i]()
	}
	os.Exit(code)
}

func useShared(t *testing.T, script standin.Script) *server {
	t.Helper()
	sharedOnce.Do(func() {
		shared = startServer(t, func(f func()) { sharedCleanup = append(sharedCleanup, f) }, serverOptions{})
	})
	if shared == nil {
		t.Skip("shared OpenCode server did not start")
	}
	sharedMu.Lock()
	t.Cleanup(sharedMu.Unlock)
	shared.model.SetScript(script)
	return shared
}

var idClean = regexp.MustCompile(`[^a-z0-9]+`)

func newID(t *testing.T, prefix string) string {
	b := make([]byte, 4)
	rand.Read(b)
	return prefix + "_" + idClean.ReplaceAllString(strings.ToLower(t.Name()), "") + hex.EncodeToString(b)
}

func ctxFor(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 3*wait)
	t.Cleanup(cancel)
	return ctx
}

func newSession(t *testing.T, s *server, rules []opencode.Rule) string {
	t.Helper()
	sess, err := s.c.CreateSession(ctxFor(t), opencode.CreateSession{ID: newID(t, "ses"), Directory: s.work, Permissions: rules})
	if err != nil {
		t.Fatal(err)
	}
	return sess.ID
}

func waitFor[T any](t *testing.T, what string, f func() (T, bool, error)) T {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		v, ok, err := f()
		if err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		if ok {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitTurns waits until the session has ended n turns, and returns its
// messages, newest first.
func waitTurns(t *testing.T, s *server, sid string, n int) []opencode.Message {
	t.Helper()
	return waitFor(t, fmt.Sprintf("%d ended turns", n), func() ([]opencode.Message, bool, error) {
		msgs, err := s.c.Messages(ctxFor(t), sid)
		idle := 0
		for _, m := range msgs {
			if m.Type == "idle" {
				idle++
			}
		}
		return msgs, idle >= n, err
	})
}

func lastAssistantText(msgs []opencode.Message) string {
	for _, m := range msgs {
		if m.Type == "assistant" && m.Text() != "" {
			return m.Text()
		}
	}
	return ""
}

var shellAsk = []opencode.Rule{{Action: "shell", Resource: "*", Effect: "ask"}}

func TestInfoReportsThePinnedVersion(t *testing.T) {
	s := useShared(t, standin.Script{})
	info, err := s.c.Info(ctxFor(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := pinnedVersion(t); info.Version != want {
		t.Fatalf("version %q, pinned %q", info.Version, want)
	}
}

func TestWrongPasswordIsRefused(t *testing.T) {
	s := useShared(t, standin.Script{})
	bad := opencode.New(s.c.BaseURL, "wrong")
	_, err := bad.Info(ctxFor(t))
	var e *opencode.Error
	if !errors.As(err, &e) || e.Status != 401 {
		t.Fatalf("got %v, want HTTP 401", err)
	}
}

func TestCreateSessionAdoptsAnExistingID(t *testing.T) {
	s := useShared(t, standin.Script{})
	ctx := ctxFor(t)
	id := newID(t, "ses")
	a, err := s.c.CreateSession(ctx, opencode.CreateSession{ID: id, Directory: s.work, Permissions: shellAsk})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.c.CreateSession(ctx, opencode.CreateSession{ID: id, Directory: s.work})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if a.ID != id || b.ID != id {
		t.Fatalf("ids %q and %q, want %q", a.ID, b.ID, id)
	}
	deny := []opencode.Rule{{Action: "shell", Resource: "*", Effect: "deny"}}
	if err := s.c.SetPermissions(ctx, id, deny); err != nil {
		t.Fatal(err)
	}
	c, err := s.c.CreateSession(ctx, opencode.CreateSession{ID: id, Directory: s.work})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Permissions) != 1 || c.Permissions[0] != deny[0] {
		t.Fatalf("permissions after update: %+v", c.Permissions)
	}
}

func TestPermissionRoundTrip(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "echo contract-ok", "description": "say ok"}}}},
		{Text: "All done."},
	}})
	ctx := ctxFor(t)
	sid := newSession(t, s, shellAsk)

	var mu sync.Mutex
	var types []string
	evctx, stop := context.WithCancel(ctx)
	defer stop()
	go s.c.Events(evctx, nil, 45*time.Second, func(e opencode.Event) {
		if e.SessionID() == sid {
			mu.Lock()
			types = append(types, e.Type)
			mu.Unlock()
		}
	})

	// The same prompt ID admitted twice is one message.
	p := opencode.Prompt{ID: opencode.PromptID("$" + newID(t, "event") + ":example.org"), Text: "run the command"}
	for range 2 {
		if err := s.c.Prompt(ctx, sid, p); err != nil {
			t.Fatal(err)
		}
	}
	req := waitFor(t, "a permission request", func() (opencode.PermissionRequest, bool, error) {
		reqs, err := s.c.Permissions(ctx, sid)
		if len(reqs) > 0 {
			return reqs[0], true, err
		}
		return opencode.PermissionRequest{}, false, err
	})
	if req.Action != "shell" || len(req.Resources) != 1 || req.Resources[0] != "echo contract-ok" {
		t.Fatalf("request %+v", req)
	}
	if err := s.c.ReplyPermission(ctx, sid, req.ID, "once", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.c.ReplyPermission(ctx, sid, req.ID, "once", ""); !errors.Is(err, opencode.ErrNotPending) {
		t.Fatalf("second answer: got %v, want ErrNotPending", err)
	}
	msgs := waitTurns(t, s, sid, 1)
	if got := lastAssistantText(msgs); got != "All done." {
		t.Fatalf("reply %q", got)
	}
	users := 0
	for _, m := range msgs {
		if m.Type == "user" {
			users++
		}
	}
	if users != 1 {
		t.Fatalf("%d user messages after admitting one prompt twice", users)
	}
	if msgs[0].Type != "idle" || msgs[0].Outcome != "succeeded" {
		t.Fatalf("newest message %s/%s, want idle/succeeded", msgs[0].Type, msgs[0].Outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("event types for the session: %v", types)
	if !hasPrefix(types, "permission.") {
		t.Fatalf("no permission events in %v", types)
	}
}

// The server password is passed in OpenCode's environment, which OpenCode
// removes before running tools, so the shell tool cannot print it.
func TestShellCannotSeeTheServerPassword(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "env", "description": "show environment"}}}},
		{Text: "Listed."},
	}})
	sid := newSession(t, s, []opencode.Rule{{Action: "shell", Resource: "*", Effect: "allow"}})
	if err := s.c.Prompt(ctxFor(t), sid, opencode.Prompt{ID: newID(t, "msg"), Text: "show env"}); err != nil {
		t.Fatal(err)
	}
	msgs := waitTurns(t, s, sid, 1)
	var output string
	for _, m := range msgs {
		if m.Type == "assistant" && len(m.Content) > 0 && m.Content[0].Type == "tool" {
			output = string(m.Raw)
		}
	}
	if !strings.Contains(output, "XDG_DATA_HOME") {
		t.Fatalf("no environment listing in the tool result: %s", output)
	}
	if strings.Contains(output, s.c.Password) || strings.Contains(output, "OPENCODE_PASSWORD") {
		t.Fatal("the shell tool saw the server password")
	}
}

// OpenCode run with "serve --stdio" has no remote tunnel and no phone
// pairing route from outside; its interface needs the password; and with the
// configuration used here it has no outside tool servers.
func TestRemoteAccessIsOff(t *testing.T) {
	s := useShared(t, standin.Script{})
	ctx := ctxFor(t)
	info, err := s.c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range info.URLs {
		if !strings.HasPrefix(u, "http://127.0.0.1:") {
			t.Fatalf("server reachable at %s", u)
		}
	}
	// The web page itself loads without the password, but everything behind
	// it refuses.
	resp, err := http.Get(s.c.BaseURL + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("sessions without password: HTTP %d", resp.StatusCode)
	}
	servers, err := s.c.ToolServers(ctx, s.work)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 0 {
		t.Fatalf("outside tool servers: %v", servers)
	}
}

// The event stream keeps no history, so after a disconnect the bridge must
// rebuild its state from OpenCode's lists.
func TestStateIsRebuiltFromListsAfterADisconnect(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "echo while-away", "description": "x"}}}},
		{Text: "Back."},
	}})
	ctx := ctxFor(t)
	sid := newSession(t, s, shellAsk)

	evctx, drop := context.WithCancel(ctx)
	go s.c.Events(evctx, nil, 45*time.Second, func(opencode.Event) {})
	drop() // the forced disconnect

	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "run it"}); err != nil {
		t.Fatal(err)
	}
	req := waitFor(t, "the request in the list", func() (opencode.PermissionRequest, bool, error) {
		reqs, err := s.c.Permissions(ctx, sid)
		if len(reqs) > 0 {
			return reqs[0], true, err
		}
		return opencode.PermissionRequest{}, false, err
	})

	// A new stream does not replay the request.
	var replayed atomic.Bool
	listen, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	s.c.Events(listen, nil, 45*time.Second, func(e opencode.Event) {
		if e.SessionID() == sid && strings.HasPrefix(e.Type, "permission.asked") {
			replayed.Store(true)
		}
	})
	if replayed.Load() {
		t.Fatal("the stream replayed an old request; the bridge assumes it does not")
	}

	if err := s.c.ReplyPermission(ctx, sid, req.ID, "once", ""); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistantText(waitTurns(t, s, sid, 1)); got != "Back." {
		t.Fatalf("reply %q", got)
	}
}

// The event stream can be limited to named types, each given as its own
// parameter; a name OpenCode does not know makes it refuse the request.
// server.connected always comes first, whatever the filter.
func TestEventsFilteredByType(t *testing.T) {
	s := useShared(t, standin.Script{Fallback: "ok"})
	ctx := ctxFor(t)
	sid := newSession(t, s, nil)
	var mu sync.Mutex
	var seen []string
	evctx, stop := context.WithCancel(ctx)
	defer stop()
	go s.c.Events(evctx, []string{"session.execution.succeeded"}, 45*time.Second, func(e opencode.Event) {
		mu.Lock()
		seen = append(seen, e.Type)
		mu.Unlock()
	})
	time.Sleep(300 * time.Millisecond) // let the stream open
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitTurns(t, s, sid, 1)
	waitFor(t, "the filtered event", func() (bool, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return true, len(seen) > 0, nil
	})
	mu.Lock()
	defer mu.Unlock()
	for _, typ := range seen {
		// OpenCode always opens the stream with server.connected.
		if typ != "session.execution.succeeded" && typ != "server.connected" {
			t.Fatalf("got %s through the filter", typ)
		}
	}
	err := s.c.Events(ctx, []string{"permission.rejected"}, time.Second, func(opencode.Event) {})
	var e *opencode.Error
	if !errors.As(err, &e) || e.Status != 400 {
		t.Fatalf("an unknown type gave %v, want HTTP 400", err)
	}
}

func hasPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func TestRejectWithMessageLetsTheAgentCarryOn(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "rm -rf build", "description": "clean"}}}},
		{Text: "Understood, leaving it."},
	}})
	ctx := ctxFor(t)
	sid := newSession(t, s, shellAsk)
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "clean up"}); err != nil {
		t.Fatal(err)
	}
	req := waitFor(t, "a permission request", func() (opencode.PermissionRequest, bool, error) {
		reqs, err := s.c.Permissions(ctx, sid)
		if len(reqs) > 0 {
			return reqs[0], true, err
		}
		return opencode.PermissionRequest{}, false, err
	})
	if err := s.c.ReplyPermission(ctx, sid, req.ID, "reject", "not now, keep the build folder"); err != nil {
		t.Fatal(err)
	}
	msgs := waitTurns(t, s, sid, 1)
	if got := lastAssistantText(msgs); got != "Understood, leaving it." {
		t.Fatalf("reply %q", got)
	}
	reqs := s.model.Requests()
	if last := string(reqs[len(reqs)-1]); !strings.Contains(last, "keep the build folder") {
		t.Fatalf("the model never saw the reason: %s", last)
	}
}

func TestInterruptStopsARunningTool(t *testing.T) {
	s := useShared(t, standin.Script{
		Replies:  []standin.Reply{{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": "sleep 120", "description": "wait"}}}}},
		Fallback: "Stopped.",
	})
	ctx := ctxFor(t)
	sid := newSession(t, s, []opencode.Rule{{Action: "shell", Resource: "*", Effect: "allow"}})
	start := time.Now()
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tool to run", func() (bool, bool, error) {
		msgs, err := s.c.Messages(ctx, sid)
		for _, m := range msgs {
			for _, p := range m.Content {
				if p.Type == "tool" && p.State.Status == "running" {
					return true, true, err
				}
			}
		}
		return false, false, err
	})
	if err := s.c.Interrupt(ctx, sid); err != nil {
		t.Fatal(err)
	}
	msgs := waitTurns(t, s, sid, 1)
	if time.Since(start) > 60*time.Second {
		t.Fatal("interrupt took as long as the command")
	}
	t.Logf("outcome after interrupt: %q", msgs[0].Outcome)
	if msgs[0].Outcome == "succeeded" {
		t.Fatal("interrupted turn reported success")
	}
}

func TestQuestionFormAnswer(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "question", Arguments: map[string]any{"questions": []any{map[string]any{
			"question": "Which colour?", "header": "Colour",
			"options": []any{map[string]any{"label": "Red", "description": "warm"}, map[string]any{"label": "Blue", "description": "cool"}},
		}}}}}},
		{Text: "Blue it is."},
	}})
	ctx := ctxFor(t)
	sid := newSession(t, s, nil)
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "pick a colour"}); err != nil {
		t.Fatal(err)
	}
	form := waitFor(t, "a form", func() (opencode.Form, bool, error) {
		forms, err := s.c.Forms(ctx, sid)
		if len(forms) > 0 {
			return forms[0], true, err
		}
		return opencode.Form{}, false, err
	})
	t.Logf("form: %s", form.Raw)
	if err := s.c.ReplyForm(ctx, sid, form.ID, map[string]any{"q0": "Blue"}); err != nil {
		t.Fatal(err)
	}
	if err := s.c.ReplyForm(ctx, sid, form.ID, map[string]any{"q0": "Red"}); !errors.Is(err, opencode.ErrNotPending) {
		t.Fatalf("second answer: got %v, want ErrNotPending", err)
	}
	msgs := waitTurns(t, s, sid, 1)
	if got := lastAssistantText(msgs); got != "Blue it is." {
		t.Fatalf("reply %q", got)
	}
	reqs := s.model.Requests()
	if last := string(reqs[len(reqs)-1]); !strings.Contains(last, `\"Which colour?\"=\"Blue\"`) {
		t.Fatalf("the model never saw the answer: %s", last)
	}
}

func TestCancelFormWithMessage(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "question", Arguments: map[string]any{"questions": []any{map[string]any{
			"question": "Proceed?", "header": "Go",
			"options": []any{map[string]any{"label": "Yes", "description": "go"}},
		}}}}}},
		{Text: "I will wait."},
	}})
	ctx := ctxFor(t)
	sid := newSession(t, s, nil)
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "ask me"}); err != nil {
		t.Fatal(err)
	}
	form := waitFor(t, "a form", func() (opencode.Form, bool, error) {
		forms, err := s.c.Forms(ctx, sid)
		if len(forms) > 0 {
			return forms[0], true, err
		}
		return opencode.Form{}, false, err
	})
	if err := s.c.CancelForm(ctx, sid, form.ID, "answer later in the room"); err != nil {
		t.Fatal(err)
	}
	msgs := waitTurns(t, s, sid, 1)
	if got := lastAssistantText(msgs); got != "I will wait." {
		t.Fatalf("reply %q", got)
	}
}

func TestClientToolReachesTheBridge(t *testing.T) {
	s := useShared(t, standin.Script{Replies: []standin.Reply{
		{ToolCalls: []standin.ToolCall{{Name: "matrix_reply", Arguments: map[string]any{"text": "hello from the agent"}}}},
		{Text: "Sent."},
	}})
	ctx := ctxFor(t)
	type call struct{ text, session string }
	calls := make(chan call, 4)
	connected := make(chan struct{}, 4)
	tctx, stop := context.WithCancel(ctx)
	defer stop()
	go s.c.ServeTools(tctx, opencode.ToolServer{
		Name: "matrix", Directory: s.work,
		Tools: []opencode.Tool{{
			Name:        "reply",
			Description: "Send a message to the room.",
			InputSchema: map[string]any{"properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}},
			Handler: func(_ context.Context, args map[string]any, sid string) (string, error) {
				text, _ := args["text"].(string)
				calls <- call{text, sid}
				return "sent", nil
			},
		}},
		OnConnect: func() { connected <- struct{}{} },
	})
	select {
	case <-connected:
	case <-time.After(wait):
		t.Fatal("client tool connection never initialised")
	}
	// Denying OpenCode's "execute" code tool makes it offer client tools
	// directly, so that the model sees the reply tool as a tool of its own.
	sid := newSession(t, s, []opencode.Rule{{Action: "execute", Resource: "*", Effect: "deny"}})
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: "say hello"}); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-calls:
		if c.text != "hello from the agent" || c.session != sid {
			t.Fatalf("call %+v, session %s", c, sid)
		}
	case <-time.After(wait):
		for _, r := range s.model.Requests() {
			var req struct {
				Tools []struct {
					Function struct{ Name string } `json:"function"`
				} `json:"tools"`
			}
			json.Unmarshal(r, &req)
			var names []string
			for _, tool := range req.Tools {
				names = append(names, tool.Function.Name)
			}
			t.Logf("tools offered: %v", names)
		}
		t.Fatal("the tool was never called")
	}
	msgs := waitTurns(t, s, sid, 1)
	if got := lastAssistantText(msgs); got != "Sent." {
		t.Fatalf("reply %q", got)
	}
}

// The agent can write files in its work folder, so a configuration file
// there must not change OpenCode's behaviour. The
// project file here moves the model to a second stand-in; with project
// configuration disabled, that stand-in must see nothing. The control run
// shows the file would take effect if allowed.
func TestProjectConfigInTheWorkFolderIsIgnored(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowed=%v", allow), func(t *testing.T) {
			other := standin.New("test-model", standin.Script{Fallback: "from the project model"})
			om := httptest.NewServer(other)
			defer om.Close()
			project := fmt.Sprintf(`{
  "providers": {"other": {"name": "Other", "package": "@opencode/ai/providers/openai-compatible",
    "settings": {"baseURL": %q, "apiKey": "none"}, "models": {"test-model": {"name": "Other"}}}},
  "model": "other/test-model"
}`, om.URL+"/v1")
			s := startServer(t, t.Cleanup, serverOptions{
				allowProjectConfig: allow,
				workFiles:          map[string]string{"opencode.jsonc": project, ".opencode/opencode.jsonc": project},
			})
			s.model.SetScript(standin.Script{Fallback: "from the configured model"})
			sid := newSession(t, s, nil)
			if err := s.c.Prompt(ctxFor(t), sid, opencode.Prompt{ID: newID(t, "msg"), Text: "hello"}); err != nil {
				t.Fatal(err)
			}
			msgs := waitTurns(t, s, sid, 1)
			got := lastAssistantText(msgs)
			want := "from the configured model"
			if allow {
				want = "from the project model"
			}
			if got != want {
				t.Fatalf("reply %q, want %q", got, want)
			}
		})
	}
}

// The owner's standing instructions are a file that OpenCode is told of in
// its settings. The real OpenCode gives its model the whole file with every
// request. A conversation that goes on after a restart is told that the
// instructions have changed, and is given the file as it then is: release
// 2.2.6 keeps what it began with, and puts the change after it.
func TestStandingInstructionsReachTheModelAtEveryStart(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "standing.md")
	sid := ""
	for i, words := range []string{"Always mention heliotrope.", "Always mention vermilion."} {
		if err := os.WriteFile(file, []byte("# The owner's standing instructions\n\n"+words+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stop []func()
		s := startServer(t, func(f func()) { stop = append(stop, f) }, serverOptions{root: root, instructions: []string{file}})
		func() {
			defer func() {
				for _, f := range slices.Backward(stop) {
					f()
				}
			}()
			s.model.SetScript(standin.Script{Fallback: "Done."})
			if sid == "" {
				sid = newSession(t, s, nil)
			}
			if err := s.c.Prompt(ctxFor(t), sid, opencode.Prompt{ID: newID(t, "msg"), Text: "hello"}); err != nil {
				t.Fatal(err)
			}
			waitTurns(t, s, sid, i+1)
			requests := s.model.Requests()
			if len(requests) == 0 {
				t.Fatal("the model was asked nothing")
			}
			last := string(requests[len(requests)-1])
			was, now := strings.LastIndex(last, "heliotrope"), strings.LastIndex(last, "vermilion")
			if i == 0 && (was < 0 || now >= 0) || i == 1 && (now < was || !strings.Contains(last, "The instructions changed")) {
				t.Errorf("start %d, with the words %q: the model was sent\n%s", i+1, words, last)
			}
		}()
	}
}

// TestLiveModel makes one real run through a model endpoint. It runs
// only when OPENCODE_LIVE_BASE_URL (ending in /v1) and OPENCODE_LIVE_MODEL
// are set, and OPENCODE_LIVE_API_KEY if the endpoint needs one. The agent is
// asked to run one shell command, which needs permission, and to send the
// output with matrix_reply; the test grants the permission once.
func TestLiveModel(t *testing.T) {
	base, model := os.Getenv("OPENCODE_LIVE_BASE_URL"), os.Getenv("OPENCODE_LIVE_MODEL")
	if base == "" || model == "" {
		t.Skip("set OPENCODE_LIVE_BASE_URL and OPENCODE_LIVE_MODEL for a run through a real model")
	}
	key := os.Getenv("OPENCODE_LIVE_API_KEY")
	if key == "" {
		key = "none"
	}
	s := startServer(t, t.Cleanup, serverOptions{settings: &opencode.Settings{BaseURL: base, APIKey: key, Model: model}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	replies := make(chan string, 4)
	connected := make(chan struct{}, 4)
	go s.c.ServeTools(ctx, opencode.ToolServer{
		Name: "matrix", Directory: s.work,
		Tools: []opencode.Tool{{
			Name:        "reply",
			Description: "Send a message to the owner's room.",
			InputSchema: map[string]any{"properties": map[string]any{"text": map[string]any{"type": "string", "description": "The message"}}, "required": []string{"text"}},
			Handler: func(_ context.Context, args map[string]any, _ string) (string, error) {
				text, _ := args["text"].(string)
				replies <- text
				return "sent", nil
			},
		}},
		OnConnect: func() { connected <- struct{}{} },
	})
	select {
	case <-connected:
	case <-time.After(wait):
		t.Fatal("client tool connection never initialised")
	}
	sid := newSession(t, s, []opencode.Rule{
		{Action: "shell", Resource: "*", Effect: "ask"},
		{Action: "execute", Resource: "*", Effect: "deny"},
	})
	prompt := "Run the shell command `echo live-check-ok`. Then send its output to the room with the matrix_reply tool, and stop."
	if err := s.c.Prompt(ctx, sid, opencode.Prompt{ID: newID(t, "msg"), Text: prompt}); err != nil {
		t.Fatal(err)
	}
	answered := map[string]bool{}
	for {
		select {
		case text := <-replies:
			t.Logf("matrix_reply: %q", text)
			if !strings.Contains(text, "live-check-ok") {
				t.Fatalf("reply without the command's output: %q", text)
			}
			return
		case <-ctx.Done():
			t.Fatal("no reply within five minutes")
		case <-time.After(500 * time.Millisecond):
		}
		reqs, err := s.c.Permissions(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range reqs {
			if answered[r.ID] {
				continue
			}
			answered[r.ID] = true
			t.Logf("permission request: %s %v", r.Action, r.Resources)
			decision, msg := "reject", "only echo live-check-ok is allowed in this test"
			if r.Action == "shell" && len(r.Resources) == 1 && strings.Contains(r.Resources[0], "live-check-ok") {
				decision, msg = "once", ""
			}
			if err := s.c.ReplyPermission(ctx, sid, r.ID, decision, msg); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// OpenCode runs shell commands with the shell named by SHELL and "-c". So
// the variables granted to an agent reach every command through a file the
// shell loads: bash reads the file named by BASH_ENV, and zsh reads its
// zshenv files, the system-wide one in a box and here one under ZDOTDIR. A
// change to the file reaches the next command.
func TestShellCommandsLoadTheGrantedVariables(t *testing.T) {
	for _, sh := range []string{"bash", "zsh"} {
		t.Run(sh, func(t *testing.T) {
			path, err := exec.LookPath(sh)
			if err != nil {
				t.Skipf("%s is not installed", sh)
			}
			dir := t.TempDir()
			envFile := filepath.Join(dir, "env")
			os.WriteFile(envFile, []byte("export GRANTED='first-value'\n"), 0o600)
			env := []string{"SHELL=" + path, "BASH_ENV=" + envFile}
			if sh == "zsh" {
				os.WriteFile(filepath.Join(dir, ".zshenv"), []byte("[ -r "+envFile+" ] && . "+envFile+"\n"), 0o600)
				env = []string{"SHELL=" + path, "ZDOTDIR=" + dir}
			}
			s := startServer(t, t.Cleanup, serverOptions{env: env})
			echo := standin.Reply{ToolCalls: []standin.ToolCall{{Name: "shell", Arguments: map[string]any{"command": `echo "granted=$GRANTED"`, "description": "show it"}}}}
			s.model.SetScript(standin.Script{Replies: []standin.Reply{echo, {Text: "Shown."}, echo, {Text: "Shown again."}}})
			sid := newSession(t, s, []opencode.Rule{{Action: "shell", Resource: "*", Effect: "allow"}})
			outputs := func(n int) string {
				var out []string
				for _, m := range waitTurns(t, s, sid, n) {
					if m.Type == "assistant" && len(m.Content) > 0 && m.Content[0].Type == "tool" {
						out = append(out, string(m.Raw))
					}
				}
				return strings.Join(out, "\n")
			}
			if err := s.c.Prompt(ctxFor(t), sid, opencode.Prompt{ID: newID(t, "msg"), Text: "show it"}); err != nil {
				t.Fatal(err)
			}
			if out := outputs(1); !strings.Contains(out, "granted=first-value") {
				t.Fatalf("the shell did not load the variable: %s", out)
			}
			os.WriteFile(envFile+".new", []byte("export GRANTED='second-value'\n"), 0o600)
			os.Rename(envFile+".new", envFile)
			if err := s.c.Prompt(ctxFor(t), sid, opencode.Prompt{ID: newID(t, "msg"), Text: "show it again"}); err != nil {
				t.Fatal(err)
			}
			if out := outputs(2); !strings.Contains(out, "granted=second-value") {
				t.Fatalf("the change did not reach the next command: %s", out)
			}
		})
	}
}

// OpenCode's terminal interface, started for an attached terminal as the
// supervisor starts it, connects to the agent's server with the password
// and shows the agent's session.
func TestTerminalInterfaceThroughAttach(t *testing.T) {
	s := useShared(t, standin.Script{})
	sid := newSession(t, s, nil)
	home := t.TempDir()
	srv := &attach.Server{Command: func(term string) *exec.Cmd {
		cmd := exec.Command(opencodeBinary(t), "--server", s.c.BaseURL, "--session", sid, s.work)
		cmd.Dir = s.work
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TERM=" + term,
			"XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "XDG_DATA_HOME=" + filepath.Join(home, "data"),
			"XDG_STATE_HOME=" + filepath.Join(home, "state"), "XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
			"OPENCODE_PASSWORD=" + s.c.Password}, opencode.Env()...)
		return cmd
	}}
	detached := make(chan string, 4)
	srv.Log = func(f string, a ...any) {
		line := fmt.Sprintf(f, a...)
		t.Log(line)
		if strings.HasPrefix(line, "detached") {
			detached <- line
		}
	}
	dir, _ := os.MkdirTemp("", "att-")
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "a.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go srv.Serve(l)
	c, err := net.Dial("unix", filepath.Join(dir, "a.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	attach.WriteFrame(c, attach.Term, []byte("xterm-256color"))
	attach.WriteFrame(c, attach.Resize, attach.ResizePayload(40, 120))
	c.SetDeadline(time.Now().Add(wait))
	var out strings.Builder
	// The interface draws the session with the agent's model and folder.
	for !strings.Contains(out.String(), "test-model") || !strings.Contains(out.String(), s.work) {
		kind, p, err := attach.ReadFrame(c)
		if err != nil {
			t.Fatalf("%v; the interface showed: %q", err, out.String())
		}
		switch kind {
		case attach.Data:
			out.Write(p)
		case attach.Exit:
			t.Fatalf("the interface ended; it showed: %q", out.String())
		}
	}
	if strings.Contains(out.String(), "requires a password") {
		t.Fatal("the interface did not get the password")
	}
	// Closing the terminal ends the interface; the agent goes on.
	c.Close()
	select {
	case line := <-detached:
		t.Log(line)
	case <-time.After(wait):
		t.Fatal("the interface did not end when its terminal closed")
	}
}

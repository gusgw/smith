package bridge

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smith/internal/opencode"
	"smith/internal/rootd"
	"smith/test/standin"
)

// openCodeBin is the pinned OpenCode program, or the test is skipped.
func openCodeBin(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("OPENCODE_BIN"); bin != "" {
		return bin
	}
	out, err := exec.Command("../../scripts/fetch-opencode.sh").Output()
	if err != nil {
		t.Skipf("no OpenCode program; set OPENCODE_BIN (%v)", err)
	}
	return strings.TrimSpace(string(out))
}

// A changed model reaches the conversation (issue #174). A session follows
// the settings' model until a model is chosen for it, as the terminal's
// picker does; it then keeps that one whatever the settings say. So the
// bridge switches its session to the agent's model each time it starts.
func TestAChangedModelReachesTheConversation(t *testing.T) {
	bin := openCodeBin(t)
	model := standin.New("model-a", standin.Script{Fallback: "Done."})
	ms := httptest.NewServer(model)
	t.Cleanup(ms.Close)
	root := t.TempDir()
	// ask runs OpenCode with settings naming one model, starts the bridge's
	// side with another (empty: none), and returns the models that one
	// message's turn asked for.
	type turn struct {
		models  []string
		outcome string
	}
	ask := func(settingsModel, bridgeModel, chosen, text string) turn {
		t.Helper()
		settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: settingsModel}.JSON()
		url, pw, stop := runOpenCode(t, bin, root, settings)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		agent := &OpenCode{C: opencode.New(url, pw), SessionID: "ses_modeltest", Directory: filepath.Join(root, "work"), Model: bridgeModel}
		if err := agent.Start(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if chosen != "" {
			if err := agent.C.SwitchModel(ctx, agent.SessionID, opencode.ProviderID, chosen); err != nil {
				t.Fatal(err)
			}
		}
		before := len(model.Requests())
		if err := agent.Prompt(ctx, "$"+text, text, false); err != nil {
			t.Fatal(err)
		}
		// The turn has ended when the newest message marks the session
		// idle and our message comes before it.
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
			msgs, err := agent.C.Messages(ctx, agent.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			ended := false
			for i, m := range msgs {
				if m.Type == "user" && strings.Contains(string(m.Raw), text) {
					ended = i > 0 && msgs[0].Type == "idle"
					break
				}
			}
			if ended {
				var models []string
				for _, r := range model.Requests()[before:] {
					var m struct {
						Model string `json:"model"`
					}
					json.Unmarshal(r, &m)
					models = append(models, m.Model)
				}
				return turn{models, msgs[0].Outcome}
			}
			if time.Now().After(deadline) {
				t.Fatalf("the turn for %q did not end", text)
			}
		}
	}
	all := func(models []string, want string) bool {
		for _, m := range models {
			if m != want {
				return false
			}
		}
		return len(models) > 0
	}
	// The owner chooses model-a at the terminal.
	if got := ask("model-a", "", "model-a", "first"); !all(got.models, "model-a") {
		t.Fatalf("first turn: %+v", got)
	}
	// The agent's model is changed and the agent restarted, so the settings
	// name only model-b. Without the switch the conversation keeps model-a,
	// which the settings no longer offer, and no turn can run: the fault
	// Angus met.
	if got := ask("model-b", "", "", "second"); len(got.models) != 0 {
		t.Fatalf("OpenCode no longer keeps a chosen model, so this test no longer shows the fault: %+v", got)
	} else {
		t.Logf("without the switch the turn ended %q and asked no model", got.outcome)
	}
	if got := ask("model-b", "model-b", "", "third"); !all(got.models, "model-b") {
		t.Fatalf("after the switch: %+v", got)
	}
}

// A pin reaches every request for the model, in each service's own form,
// when real OpenCode runs with the settings the root service writes
// (issue #197).
func TestAPinReachesEveryRequest(t *testing.T) {
	bin := openCodeBin(t)
	for _, pin := range []rootd.Pin{
		{Service: rootd.OpenRouter, Hosts: []string{"coreweave"}, Precision: "int4"},
		{Service: rootd.Vercel, Hosts: []string{"novita", "deepinfra"}},
	} {
		model := standin.New("m", standin.Script{Fallback: "Done."})
		ms := httptest.NewServer(model)
		root := t.TempDir()
		settings, _ := opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "m", Body: pin.Body()}.JSON()
		url, pw, stop := runOpenCode(t, bin, root, settings)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		agent := &OpenCode{C: opencode.New(url, pw), SessionID: "ses_pintest", Directory: filepath.Join(root, "work"), Model: "m"}
		if err := agent.Start(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if err := agent.Prompt(ctx, "$pin", "hello", false); err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(pin.Body())
		var reqs []json.RawMessage
		for deadline := time.Now().Add(time.Minute); len(reqs) < 2; time.Sleep(200 * time.Millisecond) {
			if reqs = model.Requests(); time.Now().After(deadline) {
				t.Fatalf("%s: only %d requests", pin, len(reqs))
			}
		}
		for i, r := range reqs {
			var body map[string]json.RawMessage
			json.Unmarshal(r, &body)
			for key := range pin.Body() {
				got, _ := json.Marshal(map[string]json.RawMessage{key: body[key]})
				if string(got) != string(want) {
					t.Errorf("%s: request %d carries %s, want %s", pin, i, got, want)
				}
			}
		}
		cancel()
		stop()
		ms.Close()
	}
}

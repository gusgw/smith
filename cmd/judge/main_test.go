package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smith/internal/judge"
	"smith/internal/judgeproto"
	"smith/test/standin"
)

// started runs the program with settings for a stand-in model, answering
// the user id given, and returns its socket and its folder.
func started(t *testing.T, bridge int) (sock, dir string) {
	t.Helper()
	model := httptest.NewServer(standin.New("standin", standin.Script{Untooled: `{"verdict":"allow","reason":"routine","message":0}`}))
	t.Cleanup(model.Close)
	short, err := os.MkdirTemp("", "jd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	sock, dir = filepath.Join(short, "judge.sock"), t.TempDir()
	key := filepath.Join(dir, "key")
	os.WriteFile(key, []byte("made-up-judge-key\n"), 0o600)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(model.URL, "http://"))
	for k, v := range map[string]string{"JUDGE_AGENT": "alice", "JUDGE_STATE_DIR": dir, "JUDGE_SOCKET": sock, "JUDGE_BRIDGE_UID": fmt.Sprint(bridge),
		"JUDGE_SESSION": "one", "JUDGE_ENDPOINT": "http://model.invalid:" + port + "/v1", "JUDGE_API": "", "JUDGE_MODEL": "standin",
		"JUDGE_KEY_FILE": key, "JUDGE_ADDRESSES": host, "JUDGE_BUDGET": "", "JUDGE_DEADLINE": "5"} {
		t.Setenv(k, v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the program ended with %v", err)
		}
	})
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(sock); err == nil {
			return sock, dir
		}
	}
	t.Fatal("the program did not begin to listen")
	return "", ""
}

// The program, given its settings as the root service gives them, listens
// for the bridge, asks the model at the address it was given for the
// endpoint, and writes what it would have decided into its own folder. It
// answers the bridge's account and no other.
func TestTheProgramRecordsWhatItWouldHaveDecided(t *testing.T) {
	sock, dir := started(t, os.Getuid())
	ctx := context.Background()
	call := &judgeproto.Call{Action: "shell", Command: "go test ./...", Home: "/home/o/work"}
	a, err := judgeproto.Exchange(ctx, sock, judgeproto.Message{Op: judgeproto.Consider, ID: "per1", Code: "KD", Call: call})
	if err != nil || !a.OK || a.Rest != "" {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := judgeproto.Exchange(ctx, sock, judgeproto.Message{Op: judgeproto.Answered, ID: "per1", Code: "KD", Outcome: judgeproto.Refused}); err != nil {
		t.Fatal(err)
	}
	lines, err := judge.ReadRecord(filepath.Join(dir, judge.RecordFile))
	if err != nil || len(lines) != 2 || lines[0].Verdict != judge.Allow || lines[0].Tokens != 2 || lines[1].Outcome != judgeproto.Refused {
		t.Fatalf("the record: %+v %v", lines, err)
	}
	if c := judge.Compare(lines); c.WouldAllow != 1 || len(c.Those) != 1 || c.Those[0].Code != "KD" {
		t.Errorf("the comparison: %+v", c)
	}
}

// Told which account is the bridge's, the program answers that account
// alone: any other is told so, and nothing is judged or recorded for it.
func TestTheProgramAnswersOnlyTheBridgesAccount(t *testing.T) {
	sock, dir := started(t, os.Getuid()+1)
	_, err := judgeproto.Exchange(context.Background(), sock, judgeproto.Message{Op: judgeproto.Consider, ID: "per1", Code: "KD",
		Call: &judgeproto.Call{Action: "shell", Command: "make"}})
	if err == nil || !strings.Contains(err.Error(), "only the agent's bridge is answered") {
		t.Fatalf("another account was answered: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, judge.RecordFile)); err == nil {
		t.Error("something was recorded for another account")
	}
}

// A setting that is missing or wrong ends the program with the status on
// which it is not started again, and says which setting it is.
func TestABadSettingIsSaid(t *testing.T) {
	for _, k := range []string{"JUDGE_STATE_DIR", "JUDGE_SOCKET", "JUDGE_ENDPOINT", "JUDGE_MODEL", "JUDGE_API", "JUDGE_ADDRESSES", "JUDGE_BRIDGE_UID"} {
		t.Setenv(k, "")
	}
	var bad *badSetting
	if err := run(context.Background()); !errors.As(err, &bad) || !strings.Contains(err.Error(), "JUDGE_STATE_DIR is not set") {
		t.Fatalf("with nothing set: %v", err)
	}
	dir := t.TempDir()
	t.Setenv("JUDGE_STATE_DIR", dir)
	t.Setenv("JUDGE_SOCKET", filepath.Join(dir, "s"))
	t.Setenv("JUDGE_MODEL", "m")
	for setting, c := range map[string]struct{ value, want string }{
		"JUDGE_ENDPOINT":   {"models.example.org", "is not an http or https address"},
		"JUDGE_API":        {"gemini", "is neither openai nor anthropic"},
		"JUDGE_ADDRESSES":  {"models.example.org", "is not an address"},
		"JUDGE_BRIDGE_UID": {"root", "is not a user id"},
	} {
		t.Setenv("JUDGE_ENDPOINT", "https://models.example.org/v1")
		t.Setenv(setting, c.value)
		if err := run(context.Background()); !errors.As(err, &bad) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s=%s: %v", setting, c.value, err)
		}
		t.Setenv(setting, "")
	}
}

// Asked for a host's addresses, the program prints them one to a line.
func TestTheAddressesOfAHost(t *testing.T) {
	var out bytes.Buffer
	if err := addresses(&out, "localhost"); err != nil {
		t.Skipf("this machine cannot look up its own name: %v", err)
	}
	for _, l := range strings.Fields(out.String()) {
		if net.ParseIP(l) == nil {
			t.Errorf("%q is not an address", l)
		}
	}
	if !strings.Contains(out.String(), "127.0.0.1") && !strings.Contains(out.String(), "::1") {
		t.Errorf("the addresses of this machine: %q", out.String())
	}
	if err := addresses(&out, "no-such-host.invalid"); err == nil {
		t.Error("a host that is not there has addresses")
	}
}

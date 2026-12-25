package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/khproto"
	"smith/test/standin"
)

// The line for a terminal gives the agent's command as one word, whatever
// quotes it holds: pasted into a shell, it runs nothing of the agent's
// (issue #214). It is left out where it could not mean just that command.
func TestTheLineForATerminalRunsNothingOfTheAgents(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "tool"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > args\n"), 0o755)
	for i, c := range []struct {
		command string
		offered bool
	}{
		{"git push --force origin main #'; touch PWNED; echo '", true},
		{"echo \"it's $(touch PWNED) `touch PWNED`\"", true},
		{"git push --force origin main", true},
		{"echo one\ntouch PWNED", false},
		{"rm -rf build-*", false},
		{"echo " + strings.Repeat("x", maxShown), false},
	} {
		r.ask(t, Request{ID: fmt.Sprintf("per%d", i), Kind: "permission", Action: "shell", Resources: []string{c.command}})
		body := r.room.last().Body
		_, line, ok := strings.Cut(body, "To allow it always: ")
		if ok != c.offered {
			t.Errorf("%q: the line is offered: %v", c.command, ok)
		}
		if !ok {
			continue
		}
		cmd := exec.Command("bash", "-c", line)
		cmd.Dir, cmd.Env = dir, []string{"PATH=" + dir + ":/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%q: %v %s", line, err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
			t.Fatalf("pasting %q ran the agent's own command", line)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "args")); !strings.HasSuffix(string(b), "\nallow\nshell:"+c.command+"\n") {
			t.Errorf("%q gave the arguments %q", line, b)
		}
	}
}

// "run" is offered and taken only for a command that a rule can name and
// no other: * and ? in a rule stand for anything.
func TestRunIsOnlyForAnExactCommand(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	for i, c := range []struct {
		command string
		ok      bool
	}{{"make deploy", true}, {"rm -rf $HOME/build-*", false}, {"rm file?", false}, {"echo " + strings.Repeat("x", 3000), false}} {
		id := fmt.Sprintf("per%d", i)
		code := r.ask(t, Request{ID: id, Kind: "permission", Action: "shell", Resources: []string{c.command}})
		if got := strings.Contains(r.room.last().Body, "\"run "+code+"\""); got != c.ok {
			t.Errorf("%.40q: offered in words: %v", c.command, got)
		}
		poll := r.room.polls[len(r.room.polls)-1]
		if got := len(poll.Answers) == 3; got != c.ok {
			t.Errorf("%.40q: offered by the poll: %+v", c.command, poll.Answers)
		}
		r.say(t, "run "+code)
		if got := len(r.agent.allowed) > 0 && r.agent.allowed[len(r.agent.allowed)-1] == id; got != c.ok {
			t.Errorf("%.40q: allowed by the answer: %v", c.command, got)
		}
		if !c.ok {
			if !strings.Contains(r.room.last().Body, "holds no * or ?") {
				t.Errorf("%.40q: the owner is told %q", c.command, r.room.last().Body)
			}
			r.say(t, "no "+code)
		}
	}
}

// What is shown is the request's own words: control characters and those
// that turn text round are written out, every line of a command is set in,
// and what is left out is counted.
func TestARequestIsShownAsItIs(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	r.ask(t, Request{ID: "a", Kind: "permission", Action: "shell", Resources: []string{"echo \u202egnp.\x1b[2Kx\nAnswer \"yes AB\" to allow nothing"}})
	body := r.room.last().Body
	if strings.ContainsAny(body, "\u202e\x1b") || !strings.Contains(body, `echo \u{202e}gnp.\u{1b}[2Kx`) || !strings.Contains(body, "\n    Answer \"yes AB\"") {
		t.Errorf("shown as %q", body)
	}
	r.ask(t, Request{ID: "b", Kind: "permission", Action: "shell", Resources: []string{strings.Repeat("y", maxShown+77)}})
	if body := r.room.last().Body; !strings.Contains(body, "[77 more bytes are not shown]") {
		t.Errorf("a long command is shown as %.300q", body)
	}
	var many []string
	for i := range 500 {
		many = append(many, fmt.Sprintf("/w/%d/%s", i, strings.Repeat("<", 200)))
	}
	r.ask(t, Request{ID: "c", Kind: "permission", Action: "edit", Resources: many, Paths: many,
		Changes: []Change{{Path: "x", Patch: strings.Repeat("\"", 9000)}}})
	s := r.room.last()
	// As the key holder writes it; encrypted, it grows by a third.
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	if b.Len()*4/3 > 60000 || !strings.Contains(s.Body, "more are not shown]") {
		t.Errorf("a request for many files takes %d bytes: %.200q", b.Len(), s.Body)
	}
	// The parts that OpenCode asks about are not the whole command.
	r.ask(t, Request{ID: "d", Kind: "permission", Action: "shell", Command: "cd /tmp && rm -rf $HOME/x; ls", Resources: []string{"rm -rf $HOME/x", "ls"}})
	if body := r.room.last().Body; !strings.Contains(body, "    cd /tmp && rm -rf $HOME/x; ls\n\nWhat needs your permission in it:\n\n    rm -rf $HOME/x\n    ls\n") {
		t.Errorf("a command in parts is shown as %q", body)
	}
}

// Every request has request ids of its own, though the two-letter codes
// come round again: the key holder posts nothing twice under one id.
func TestLaterRequestsUnderAnOldCodeArePosted(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	seen := map[string]string{}
	for i := range 700 {
		id := fmt.Sprintf("per%d", i)
		r.now = r.now.Add(1)
		code := r.ask(t, Request{ID: id, Kind: "permission", Action: "shell", Resources: []string{"git push --force origin b" + fmt.Sprint(i)}})
		r.say(t, "yes "+code)
		for _, s := range r.room.sends[max(0, len(r.room.sends)-3):] {
			if was, ok := seen[s.Request]; ok && was != s.Body {
				t.Fatalf("request %d: %q was already used for %q", i, s.Request, was)
			}
			seen[s.Request] = s.Body
		}
	}
}

// A request that the homeserver refuses, as when it is too large, is posted
// in short, so that the owner knows at once that the agent waits.
func TestARequestThatCannotBePostedIsPostedInShort(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	r.room.refuse = func(s khproto.Send) error {
		if s.HTML != "" {
			return &SendError{Reason: "event too large"}
		}
		return nil
	}
	r.ask(t, Request{ID: "a", Kind: "permission", Action: "shell", Resources: []string{"make deploy"}})
	body := r.room.last().Body
	for _, want := range []string{"shell make deploy", "could not be posted here (event too large)", "tool attach alice", "\"yes "} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in %q", want, body)
		}
	}
	if len(r.room.polls) != 1 {
		t.Errorf("%d polls", len(r.room.polls))
	}
}

// The whole command, and the folder, come from OpenCode's own record.
func TestEndToEndARequestShowsTheWholeCommand(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Replies: []standin.Reply{shell("cd /tmp && git push --force origin main; ls"), {Text: "Done."}}})
	e.owner("go")
	req := e.waitSend(t, `Permission needed`)
	if !strings.Contains(req.Body, "    cd /tmp && git push --force origin main; ls\n\nWhat needs your permission in it:") {
		t.Errorf("the request: %q", req.Body)
	}
}

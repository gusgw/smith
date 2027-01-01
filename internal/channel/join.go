package channel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"smith/internal/name"
)

// What Claude Code starts inside the box: the channel's program, once for
// each session, and a hook's for each thing that happens.

func join(socket string, j joining) (*peer, error) {
	c, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		return nil, err
	}
	p := &peer{c: c}
	if err := p.send(j); err != nil {
		c.Close()
		return nil, err
	}
	return p, nil
}

// Serve is the channel's program: it speaks with Claude Code on in and out,
// and passes on what either side says through the hub at socket.
func Serve(socket, token, version string, in io.Reader, out io.Writer) error {
	hub, err := join(socket, joining{Token: token})
	if err != nil {
		return fmt.Errorf("the way to the bridge is not open: %w", err)
	}
	defer hub.c.Close()
	var mu sync.Mutex
	waiting := map[string]chan Down{}
	s := &Server{Name: name.Name, Version: version, Instructions: Instructions, Tools: Tools(),
		Ready: func() { hub.send(Up{Kind: Opened}) },
		Call: func(tool string, arguments json.RawMessage) (string, error) {
			id, done := random(12), make(chan Down, 1)
			mu.Lock()
			waiting[id] = done
			mu.Unlock()
			if err := hub.send(Up{Kind: Called, Call: &Call{ID: id, Tool: tool, Arguments: arguments}}); err != nil {
				return "", err
			}
			d := <-done
			if d.Failed {
				return "", errors.New(d.Text)
			}
			return d.Text, nil
		}}
	go func() {
		sc := lines(hub.c)
		for sc.Scan() {
			var d Down
			if json.Unmarshal(sc.Bytes(), &d) != nil {
				continue
			}
			switch d.Kind {
			case Message:
				s.Message(d.Content, d.Meta)
			case Result:
				mu.Lock()
				done := waiting[d.Call]
				delete(waiting, d.Call)
				mu.Unlock()
				if done != nil {
					done <- d
				}
			}
		}
	}()
	return s.Serve(in, out)
}

// Asking is the event of the hook that may answer: Claude Code asks for
// leave to use a tool, or asks its user a question.
const Asking = "PermissionRequest"

// Tell is a hook's program: it passes the hub what Claude Code says on in.
// For one that asks, it waits for the decision, and writes it to out.
func Tell(socket, token string, in io.Reader, out io.Writer) error {
	var r Report
	if err := json.NewDecoder(in).Decode(&r); err != nil {
		return fmt.Errorf("reading what happened: %w", err)
	}
	first, _, _ := strings.Cut(r.Prompt, "\n")
	if r.Prompt = ""; strings.HasPrefix(first, "<") {
		r.Prompt = cut(first, 2000)
	}
	if r.Event == "PostToolUse" || r.Event == "PostToolUseFailure" {
		r.Input = nil
	}
	hub, err := join(socket, joining{Token: token, Hook: &r})
	if err != nil {
		return err
	}
	defer hub.c.Close()
	sc := lines(hub.c)
	if r.Event == Asking {
		var d Decision
		if !sc.Scan() || json.Unmarshal(sc.Bytes(), &d) != nil {
			return nil // it is answered at the terminal
		}
		b, err := line(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": Asking, "decision": d}})
		if err == nil {
			_, err = out.Write(b)
		}
		return err
	}
	// Claude Code goes on once the hub has it, so that what happens next
	// is told after it.
	hub.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if !sc.Scan() {
		return errors.New("the box's first program took no notice")
	}
	return nil
}

func cut(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return s
}

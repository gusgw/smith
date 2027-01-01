package channel

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Hub joins Claude Code to the bridge: on the one side the channel's program
// and the hooks, which come and go with Claude Code; on the other the
// bridge, which may be restarted by itself. Nothing that Claude Code reports
// is lost while the bridge is away, and nothing is told twice as new.
type Hub struct {
	// Token is what whoever joins from inside must show.
	Token string
	// Interrupt stops the turn that runs in Claude Code.
	Interrupt func() error
	Log       func(format string, args ...any)

	mu      sync.Mutex
	run     string
	n       int64
	waiting []Up             // told, or to be told, and not seen yet
	calls   map[string]Up    // tools that wait for their result
	asking  map[string]*peer // hooks that wait for a decision
	open    int64            // the report that Claude Code listens; 0 if it does not
	bridge  *peer
	inside  *peer
}

// NewHub returns a hub.
func NewHub(token string, interrupt func() error, log func(string, ...any)) *Hub {
	return &Hub{Token: token, Interrupt: interrupt, Log: log, run: random(8), calls: map[string]Up{}, asking: map[string]*peer{}}
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// most is how many reports are kept for a bridge that is away. Past it the
// oldest go: the newest say how things stand.
const most = 4096

// largest is the longest line that is read: a hook is given a file's whole
// content when one is written.
const largest = 32 << 20

// writeWait is how long a party may take to read what it is sent.
const writeWait = 20 * time.Second

type peer struct {
	c  net.Conn
	mu sync.Mutex
}

// line is v on one line, with the characters < > & as they are: what Claude
// Code says of a request is compared with what it says of it elsewhere.
func line(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(v)
	return b.Bytes(), err
}

func (p *peer) send(v any) error {
	b, err := line(v)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.c.SetWriteDeadline(time.Now().Add(writeWait))
	_, err = p.c.Write(b)
	return err
}

func lines(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), largest)
	return sc
}

// ServeInside takes the channel's program and the hooks.
func (h *Hub) ServeInside(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			if err := h.join(c); err != nil {
				h.Log("a connection to the channel: %v", err)
			}
		}()
	}
}

// ServeBridge takes the bridge. allowed says whether a connection is the
// bridge's.
func (h *Hub) ServeBridge(l net.Listener, allowed func(net.Conn) error) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			if err := allowed(c); err != nil {
				h.Log("refused a connection to the channel: %v", err)
				return
			}
			h.serveBridge(c)
		}()
	}
}

// join serves one that joins from inside: a hook, which leaves its one
// report, or the channel.
func (h *Hub) join(c net.Conn) error {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	sc := lines(c)
	if !sc.Scan() {
		return fmt.Errorf("it said nothing: %v", sc.Err())
	}
	var j joining
	if json.Unmarshal(sc.Bytes(), &j) != nil || subtle.ConstantTimeCompare([]byte(j.Token), []byte(h.Token)) != 1 {
		return errors.New("refused: it does not know the token, as a command of the agent's would not")
	}
	c.SetReadDeadline(time.Time{})
	p := &peer{c: c}
	if j.Hook != nil && j.Hook.Event == Asking {
		h.ask(p, sc, *j.Hook)
		return nil
	}
	if j.Hook != nil {
		h.report(Up{Kind: Hook, Hook: j.Hook})
		return p.send(struct{}{})
	}
	// Claude Code starts the program again with each session. The newest is
	// the one it listens to.
	h.mu.Lock()
	if h.inside != nil {
		h.inside.c.Close()
	}
	h.inside, h.open = p, 0
	h.mu.Unlock()
	for sc.Scan() {
		var u Up
		if json.Unmarshal(sc.Bytes(), &u) != nil {
			continue
		}
		switch {
		case u.Kind == Opened:
			n := h.report(Up{Kind: Opened})
			h.mu.Lock()
			if h.inside == p {
				h.open = n
			}
			h.mu.Unlock()
		case u.Kind == Called && u.Call != nil:
			h.call(*u.Call)
		}
	}
	h.mu.Lock()
	last, opened := h.inside == p, h.open
	if last {
		h.inside, h.open = nil, 0
	}
	h.mu.Unlock()
	if last && opened != 0 {
		h.report(Up{Kind: Closed})
	}
	return nil
}

// ask passes on what Claude Code asks, and keeps the hook that asks until
// the decision. Claude Code asks at its terminal at the same time, and ends
// the hook when it is answered there.
func (h *Hub) ask(p *peer, sc *bufio.Scanner, r Report) {
	id := random(8)
	h.mu.Lock()
	h.asking[id] = p
	h.mu.Unlock()
	h.report(Up{Kind: Asked, Hook: &r, Request: id})
	for sc.Scan() {
	}
	h.mu.Lock()
	_, waited := h.asking[id]
	delete(h.asking, id)
	h.mu.Unlock()
	if waited {
		h.report(Up{Kind: Gone, Request: id})
	}
}

// report tells the bridge something, now or when it connects, and returns
// the report's number.
func (h *Hub) report(u Up) int64 {
	h.mu.Lock()
	h.n++
	u.Run, u.N = h.run, h.n
	h.waiting = append(h.waiting, u)
	if len(h.waiting) > most {
		h.waiting = h.waiting[len(h.waiting)-most:]
	}
	b := h.bridge
	h.mu.Unlock()
	if b != nil {
		b.send(u) // told again at the next connection if it fails
	}
	return u.N
}

// call passes a tool's use on. It is kept until its result comes, over any
// restart of the bridge.
func (h *Hub) call(c Call) {
	h.mu.Lock()
	h.n++
	u := Up{Run: h.run, N: h.n, Kind: Called, Call: &c}
	h.calls[c.ID] = u
	b := h.bridge
	h.mu.Unlock()
	if b != nil {
		b.send(u)
	}
}

func (h *Hub) serveBridge(c net.Conn) {
	p := &peer{c: c}
	h.mu.Lock()
	if h.bridge != nil {
		h.bridge.c.Close()
	}
	h.bridge = p
	// A hello, and then in order all that it has not seen. Nothing new is
	// told in between, since a report takes h.mu.
	first := []Up{{Kind: Hello, Run: h.run, N: h.n, Open: h.open}}
	first = append(first, h.waiting...)
	for _, u := range h.calls {
		first = append(first, u)
	}
	p.mu.Lock()
	h.mu.Unlock()
	c.SetWriteDeadline(time.Now().Add(writeWait))
	var err error
	for _, u := range first {
		b, _ := line(u)
		if _, err = c.Write(b); err != nil {
			break
		}
	}
	p.mu.Unlock()
	if err == nil {
		sc := lines(c)
		for sc.Scan() {
			var d Down
			if json.Unmarshal(sc.Bytes(), &d) == nil {
				h.obey(d)
			}
		}
	}
	h.mu.Lock()
	if h.bridge == p {
		h.bridge = nil
	}
	h.mu.Unlock()
}

func (h *Hub) obey(d Down) {
	h.mu.Lock()
	in := h.inside
	switch d.Kind {
	case Seen:
		i := 0
		for i < len(h.waiting) && h.waiting[i].N <= d.N {
			i++
		}
		h.waiting = h.waiting[i:]
		h.mu.Unlock()
		return
	case Result:
		delete(h.calls, d.Call)
	case Answer:
		p := h.asking[d.Request]
		delete(h.asking, d.Request)
		h.mu.Unlock()
		if p != nil && d.Decision != nil {
			p.send(d.Decision)
		}
		if p != nil {
			p.c.Close()
		}
		return
	}
	h.mu.Unlock()
	if d.Kind == Interrupt {
		if err := h.Interrupt(); err != nil {
			h.Log("stopping Claude Code's turn: %v", err)
		}
		return
	}
	// With nobody to hear it, a message is lost here. The bridge sends it
	// again when the channel opens, since Claude Code never took it up.
	if in != nil {
		in.send(d)
	}
}

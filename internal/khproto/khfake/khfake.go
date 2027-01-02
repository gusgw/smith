// Package khfake is a fake key holder for tests of the bridge. It serves
// protocol version 1 on a local socket, delivers the messages a test gives
// it one at a time, delivers again a message whose acknowledgement was lost,
// and records what the bridge sends. It is only for tests.
package khfake

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync"

	"smith/internal/khproto"
)

// Fake is a running fake key holder.
type Fake struct {
	Path    string
	Welcome khproto.Welcome

	ln    net.Listener
	mu    sync.Mutex
	cond  *sync.Cond
	queue []khproto.Message // not yet acknowledged, in order
	acks  []string
	sends []khproto.Send
	files []khproto.SendFile
	polls []khproto.SendPoll
	ends  []khproto.EndPoll
	// NoPolls makes the fake answer polls as a key holder that cannot
	// post them.
	NoPolls bool
	sent    map[string]string             // request id to event id
	fail    map[string]khproto.SendFailed // request id to its next failure
	status  khproto.Status
	busy    bool
	closed  bool
	nextID  int
	connGen int
	conn    *khproto.Conn // the bridge's connection, once it is made
}

// Start serves on a socket in dir.
func Start(dir string) (*Fake, error) {
	path := filepath.Join(dir, "keyholder.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	f := &Fake{
		Path: path, ln: ln,
		Welcome: khproto.Welcome{Version: khproto.Version, UserID: "@agent:example.org", DeviceID: "FAKE", Owner: "@owner:example.org"},
		sent:    map[string]string{}, fail: map[string]khproto.SendFailed{},
		status: khproto.Status{Synced: true, Rooms: []string{}},
	}
	f.cond = sync.NewCond(&f.mu)
	go f.accept()
	return f, nil
}

// Close stops the fake and drops any connection.
func (f *Fake) Close() {
	f.mu.Lock()
	f.closed = true
	f.cond.Broadcast()
	f.mu.Unlock()
	f.ln.Close()
}

// Deliver queues a message for the bridge. Its type is filled in.
func (f *Fake) Deliver(m khproto.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, m)
	f.cond.Broadcast()
}

// FailNextSend makes the next send under this request id fail.
func (f *Fake) FailNextSend(request, reason string, retry bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[request] = khproto.SendFailed{Request: request, Reason: reason, Retry: retry}
}

// SetStatus sets what get_status answers.
func (f *Fake) SetStatus(s khproto.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = s
}

// Acks returns the event ids acknowledged so far, in order.
func (f *Fake) Acks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.acks...)
}

// Sends returns every send the bridge made, in order, repeats included.
func (f *Fake) Sends() []khproto.Send {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]khproto.Send(nil), f.sends...)
}

// Polls returns the polls the bridge has asked for, and Ends the polls it
// has asked to end.
func (f *Fake) Polls() []khproto.SendPoll {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]khproto.SendPoll(nil), f.polls...)
}

func (f *Fake) Ends() []khproto.EndPoll {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]khproto.EndPoll(nil), f.ends...)
}

// DropConnection closes the current connection, as a crash would.
// Files returns every file the bridge asked to be sent.
func (f *Fake) Files() []khproto.SendFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]khproto.SendFile(nil), f.files...)
}

// Tell writes reports to the bridge at once, one after another, as the key
// holder does when it looks through the messages it holds.
func (f *Fake) Tell(reports ...any) {
	f.mu.Lock()
	for f.conn == nil && !f.closed {
		f.cond.Wait()
	}
	conn := f.conn
	f.mu.Unlock()
	for _, r := range reports {
		conn.Write(r)
	}
}

func (f *Fake) DropConnection() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connGen++
	f.cond.Broadcast()
}

func (f *Fake) accept() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		if f.busy {
			f.mu.Unlock()
			khproto.NewConn(c).Write(khproto.Error{Code: khproto.CodeBusy, Message: "another bridge is connected"})
			c.Close()
			continue
		}
		f.busy = true
		gen := f.connGen
		f.mu.Unlock()
		go f.serve(c, gen)
	}
}

func (f *Fake) serve(c net.Conn, gen int) {
	conn := khproto.NewConn(c)
	done := make(chan struct{})
	defer func() {
		c.Close()
		close(done)
		f.mu.Lock()
		f.busy = false
		f.cond.Broadcast()
		f.mu.Unlock()
	}()
	msg, err := conn.Read()
	hello, ok := msg.(*khproto.Hello)
	switch {
	case err != nil || !ok:
		conn.Write(khproto.Error{Code: khproto.CodeHelloFirst, Message: "send hello first"})
		return
	case !containsVersion(hello.Versions):
		conn.Write(khproto.Error{Code: khproto.CodeUnsupportedVersion, Message: "this key holder speaks version 1"})
		return
	}
	// As the key holder does, it says that it handles rooms shared between
	// agents to a bridge that said so.
	welcome := f.Welcome
	welcome.Shared = hello.Shared
	if conn.Write(welcome) != nil {
		return
	}
	f.mu.Lock()
	f.conn = conn
	f.cond.Broadcast()
	f.mu.Unlock()
	// Watch for a dropped connection or a closed fake.
	go func() {
		f.mu.Lock()
		for f.connGen == gen && !f.closed {
			select {
			case <-done:
				f.mu.Unlock()
				return
			default:
			}
			f.cond.Wait()
		}
		f.mu.Unlock()
		c.Close()
	}()
	// The writer delivers the head of the queue and waits for its ack.
	acked := make(chan string, 16)
	go f.deliver(conn, acked, done)
	for {
		msg, err := conn.Read()
		if err != nil {
			if errors.Is(err, khproto.ErrUnknownType) {
				conn.Write(khproto.Error{Code: khproto.CodeUnknownType, Message: err.Error()})
				continue
			}
			if errors.Is(err, khproto.ErrBadMessage) {
				conn.Write(khproto.Error{Code: khproto.CodeBadMessage, Message: err.Error()})
				continue
			}
			return
		}
		switch m := msg.(type) {
		case *khproto.Ack:
			select {
			case acked <- m.EventID:
			case <-done:
				return
			}
		case *khproto.Send:
			conn.Write(f.send(*m))
		case *khproto.SendFile:
			f.mu.Lock()
			f.files = append(f.files, *m)
			f.mu.Unlock()
			// Answered as a send is: once for a request, to a granted room.
			conn.Write(f.send(khproto.Send{Request: m.Request, Room: m.Room, Body: m.Name}))
		case *khproto.SendPoll:
			f.mu.Lock()
			old := f.NoPolls
			if !old {
				f.polls = append(f.polls, *m)
			}
			f.mu.Unlock()
			if old {
				conn.Write(khproto.Error{Code: khproto.CodeUnknownType, Message: "unknown message type send_poll", Request: m.Request})
				continue
			}
			conn.Write(f.post(m.Request, m.Room))
		case *khproto.EndPoll:
			f.mu.Lock()
			f.ends = append(f.ends, *m)
			f.mu.Unlock()
			conn.Write(f.post(m.Request, m.Room))
		case *khproto.GetStatus:
			f.mu.Lock()
			s := f.status
			f.mu.Unlock()
			s.Request = m.Request
			conn.Write(s)
		}
	}
}

func (f *Fake) deliver(conn *khproto.Conn, acked <-chan string, done <-chan struct{}) {
	for {
		f.mu.Lock()
		for len(f.queue) == 0 && !f.closed {
			select {
			case <-done:
				f.mu.Unlock()
				return
			default:
			}
			f.cond.Wait()
		}
		if f.closed {
			f.mu.Unlock()
			return
		}
		m := f.queue[0]
		f.mu.Unlock()
		if conn.Write(m) != nil {
			return
		}
		for {
			select {
			case <-done:
				return
			case id := <-acked:
				if id != m.EventID {
					continue // an ack naming no waiting message is ignored
				}
				f.mu.Lock()
				f.acks = append(f.acks, id)
				f.queue = f.queue[1:]
				f.mu.Unlock()
			}
			break
		}
	}
}

func (f *Fake) send(s khproto.Send) any {
	f.mu.Lock()
	f.sends = append(f.sends, s)
	f.mu.Unlock()
	return f.post(s.Request, s.Room)
}

// post answers a request to post something: once for a request id, and
// only to a granted room.
func (f *Fake) post(request, room string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := khproto.Send{Request: request, Room: room}
	if fail, ok := f.fail[s.Request]; ok {
		delete(f.fail, s.Request)
		return fail
	}
	if !granted(f.status.Rooms, s.Room) {
		return khproto.SendFailed{Request: s.Request, Reason: "the room is not granted", Retry: false}
	}
	id, ok := f.sent[s.Request]
	if !ok {
		f.nextID++
		id = fmt.Sprintf("$sent%d", f.nextID)
		f.sent[s.Request] = id
	}
	return khproto.Sent{Request: s.Request, EventID: id}
}

func granted(rooms []string, room string) bool {
	for _, r := range rooms {
		if r == room {
			return true
		}
	}
	return false
}

func containsVersion(vs []int) bool {
	for _, v := range vs {
		if v == khproto.Version {
			return true
		}
	}
	return false
}

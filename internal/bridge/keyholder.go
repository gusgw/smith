package bridge

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"smith/internal/khproto"
)

// KeyHolder is the bridge's connection to the key holder (docs/protocol.md).
// Sends may come from any goroutine; each waits for its own answer.
type KeyHolder struct {
	conn    *khproto.Conn
	raw     net.Conn
	Welcome *khproto.Welcome
	// Events carries messages, word that the owner has left a shared room,
	// and held, lost and refused reports.
	Events chan any

	mu      sync.Mutex
	waiting map[string]chan any
	queue   []any         // read, and not yet in Events
	more    chan struct{} // holds one sign that the queue has grown
	done    chan struct{}
}

// SendError is a send the key holder could not make.
type SendError struct {
	Reason string
	Retry  bool
}

func (e *SendError) Error() string { return "the message was not sent: " + e.Reason }

// DialKeyHolder connects and shakes hands, trying again while the socket is
// missing or the key holder still serves an earlier connection.
func DialKeyHolder(ctx context.Context, path string) (*KeyHolder, error) {
	delay := 100 * time.Millisecond
	for {
		k, err := dialOnce(ctx, path)
		if err == nil {
			return k, nil
		}
		var e *khproto.Error
		if errors.As(err, &e) && e.Code != khproto.CodeBusy {
			return nil, err // the key holder refused us for good
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connecting to the key holder: %w (last error: %v)", ctx.Err(), err)
		case <-time.After(delay):
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func dialOnce(ctx context.Context, path string) (*KeyHolder, error) {
	var d net.Dialer
	raw, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	conn := khproto.NewConn(raw)
	w, err := khproto.Handshake(conn)
	if err != nil {
		raw.Close()
		return nil, err
	}
	k := &KeyHolder{conn: conn, raw: raw, Welcome: w, Events: make(chan any, 16),
		waiting: map[string]chan any{}, done: make(chan struct{}), more: make(chan struct{}, 1)}
	go k.read()
	go k.hand()
	return k, nil
}

// hand passes on what read has put by. The bridge takes these one at a time,
// and while it deals with one it waits for answers of the key holder's,
// which come by the same connection; so read must never wait for the bridge.
func (k *KeyHolder) hand() {
	for {
		k.mu.Lock()
		var next any
		if len(k.queue) > 0 {
			next, k.queue = k.queue[0], k.queue[1:]
		}
		k.mu.Unlock()
		if next == nil {
			select {
			case <-k.more:
				continue
			case <-k.done:
				return
			}
		}
		select {
		case k.Events <- next:
		case <-k.done:
			return
		}
	}
}

func (k *KeyHolder) read() {
	defer func() {
		close(k.done)
		k.mu.Lock()
		for id, ch := range k.waiting {
			close(ch)
			delete(k.waiting, id)
		}
		k.mu.Unlock()
	}()
	for {
		msg, err := k.conn.Read()
		if err != nil {
			if !errors.Is(err, khproto.ErrUnknownType) && !errors.Is(err, khproto.ErrBadMessage) {
				return
			}
			log.Printf("the key holder sent something unexpected: %v", err)
			continue
		}
		switch m := msg.(type) {
		case *khproto.Message, *khproto.OwnerLeft, *khproto.Held, *khproto.Lost, *khproto.Refused:
			k.mu.Lock()
			k.queue = append(k.queue, m)
			k.mu.Unlock()
			select {
			case k.more <- struct{}{}:
			default:
			}
		case *khproto.Sent:
			k.answer(m.Request, m)
		case *khproto.SendFailed:
			k.answer(m.Request, m)
		case *khproto.Status:
			k.answer(m.Request, m)
		case *khproto.Error:
			if m.Request != "" {
				k.answer(m.Request, m)
			} else {
				log.Printf("the key holder reported: %s", m.Error())
			}
		}
	}
}

func (k *KeyHolder) answer(request string, m any) {
	k.mu.Lock()
	ch := k.waiting[request]
	delete(k.waiting, request)
	k.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

// Done is closed when the connection ends.
func (k *KeyHolder) Done() <-chan struct{} { return k.done }

// Close ends the connection.
func (k *KeyHolder) Close() { k.raw.Close() }

// Ack acknowledges a message once the agent has durably accepted it.
func (k *KeyHolder) Ack(eventID string) error {
	return k.conn.Write(khproto.Ack{EventID: eventID})
}

// Send posts a message and returns its event id. The request id makes a
// repeated send post once.
func (k *KeyHolder) Send(ctx context.Context, s khproto.Send) (string, error) {
	reply, err := k.call(ctx, s.Request, s)
	if err != nil {
		return "", err
	}
	switch m := reply.(type) {
	case *khproto.Sent:
		return m.EventID, nil
	case *khproto.SendFailed:
		return "", &SendError{Reason: m.Reason, Retry: m.Retry}
	case *khproto.Error:
		return "", m
	}
	return "", fmt.Errorf("unexpected answer %T", reply)
}

// SendFile posts a file the bridge has left for the key holder, and
// returns its event id. The request id makes a repeated send post once.
func (k *KeyHolder) SendFile(ctx context.Context, s khproto.SendFile) (string, error) {
	reply, err := k.call(ctx, s.Request, s)
	if err != nil {
		return "", err
	}
	switch m := reply.(type) {
	case *khproto.Sent:
		return m.EventID, nil
	case *khproto.SendFailed:
		return "", &SendError{Reason: m.Reason, Retry: m.Retry}
	case *khproto.Error:
		return "", m
	}
	return "", fmt.Errorf("unexpected answer %T", reply)
}

// SendPoll posts a poll and returns its event id. A key holder that cannot
// post polls answers with an Error whose code is unknown_type.
func (k *KeyHolder) SendPoll(ctx context.Context, s khproto.SendPoll) (string, error) {
	reply, err := k.call(ctx, s.Request, s)
	if err != nil {
		return "", err
	}
	return sentID(reply)
}

// EndPoll ends a poll the agent posted.
func (k *KeyHolder) EndPoll(ctx context.Context, s khproto.EndPoll) (string, error) {
	reply, err := k.call(ctx, s.Request, s)
	if err != nil {
		return "", err
	}
	return sentID(reply)
}

func sentID(reply any) (string, error) {
	switch m := reply.(type) {
	case *khproto.Sent:
		return m.EventID, nil
	case *khproto.SendFailed:
		return "", &SendError{Reason: m.Reason, Retry: m.Retry}
	case *khproto.Error:
		return "", m
	}
	return "", fmt.Errorf("unexpected answer %T", reply)
}

// Status asks for the key holder's state.
func (k *KeyHolder) Status(ctx context.Context, request string) (*khproto.Status, error) {
	reply, err := k.call(ctx, request, khproto.GetStatus{Request: request})
	if err != nil {
		return nil, err
	}
	if s, ok := reply.(*khproto.Status); ok {
		return s, nil
	}
	return nil, fmt.Errorf("unexpected answer %T", reply)
}

func (k *KeyHolder) call(ctx context.Context, request string, msg any) (any, error) {
	ch := make(chan any, 1)
	k.mu.Lock()
	select {
	case <-k.done:
		k.mu.Unlock()
		return nil, errors.New("the key holder is not connected")
	default:
	}
	k.waiting[request] = ch
	k.mu.Unlock()
	if err := k.conn.Write(msg); err != nil {
		k.mu.Lock()
		delete(k.waiting, request)
		k.mu.Unlock()
		return nil, err
	}
	select {
	case reply, ok := <-ch:
		if !ok {
			return nil, errors.New("the key holder disconnected")
		}
		return reply, nil
	case <-ctx.Done():
		k.mu.Lock()
		delete(k.waiting, request)
		k.mu.Unlock()
		return nil, ctx.Err()
	}
}

package khfake

import (
	"encoding/json"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"smith/internal/khproto"
)

// dial connects as a bridge would, trying again while the key holder has
// not yet noticed that an earlier connection has gone.
func dial(t *testing.T, f *Fake) (*khproto.Conn, net.Conn) {
	t.Helper()
	for i := 0; ; i++ {
		c, err := net.Dial("unix", f.Path)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(10 * time.Second))
		conn := khproto.NewConn(c)
		_, err = khproto.Handshake(conn)
		// As the bridge does, try again while an earlier connection is
		// served: the refusal says busy, or, if it is written before the
		// hello is, the hello meets a closed socket.
		var e *khproto.Error
		if err != nil && (!errors.As(err, &e) || e.Code == khproto.CodeBusy) && i < 100 {
			c.Close()
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		return conn, c
	}
}

func msg(id string) khproto.Message {
	return khproto.Message{Room: "!r:x", EventID: id, Sender: "@owner:example.org", Device: "D", Trust: "verified",
		TS: 1, Content: json.RawMessage(`{"msgtype":"m.text","body":"hi"}`)}
}

func next[T any](t *testing.T, c *khproto.Conn) *T {
	t.Helper()
	m, err := c.Read()
	if err != nil {
		t.Fatal(err)
	}
	v, ok := m.(*T)
	if !ok {
		t.Fatalf("got %T", m)
	}
	return v
}

func TestFakeDeliversOneAtATimeAndAgainAfterADrop(t *testing.T) {
	f, err := Start(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Deliver(msg("$1"))
	f.Deliver(msg("$2"))
	conn, c := dial(t, f)
	if m := next[khproto.Message](t, conn); m.EventID != "$1" {
		t.Fatalf("first %s", m.EventID)
	}
	conn.Write(khproto.Ack{EventID: "$1"})
	if m := next[khproto.Message](t, conn); m.EventID != "$2" {
		t.Fatalf("second %s", m.EventID)
	}
	c.Close() // drop before acknowledging $2
	conn, _ = dial(t, f)
	if m := next[khproto.Message](t, conn); m.EventID != "$2" {
		t.Fatalf("after reconnecting %s", m.EventID)
	}
	conn.Write(khproto.Ack{EventID: "$2"})
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(f.Acks(), []string{"$1", "$2"}) {
		if time.Now().After(deadline) {
			t.Fatalf("acks %v", f.Acks())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFakeRefusesASecondBridge(t *testing.T) {
	f, _ := Start(t.TempDir())
	defer f.Close()
	dial(t, f)
	c, _ := net.Dial("unix", f.Path) // a second bridge, without retrying
	defer c.Close()
	// The refusal comes at once, before any hello, as from the key holder.
	m, err := khproto.NewConn(c).Read()
	if e, ok := m.(*khproto.Error); err != nil || !ok || e.Code != khproto.CodeBusy {
		t.Fatalf("got %v, %v", m, err)
	}
}

func TestFakeSendsOncePerRequest(t *testing.T) {
	f, _ := Start(t.TempDir())
	defer f.Close()
	f.SetStatus(khproto.Status{Synced: true, Rooms: []string{"!r:x"}})
	conn, _ := dial(t, f)
	f.FailNextSend("a", "the homeserver did not answer", true)
	conn.Write(khproto.Send{Request: "a", Room: "!r:x", Body: "x"})
	if m := next[khproto.SendFailed](t, conn); !m.Retry {
		t.Fatal("expected a retryable failure")
	}
	conn.Write(khproto.Send{Request: "a", Room: "!r:x", Body: "x"})
	first := next[khproto.Sent](t, conn)
	conn.Write(khproto.Send{Request: "a", Room: "!r:x", Body: "x"})
	if again := next[khproto.Sent](t, conn); again.EventID != first.EventID {
		t.Fatalf("%s then %s", first.EventID, again.EventID)
	}
	conn.Write(khproto.Send{Request: "b", Room: "!other:x", Body: "x"})
	if m := next[khproto.SendFailed](t, conn); m.Retry {
		t.Fatal("an ungranted room should not be retried")
	}
	conn.Write(khproto.GetStatus{Request: "q"})
	if s := next[khproto.Status](t, conn); s.Request != "q" || !s.Synced {
		t.Fatalf("status %+v", s)
	}
}

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestEventsParsesFramesAndSkipsHeartbeats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "opencode" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": heartbeat\n\n")
		fmt.Fprint(w, `data: {"id":"evt_1","type":"permission.asked","data":{"sessionID":"ses_a"}}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"evt_2","type":"server.heartbeat","data":{}}`+"\n\n")
	}))
	defer srv.Close()
	var got []Event
	err := New(srv.URL, "pw").Events(context.Background(), nil, 5*time.Second, func(e Event) { got = append(got, e) })
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Type != "permission.asked" || got[0].SessionID() != "ses_a" || got[1].SessionID() != "" {
		t.Fatalf("events %+v", got)
	}
}

func TestEventsReportsASilentStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	start := time.Now()
	err := New(srv.URL, "pw").Events(context.Background(), nil, 200*time.Millisecond, func(Event) {})
	if !errors.Is(err, ErrStreamSilent) {
		t.Fatalf("got %v, want ErrStreamSilent", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("silence noticed too late")
	}
}

func TestToolErrorsReachTheModelAsToolErrors(t *testing.T) {
	tools := []Tool{{Name: "reply", Handler: func(context.Context, map[string]any, string) (string, error) {
		return "", errors.New("room is frozen")
	}}}
	res := callTool(context.Background(), tools, "reply", nil, nil)
	if res["isError"] != true {
		t.Fatalf("result %v", res)
	}
	if res := callTool(context.Background(), tools, "other", nil, nil); res["isError"] != true {
		t.Fatalf("unknown tool result %v", res)
	}
}

// A fake server that initialises each connection and then drops the first.
func TestServeToolsReconnects(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		n := conns.Add(1)
		ctx := r.Context()
		init, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25"}})
		c.Write(ctx, websocket.MessageText, init)
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		note, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
		c.Write(ctx, websocket.MessageText, note)
		if n == 1 {
			return // drop the first connection
		}
		c.Read(ctx)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	connected := make(chan struct{}, 4)
	go New(srv.URL, "pw").ServeTools(ctx, ToolServer{Name: "matrix", Directory: "/w", OnConnect: func() { connected <- struct{}{} }})
	for i := range 2 {
		select {
		case <-connected:
		case <-ctx.Done():
			t.Fatalf("connection %d never initialised", i+1)
		}
	}
}

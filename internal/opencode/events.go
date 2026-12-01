package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Event is one frame of the server's event stream.
type Event struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Created int64           `json:"created"`
	Data    json.RawMessage `json:"data"`
}

// SessionID returns the session the event belongs to, if any.
func (e Event) SessionID() string {
	var d struct {
		SessionID string `json:"sessionID"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.SessionID
}

// ErrStreamSilent means the stream sent nothing, not even a heartbeat, for
// longer than allowed; the caller should reconnect and rebuild its state from
// the server's lists, because the stream keeps no history.
var ErrStreamSilent = errors.New("opencode: event stream silent")

// Events follows the server's event stream, calling handle for each event,
// until ctx ends or the stream fails. The server sends a heartbeat every 15
// seconds, so silence longer than silentAfter counts as a failure. types, if
// given, limits the events sent.
func (c *Client) Events(ctx context.Context, types []string, silentAfter time.Duration, handle func(Event)) error {
	path := "/api/event"
	if len(types) > 0 {
		// Each type is its own parameter: types=a&types=b.
		q := url.Values{"types": types}
		path += "?" + q.Encode()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", c.Password)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &Error{Status: resp.StatusCode}
	}
	alive := make(chan struct{}, 1)
	silent := make(chan struct{})
	go func() {
		t := time.NewTimer(silentAfter)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-alive:
				t.Reset(silentAfter)
			case <-t.C:
				close(silent)
				cancel()
				return
			}
		}
	}()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		select {
		case alive <- struct{}{}:
		default:
		}
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue // heartbeat comments and blank separators
		}
		var ev Event
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return fmt.Errorf("opencode: bad event: %w", err)
		}
		handle(ev)
	}
	select {
	case <-silent:
		return ErrStreamSilent
	default:
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}

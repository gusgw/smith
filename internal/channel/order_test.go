package channel

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Several hooks can report at once, as when Claude Code uses two tools side
// by side. The bridge takes a report whose number is not above the last one
// for one that it has seen, so each has to reach it in the order of their
// numbers, or one is lost: a permission request, perhaps, or a turn's end.
func TestReportsReachTheBridgeInOrder(t *testing.T) {
	dir := shortDir(t)
	h := NewHub("token", func() error { return nil }, t.Logf)
	in, err := net.Listen("unix", filepath.Join(dir, "in"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := net.Listen("unix", filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	go h.ServeInside(in)
	go h.ServeBridge(out, func(net.Conn) error { return nil })
	bridge, err := net.Dial("unix", filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	sc := lines(bridge)
	if !sc.Scan() {
		t.Fatal("no hello")
	}
	const hooks = 400
	var wg sync.WaitGroup
	for i := range hooks {
		wg.Go(func() {
			r := strings.NewReader(fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_use_id":"u%d"}`, i))
			if err := Tell(filepath.Join(dir, "in"), "token", r, io.Discard); err != nil {
				t.Error(err)
			}
		})
	}
	last, late := int64(0), 0
	for range hooks {
		if !sc.Scan() {
			t.Fatalf("the reports ended after number %d: %v", last, sc.Err())
		}
		var u Up
		json.Unmarshal(sc.Bytes(), &u)
		if u.N <= last {
			late++
		}
		last = max(last, u.N)
	}
	wg.Wait()
	if late > 0 {
		t.Errorf("%d of %d reports came after a later one, and would be lost", late, hooks)
	}
}

// shortDir is a folder whose path leaves room for a socket's name.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "ch")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

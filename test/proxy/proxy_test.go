package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func setup(t *testing.T, rules ...Rule) (*Proxy, string) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"path":"`+r.URL.Path+`","secret":"original"}`)
	}))
	t.Cleanup(backend.Close)
	u, _ := url.Parse(backend.URL)
	p := New(u)
	if err := p.SetRules(rules); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)
	return p, front.URL
}

func get(t *testing.T, u string) (int, string, error) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

func TestPassWithoutRules(t *testing.T) {
	_, front := setup(t)
	if _, body, err := get(t, front+"/x"); err != nil || !strings.Contains(body, `"path":"/x"`) {
		t.Fatalf("got %q, %v", body, err)
	}
}

func TestDropClosesTheConnection(t *testing.T) {
	_, front := setup(t, Rule{PathRegex: "^/sync", Action: "drop"})
	if _, _, err := get(t, front+"/sync"); err == nil {
		t.Fatal("expected a connection error")
	}
}

func TestFailUsesStatusAndTimesLimit(t *testing.T) {
	_, front := setup(t, Rule{PathRegex: "^/send", Action: "fail", Status: 503, Times: 1})
	if code, _, _ := get(t, front+"/send"); code != 503 {
		t.Fatalf("first request: got %d", code)
	}
	if code, _, _ := get(t, front+"/send"); code != 200 {
		t.Fatalf("second request should pass: got %d", code)
	}
}

func TestHoldUntilRelease(t *testing.T) {
	p, front := setup(t, Rule{PathRegex: "sendToDevice", Action: "hold"})
	done := make(chan string, 1)
	go func() {
		_, body, _ := get(t, front+"/sendToDevice/m.room_key/1")
		done <- body
	}()
	select {
	case <-done:
		t.Fatal("request passed before release")
	case <-time.After(200 * time.Millisecond):
	}
	p.Release()
	select {
	case body := <-done:
		if !strings.Contains(body, "sendToDevice") {
			t.Fatalf("got %q", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request still held after release")
	}
}

func TestDelay(t *testing.T) {
	_, front := setup(t, Rule{PathRegex: ".", Action: "delay", DelayMS: 150})
	start := time.Now()
	if _, _, err := get(t, front+"/y"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Fatal("request was not delayed")
	}
}

func TestRewriteResponse(t *testing.T) {
	p, front := setup(t, Rule{PathRegex: ".", Action: "rewrite", Find: "original", Replace: "forged"})
	_, body, _ := get(t, front+"/z")
	if !strings.Contains(body, `"secret":"forged"`) {
		t.Fatalf("got %q", body)
	}
	if l := p.Log(); len(l) != 1 || l[0].Action != "rewrite" {
		t.Fatalf("log %+v", l)
	}
}

// A rule with a query applies only to requests whose query matches.
func TestRewriteByQuery(t *testing.T) {
	_, front := setup(t, Rule{PathRegex: "/messages$", QueryRegex: "(^|&)dir=f(&|$)", Action: "rewrite", Find: "original", Replace: "forged"})
	_, forward, _ := get(t, front+"/messages?dir=f&limit=5")
	_, backward, _ := get(t, front+"/messages?dir=b&limit=5")
	if !strings.Contains(forward, "forged") || !strings.Contains(backward, "original") {
		t.Fatalf("forward %q, backward %q", forward, backward)
	}
}

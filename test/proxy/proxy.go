// Package proxy sits between a Matrix client and a test homeserver and
// misbehaves on purpose, by rules a test sets: it can drop, fail, delay or
// hold requests, and rewrite responses. It serves the late-key tests and the
// hostile-homeserver tests.
//
// Control is over HTTP on the same port, under /_proxy/:
//
//	POST   /_proxy/rules    replace the rules (JSON list of Rule)
//	DELETE /_proxy/rules    remove all rules
//	POST   /_proxy/release  release every held request
//	GET    /_proxy/log      the requests seen, with the action taken
package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Rule says what to do with requests whose method and path match.
type Rule struct {
	Method    string `json:"method,omitempty"` // empty matches any method
	PathRegex string `json:"path"`             // regular expression on the URL path
	// QueryRegex, if set, must match the raw query string too, as when a
	// test treats a room's history read forwards and backwards differently.
	QueryRegex string `json:"query,omitempty"`
	// Action is one of "drop" (close the connection without a reply), "fail"
	// (reply with Status), "delay" (wait DelayMS, then pass on), "hold" (wait
	// until released, then pass on) and "rewrite" (pass on, then replace Find
	// with Replace in the response body).
	Action  string `json:"action"`
	Status  int    `json:"status,omitempty"`
	DelayMS int    `json:"delay_ms,omitempty"`
	Find    string `json:"find,omitempty"`
	Replace string `json:"replace,omitempty"`
	// Times limits how many requests the rule applies to; 0 means always.
	Times int `json:"times,omitempty"`
}

type rule struct {
	Rule
	path  *regexp.Regexp
	query *regexp.Regexp
	find  *regexp.Regexp
	used  int
}

// Entry records one request and what the proxy did with it.
type Entry struct {
	Method, Path, Action string
}

// Proxy is the misbehaving proxy.
type Proxy struct {
	rp      *httputil.ReverseProxy
	mu      sync.Mutex
	rules   []*rule
	release chan struct{}
	log     []Entry
}

// New returns a proxy in front of target, with no rules.
func New(target *url.URL) *Proxy {
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1
	return &Proxy{rp: rp, release: make(chan struct{})}
}

// SetRules replaces the rules.
func (p *Proxy) SetRules(rules []Rule) error {
	compiled := make([]*rule, 0, len(rules))
	for _, r := range rules {
		c := &rule{Rule: r}
		var err error
		if c.path, err = regexp.Compile(r.PathRegex); err != nil {
			return err
		}
		if r.QueryRegex != "" {
			if c.query, err = regexp.Compile(r.QueryRegex); err != nil {
				return err
			}
		}
		if r.Find != "" {
			if c.find, err = regexp.Compile(r.Find); err != nil {
				return err
			}
		}
		compiled = append(compiled, c)
	}
	p.mu.Lock()
	p.rules = compiled
	p.mu.Unlock()
	return nil
}

// Release lets every held request go on.
func (p *Proxy) Release() {
	p.mu.Lock()
	close(p.release)
	p.release = make(chan struct{})
	p.mu.Unlock()
}

// Log returns the requests seen so far.
func (p *Proxy) Log() []Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Entry(nil), p.log...)
}

func (p *Proxy) match(r *http.Request) (*rule, chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ru := range p.rules {
		if (ru.Method == "" || ru.Method == r.Method) && ru.path.MatchString(r.URL.Path) &&
			(ru.query == nil || ru.query.MatchString(r.URL.RawQuery)) &&
			(ru.Times == 0 || ru.used < ru.Times) {
			ru.used++
			p.log = append(p.log, Entry{r.Method, r.URL.Path, ru.Action})
			return ru, p.release
		}
	}
	p.log = append(p.log, Entry{r.Method, r.URL.Path, "pass"})
	return nil, p.release
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.control(w, r) {
		return
	}
	ru, release := p.match(r)
	if ru == nil {
		p.rp.ServeHTTP(w, r)
		return
	}
	switch ru.Action {
	case "drop":
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		http.Error(w, "dropped", http.StatusBadGateway)
	case "fail":
		status := ru.Status
		if status == 0 {
			status = http.StatusInternalServerError
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN","error":"failed by test proxy"}`)
	case "delay":
		select {
		case <-time.After(time.Duration(ru.DelayMS) * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		p.rp.ServeHTTP(w, r)
	case "hold":
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		p.rp.ServeHTTP(w, r)
	case "rewrite":
		rec := &recorder{header: http.Header{}, status: http.StatusOK}
		p.rp.ServeHTTP(rec, r)
		body := rec.body.Bytes()
		if ru.find != nil {
			body = ru.find.ReplaceAll(body, []byte(ru.Replace))
		}
		for k, v := range rec.header {
			w.Header()[k] = v
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(rec.status)
		_, _ = w.Write(body)
	default:
		http.Error(w, "unknown action "+ru.Action, http.StatusInternalServerError)
	}
}

func (p *Proxy) control(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.URL.Path == "/_proxy/rules" && r.Method == http.MethodPost:
		var rules []Rule
		if err := json.NewDecoder(r.Body).Decode(&rules); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		} else if err := p.SetRules(rules); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	case r.URL.Path == "/_proxy/rules" && r.Method == http.MethodDelete:
		_ = p.SetRules(nil)
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/_proxy/release" && r.Method == http.MethodPost:
		p.Release()
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/_proxy/log" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Log())
	default:
		return false
	}
	return true
}

type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(s int)           { r.status = s }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

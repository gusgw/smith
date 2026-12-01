package khproto

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const protocolDir = "../../protocol"

// The Go types must say exactly what the schema says: the same message
// types, and for each the same required and optional fields.
func TestSchemaMatchesTypes(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(protocolDir, "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]struct {
			Title      string                     `json:"title"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for name, def := range schema.Defs {
		if def.Title == "" {
			continue // the from_bridge and from_keyholder groups
		}
		seen[name] = true
		typ, ok := Types[name]
		if !ok {
			t.Errorf("schema has %s, Go has no type for it", name)
			continue
		}
		req, opt := Fields(typ)
		var schemaOpt []string
		for p := range def.Properties {
			if !slices.Contains(def.Required, p) {
				schemaOpt = append(schemaOpt, p)
			}
		}
		slices.Sort(req)
		slices.Sort(opt)
		slices.Sort(schemaOpt)
		wantReq := slices.Clone(def.Required)
		slices.Sort(wantReq)
		if !slices.Equal(req, wantReq) || !slices.Equal(opt, schemaOpt) {
			t.Errorf("%s: Go has required %v optional %v; schema has required %v optional %v", name, req, opt, wantReq, schemaOpt)
		}
	}
	for name := range Types {
		if !seen[name] {
			t.Errorf("Go has %s, the schema does not", name)
		}
	}
}

type step struct {
	Note  string          `json:"note"`
	From  string          `json:"from"`
	Line  json.RawMessage `json:"line"`
	Close bool            `json:"close"`
}

func conversations(t *testing.T) map[string][]step {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(protocolDir, "examples", "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	out := map[string][]step{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var steps []step
		for _, l := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
			var s step
			if err := json.Unmarshal(l, &s); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			if s.Note == "" {
				steps = append(steps, s)
			}
		}
		out[strings.TrimSuffix(filepath.Base(f), ".jsonl")] = steps
	}
	return out
}

// expectedInvalid reports whether a bridge line is one the key holder is
// expected to reject: the key holder's next line is an error about it.
func expectedInvalid(steps []step, i int) bool {
	if i+1 >= len(steps) || steps[i+1].From != "keyholder" {
		return false
	}
	var e Error
	json.Unmarshal(steps[i+1].Line, &e)
	return e.Type == "error" && (e.Code == CodeUnknownType || e.Code == CodeBadMessage || e.Code == CodeBadJSON)
}

// Every example line decodes into its Go type with every required field,
// except the lines the conversation itself shows being rejected.
func TestExamplesConform(t *testing.T) {
	for name, steps := range conversations(t) {
		for i, s := range steps {
			if s.Close {
				continue
			}
			_, err := Decode(s.Line)
			switch {
			case s.From == "bridge" && expectedInvalid(steps, i):
				if err == nil {
					t.Errorf("%s step %d: expected to be rejected: %s", name, i, s.Line)
				}
			case err != nil:
				t.Errorf("%s step %d: %v: %s", name, i, err, s.Line)
			}
		}
	}
}

// known keeps only the fields a message's Go type knows, so lines with
// fields from a later version compare equal to what Go round-trips.
func known(t *testing.T, line []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Error(err) // Error, not Fatal: this also runs on the fake's goroutine
		return nil
	}
	kind, _ := m["type"].(string)
	typ, ok := Types[kind]
	if !ok {
		return m
	}
	req, opt := Fields(typ)
	for k := range m {
		if !slices.Contains(req, k) && !slices.Contains(opt, k) {
			delete(m, k)
		}
	}
	return m
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

// Each conversation is replayed with a scripted fake key holder on one end
// of a connection and this package on the other, acting as the bridge.
func TestConversationsReplay(t *testing.T) {
	for name, steps := range conversations(t) {
		t.Run(name, func(t *testing.T) {
			bridgeEnd, khEnd := net.Pipe()
			defer bridgeEnd.Close()
			fakeErr := make(chan error, 1)
			go func() {
				defer khEnd.Close()
				r := bufio.NewReader(khEnd)
				for i, s := range steps {
					switch {
					case s.Close:
						fakeErr <- nil
						return
					case s.From == "keyholder":
						if _, err := khEnd.Write(append(slices.Clone([]byte(s.Line)), '\n')); err != nil {
							fakeErr <- err
							return
						}
					default:
						got, err := r.ReadBytes('\n')
						if err != nil {
							fakeErr <- err
							return
						}
						if !reflect.DeepEqual(known(t, bytes.TrimSpace(got)), known(t, s.Line)) {
							fakeErr <- fmt.Errorf("step %d: bridge sent %s, expected %s", i, got, s.Line)
							return
						}
					}
				}
				fakeErr <- nil
			}()
			c := NewConn(bridgeEnd)
			bridgeEnd.SetDeadline(time.Now().Add(10 * time.Second))
			for i, s := range steps {
				switch {
				case s.Close:
					if _, err := c.Read(); !errors.Is(err, io.EOF) {
						t.Fatalf("step %d: expected the key holder to close, got %v", i, err)
					}
				case s.From == "bridge":
					msg, err := Decode(s.Line)
					if err != nil {
						err = c.WriteRaw(s.Line) // a line the conversation shows rejected
					} else {
						err = c.Write(msg)
					}
					if err != nil {
						t.Fatalf("step %d: %v", i, err)
					}
				default:
					msg, err := c.Read()
					if err != nil {
						t.Fatalf("step %d: %v", i, err)
					}
					if got, want := asMap(t, msg), known(t, s.Line); !reflect.DeepEqual(got, want) {
						t.Fatalf("step %d: read %v, expected %v", i, got, want)
					}
				}
			}
			if err := <-fakeErr; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHandshake(t *testing.T) {
	for _, tc := range []struct {
		reply string
		code  string
	}{
		{`{"type":"welcome","version":1,"user_id":"@a:x","device_id":"D","owner":"@o:x"}`, ""},
		{`{"type":"error","code":"unsupported_version","message":"no"}`, CodeUnsupportedVersion},
		{`{"type":"error","code":"busy","message":"another bridge is connected"}`, CodeBusy},
	} {
		a, b := net.Pipe()
		go func() {
			bufio.NewReader(b).ReadBytes('\n')
			b.Write([]byte(tc.reply + "\n"))
			b.Close()
		}()
		w, err := Handshake(NewConn(a))
		var e *Error
		switch {
		case tc.code == "" && (err != nil || w.Owner != "@o:x"):
			t.Errorf("welcome: %v %v", w, err)
		case tc.code != "" && (!errors.As(err, &e) || e.Code != tc.code):
			t.Errorf("expected %s, got %v", tc.code, err)
		}
		a.Close()
	}
}

func TestLinesLongerThanOneMebibyteAreRefused(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	go func() {
		b.Write(append(bytes.Repeat([]byte("x"), MaxLine+10), '\n'))
		b.Close()
	}()
	if _, err := NewConn(a).ReadLine(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("got %v", err)
	}
	var sink bytes.Buffer
	if err := NewConn(&sink).WriteRaw(bytes.Repeat([]byte("x"), MaxLine+1)); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("write: got %v", err)
	}
}

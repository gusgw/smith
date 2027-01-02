package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"smith/internal/tally"
)

// Records is the bridge's private record of each permission request and
// how it was settled: the evaluation set for auto mode later. It
// holds summaries, not message text, is readable only by the bridge's
// account, and is kept within limits on size and age. Among the requests it
// has a line, with a time and no more, for each piece of work that the agent
// has ended, so that how often it asks can be told against what it did.
type Records struct {
	path    string
	maxSize int64
	maxAge  time.Duration
	now     func() time.Time
	mu      sync.Mutex
}

// Record is one line of the record.
type Record struct {
	Time    time.Time `json:"time"`
	Code    string    `json:"code,omitempty"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary,omitempty"`
	Outcome string    `json:"outcome,omitempty"`
}

// OpenRecords keeps the record in dir. One that an older release kept holds
// no work: from where the counting begins is noted in it.
func OpenRecords(dir string, now func() time.Time) *Records {
	r := &Records{path: filepath.Join(dir, "requests.jsonl"), maxSize: 1 << 20, maxAge: 90 * 24 * time.Hour, now: now}
	if b, _ := os.ReadFile(r.path); !tally.CountsWork(b) {
		r.append(Record{Time: now(), Kind: tally.Counted})
	}
	return r
}

// Worked notes that the agent has ended so many pieces of work.
func (r *Records) Worked(n int) {
	if r == nil || n <= 0 {
		return
	}
	r.append(slices.Repeat([]Record{{Time: r.now().UTC().Truncate(time.Second), Kind: tally.Work}}, n)...)
}

// Add appends one line about a request.
func (r *Records) Add(p *Pending, outcome string) {
	if r == nil {
		return
	}
	r.append(Record{Time: r.now(), Code: p.Code, Kind: p.Kind, Summary: p.Summary, Outcome: outcome})
}

// append adds lines, trimming the record when it grows past its size limit
// or its oldest line passes its age limit.
func (r *Records) append(recs ...Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []byte
	for _, rec := range recs {
		line, _ := json.Marshal(rec)
		lines = append(append(lines, line...), '\n')
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("recording what the agent asked: %v", err)
		return
	}
	f.Write(lines)
	f.Close()
	if fi, err := os.Stat(r.path); err == nil && fi.Size() > r.maxSize {
		r.trim(true)
	} else if r.oldest().Before(r.now().Add(-r.maxAge)) {
		r.trim(false)
	}
}

// oldest is the time of the record's first line, which is its oldest.
func (r *Records) oldest() time.Time {
	f, err := os.Open(r.path)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var rec Record
	if sc.Scan() && json.Unmarshal(sc.Bytes(), &rec) == nil {
		return rec.Time
	}
	return time.Time{}
}

// trim keeps nothing older than maxAge, and, when halve is set because the
// record is too big, only the newer half of the rest.
func (r *Records) trim(halve bool) {
	b, err := os.ReadFile(r.path)
	if err != nil {
		return
	}
	var kept [][]byte
	cutoff := r.now().Add(-r.maxAge)
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		var rec Record
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Time.After(cutoff) {
			kept = append(kept, append([]byte(nil), sc.Bytes()...))
		}
	}
	if halve {
		kept = kept[len(kept)/2:]
	}
	tmp := r.path + ".new"
	if err := os.WriteFile(tmp, append(bytes.Join(kept, []byte("\n")), '\n'), 0o600); err == nil {
		os.Rename(tmp, r.path)
	}
}

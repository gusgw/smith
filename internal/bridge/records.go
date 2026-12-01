package bridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Records is the bridge's private record of each permission request and
// how it was settled: the evaluation set for auto mode later. It
// holds summaries, not message text, is readable only by the bridge's
// account, and is kept within limits on size and age.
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
	Code    string    `json:"code"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
	Outcome string    `json:"outcome"`
}

// OpenRecords keeps the record in dir.
func OpenRecords(dir string, now func() time.Time) *Records {
	return &Records{path: filepath.Join(dir, "requests.jsonl"), maxSize: 1 << 20, maxAge: 90 * 24 * time.Hour, now: now}
}

// Add appends one line, trimming the record when it grows past its size
// limit or its oldest line passes its age limit.
func (r *Records) Add(p *Pending, outcome string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	line, _ := json.Marshal(Record{Time: r.now(), Code: p.Code, Kind: p.Kind, Summary: p.Summary, Outcome: outcome})
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("recording %s: %v", p.Code, err)
		return
	}
	f.Write(append(line, '\n'))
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

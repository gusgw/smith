// Package tally counts how often an agent asked its owner for leave, against
// the work that it did, from the record of requests that its bridge keeps.
// The bridge writes that record and the root service counts from it, so what
// the two must agree on is here. Only numbers come out: nothing of what was
// asked or answered.
package tally

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// The kinds of a line in the record that is not about a request, and the
// outcome of a request that has just been made.
const (
	Work    = "work"         // a piece of work has ended
	Counted = "work-counted" // work is counted from here on
	Asked   = "asked"
)

// Tally is one agent's count.
type Tally struct {
	// Since is when the counting begins, zero if nothing is recorded. The
	// record keeps its newest 90 days at most.
	Since time.Time `json:"since"`
	// Work is the pieces of work that have ended: messages of the owner's,
	// from a room or typed at the terminal, that the agent has dealt with.
	Work int `json:"work"`
	// Asked is the permission requests. Each was then allowed or refused by
	// the owner, refused when nobody answered, or went before it was
	// answered in the room, or it waits still.
	Asked   int `json:"asked"`
	Allowed int `json:"allowed,omitempty"`
	Refused int `json:"refused,omitempty"`
	Expired int `json:"expired,omitempty"`
	Gone    int `json:"gone,omitempty"`
	Waiting int `json:"waiting,omitempty"`
	// Questions is the questions that the agent asked, which are no
	// requests for leave.
	Questions int `json:"questions,omitempty"`
}

// line is what is read of a line of the record.
type line struct {
	Time    time.Time `json:"time"`
	Code    string    `json:"code"`
	Kind    string    `json:"kind"`
	Outcome string    `json:"outcome"`
}

// each gives every line of a record to f. One that cannot be read is passed
// over.
func each(record []byte, f func(line)) {
	for b := range bytes.Lines(record) {
		var l line
		if json.Unmarshal(b, &l) == nil {
			f(l)
		}
	}
}

// CountsWork reports whether a record says what work was done, as one that
// an older release kept does not. Nor does an empty one: where the counting
// begins is noted in that too, so that an agent which is started again before
// its first piece of work has ended is not taken for an older release's.
func CountsWork(record []byte) bool {
	counts := false
	each(record, func(l line) { counts = counts || l.Kind == Work || l.Kind == Counted })
	return counts
}

// Count reads a record and counts. A request whose asking is no longer in
// the record is left out, and so is everything from before work was counted.
func Count(record []byte) Tally {
	var t Tally
	waits := map[string]bool{}
	each(record, func(l line) {
		if l.Kind == Counted {
			t, waits = Tally{}, map[string]bool{}
		}
		if t.Since.IsZero() {
			t.Since = l.Time
		}
		switch {
		case l.Kind == Work:
			t.Work++
		case l.Kind == "question" && l.Outcome == Asked:
			t.Questions++
		case l.Kind != "permission":
		case l.Outcome == Asked:
			t.Asked++
			waits[l.Code] = true
		case waits[l.Code]:
			delete(waits, l.Code)
			switch {
			case strings.HasPrefix(l.Outcome, "allowed"):
				t.Allowed++
			case strings.HasPrefix(l.Outcome, "refused"):
				t.Refused++
			case strings.HasPrefix(l.Outcome, "expired"):
				t.Expired++
			default:
				t.Gone++
			}
		}
	})
	t.Waiting = len(waits)
	return t
}

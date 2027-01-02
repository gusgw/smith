package tally

import (
	"strings"
	"testing"
	"time"
)

// A record is counted as it stands: each request with how it was settled,
// each question, each piece of work, from the first line on, or from where
// an older record began to count work. A request whose asking was trimmed
// away is not counted, a code used again is another request, and a line that
// cannot be read, or is of a kind not known, changes nothing.
func TestARecordIsCounted(t *testing.T) {
	line := func(d, rest string) string { return `{"time":"2026-12-` + d + `T10:00:00Z",` + rest + `}` }
	asked := func(d, code string) string {
		return line(d, `"code":"`+code+`","kind":"permission","summary":"Permission","outcome":"asked"`)
	}
	settled := func(d, code, how string) string {
		return line(d, `"code":"`+code+`","kind":"permission","summary":"Permission","outcome":"`+how+`"`)
	}
	work := func(d string) string { return line(d, `"kind":"work"`) }
	full := []string{
		settled("01", "ZZ", "allowed once"), // its asking is gone
		asked("01", "AA"), settled("01", "AA", "allowed once"), work("01"),
		asked("02", "AB"), settled("02", "AB", "allowed until the box stops, for 12 hours at most"),
		asked("02", "AC"), asked("02", "AD"), settled("02", "AC", "refused"), settled("02", "AD", "refused together with AC"), work("02"),
		asked("03", "AE"), settled("03", "AE", "expired after four hours and refused"),
		asked("03", "AF"), settled("03", "AF", "withdrawn: the agent's turn was stopped"),
		line("03", `"code":"QA","kind":"question","outcome":"asked"`), line("03", `"code":"QA","kind":"question","outcome":"answered: with words"`),
		`{"time": not json`, line("03", `"kind":"something-new","outcome":"asked"`), work("03"), work("03"),
		asked("04", "AA"),
	}
	first := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	want := Tally{Since: first, Work: 4, Asked: 7, Allowed: 2, Refused: 2, Expired: 1, Gone: 1, Waiting: 1, Questions: 1}
	if got := Count([]byte(strings.Join(full, "\n") + "\n")); got != want {
		t.Errorf("counted %+v, want %+v", got, want)
	}
	old := []string{asked("01", "AA"), settled("01", "AA", "refused"), asked("01", "AB"), line("05", `"kind":"work-counted"`),
		settled("05", "AB", "allowed once"), asked("06", "AC"), settled("06", "AC", "allowed once"), work("06")}
	want = Tally{Since: first.AddDate(0, 0, 4), Work: 1, Asked: 1, Allowed: 1}
	if got := Count([]byte(strings.Join(old, "\n"))); got != want {
		t.Errorf("an older record: counted %+v, want %+v", got, want)
	}
	if got := Count(nil); got != (Tally{}) {
		t.Errorf("no record: %+v", got)
	}
	for record, want := range map[string]bool{"": false, old[0]: false, old[3]: true, work("01"): true, old[0] + "\n" + work("02"): true} {
		if got := CountsWork([]byte(record)); got != want {
			t.Errorf("does %q count work? %v", record, got)
		}
	}
}

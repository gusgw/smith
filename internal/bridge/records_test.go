package bridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The bridge's record of requests is limited in age and in size, each on
// its own, and only the bridge's account can read it.
func TestTheRecordIsLimitedInAgeAndSize(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "requests.jsonl")
	r := &Records{path: path, maxSize: 1 << 20, maxAge: 90 * 24 * time.Hour, now: func() time.Time { return now }}
	p := &Pending{Code: "AB", Kind: "permission", Summary: "git push"}
	lines := func() []string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}

	r.Add(p, "old")
	now = now.Add(100 * 24 * time.Hour)
	r.Add(p, "new")
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], `"outcome":"new"`) {
		t.Fatalf("after 100 days, a small record holds %q", got)
	}

	r.maxSize = 1000
	for range 50 {
		r.Add(p, "allowed")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > r.maxSize {
		t.Fatalf("the record is %d bytes, over its limit of %d", fi.Size(), r.maxSize)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("the record's mode is %v", fi.Mode().Perm())
	}
}

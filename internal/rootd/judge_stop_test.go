package rootd

import (
	"context"
	"slices"
	"testing"

	"smith/internal/name"
	"smith/internal/units"
)

// An agent whose box stopped by itself can be removed without being stopped
// first. Its judge still runs then, and is stopped before its account goes.
func TestTheJudgeIsStoppedBeforeTheAgentIsRemoved(t *testing.T) {
	r, u, acc := judgeRig(t, "http://192.0.2.7:4000/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	r.restart(t, "alice")
	r.e.Stop(context.Background(), name.BoxUnit("alice")) // by itself
	u.mu.Lock()
	u.calls = nil
	u.mu.Unlock()
	if resp := r.do(t, Request{Op: "remove", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if !slices.Contains(u.calls, "systemctl stop "+units.JudgeUnit("alice")) {
		t.Errorf("the judge was left running: %v", u.calls)
	}
	if !slices.Contains(acc.removed, units.JudgeUser("alice")) {
		t.Errorf("its account was left: %v", acc.removed)
	}
}

// A box that stops as soon as it starts leaves no judge behind it.
func TestTheJudgeOfABoxThatStopsAtOnceIsStopped(t *testing.T) {
	r, u, _ := judgeRig(t, "http://192.0.2.7:4000/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	r.e.dies = true
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); resp.OK {
		t.Fatal("a box that stopped at once was reported as started")
	}
	began := slices.Index(u.calls, judgeStart(u))
	if began < 0 {
		t.Fatal("the judge was not started")
	}
	if !slices.Contains(u.calls[began:], "systemctl stop "+units.JudgeUnit("alice")) {
		t.Errorf("the judge was left running: %v", u.calls[began:])
	}
}

package rootd

import (
	"context"
	"os"
	"slices"
	"testing"

	"smith/internal/name"
	"smith/internal/units"
)

// A box can stop by itself, as when its memory runs out, and the judge
// beside it then still runs. Set to off meanwhile, as the command says, "from
// its next start", the agent is started again. The old judge must be stopped
// by then, or at the latest when the agent is stopped or removed: userdel
// refuses an account with a process running, and the removal then fails.
func TestCheckAJudgeSetToOffWhoseBoxHadStoppedIsStopped(t *testing.T) {
	r, u, _ := judgeRig(t, "http://192.0.2.7:4000/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	r.restart(t, "alice")
	if judgeStart(u) == "" {
		t.Fatal("the judge was not started")
	}
	u.mu.Lock()
	u.calls = nil
	u.mu.Unlock()
	r.do(t, Request{Op: "judge", Agent: "alice", Value: "off"})
	r.e.Stop(context.Background(), name.BoxUnit("alice")) // by itself
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	stop := "systemctl stop " + units.JudgeUnit("alice")
	stopped := func() bool { u.mu.Lock(); defer u.mu.Unlock(); return slices.Contains(u.calls, stop) }
	if !stopped() {
		t.Error("the agent was started without a judge, and its old judge was left running")
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})
	if !stopped() {
		t.Error("the agent was stopped, and its old judge was left running")
	}
	r.do(t, Request{Op: "remove", Agent: "alice"})
	if !stopped() {
		t.Error("the agent was removed, its judge's account with it, and its old judge was never stopped")
	}
}

// Nor may a judge outlive the key that it is no longer given: a key that
// cannot be read at the next start leaves the agent without a judge, as the
// warning says, and not with the one from before.
func TestCheckAnOldJudgeIsStoppedWhenTheNewOneCannotBeSetUp(t *testing.T) {
	r, u, _ := judgeRig(t, "http://192.0.2.7:4000/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	r.restart(t, "alice")
	os.Remove(r.s.Config.Judge.TokenFile)
	u.mu.Lock()
	u.calls = nil
	u.mu.Unlock()
	r.e.Stop(context.Background(), name.BoxUnit("alice"))
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	if !resp.OK || len(resp.Warnings) != 1 {
		t.Fatalf("%+v", resp)
	}
	if !slices.Contains(u.calls, "systemctl stop "+units.JudgeUnit("alice")) {
		t.Errorf("the start warns %q, and the old judge runs on", resp.Warnings[0])
	}
}

// The command that makes an agent can be run again for one that runs, and
// says that all is done. It asks the key holder who it is, before which the
// agent's settings are written afresh. That must not make a later stop
// forget a judge that was set to off and still runs.
func TestCheckAJudgeSetToOffIsStoppedWhateverWasAskedMeanwhile(t *testing.T) {
	r, u, _ := judgeRig(t, "http://192.0.2.7:4000/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	r.restart(t, "alice")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: "off"})
	a, err := r.s.readAgent("alice")
	if err != nil {
		t.Fatal(err)
	}
	// What streamKeyholder does first, for every key holder command.
	if err := r.s.setUpServices(context.Background(), *a); err != nil {
		t.Fatal(err)
	}
	u.mu.Lock()
	u.calls = nil
	u.mu.Unlock()
	r.restart(t, "alice")
	if !slices.Contains(u.calls, "systemctl stop "+units.JudgeUnit("alice")) {
		t.Error("the agent was restarted, as the command that set its judge to off says to do, and the judge runs on")
	}
}

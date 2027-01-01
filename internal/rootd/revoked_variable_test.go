package rootd

import (
	"os"
	"strings"
	"testing"
)

// A program of the owner's is given the granted variables when it starts
// (TestTheProgramIsGivenTheGrantedVariables in cmd/supervisor), and every
// command it runs inherits them from it. So a variable that is revoked, or
// granted, while it runs changes nothing for it until it is started again,
// and the owner is told so. An OpenCode agent's variables are given to each
// command as it starts, and for it the change does apply at once.
func TestAChangeOfAVariableSaysThatTheRunningProgramKeepsWhatItHas(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"infinity"}}})
	if resp := r.do(t, Request{Op: "grant", Agent: "job", Kind: "env", Value: "DEPLOY_KEY=token:forge"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "start", Agent: "job"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	for _, op := range []string{"revoke", "grant"} {
		resp := r.do(t, Request{Op: op, Agent: "job", Kind: "env", Value: "DEPLOY_KEY=token:forge"})
		if !resp.OK || !resp.Changed {
			t.Fatalf("%s: %+v", op, resp)
		}
		if resp.Live || !strings.Contains(strings.Join(resp.Warnings, " "), "until you restart the agent") {
			t.Errorf("the %s of a variable is said to apply now, although the program that runs keeps what it was given at its start: %+v", op, resp)
		}
	}
}

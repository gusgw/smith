package rootd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Where systemd-machined is kept out of home folders, as on Fedora, no
// folder and no hidden file reaches a running box, and the grant says that
// it applies from the next start. A look at the same grant cannot know that,
// and says so.
func TestCheckALookWhereARunningBoxCannotBeChanged(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	for kind, value := range map[string]func(*rig) string{
		"bind": func(r *rig) string { return r.s.DevDir },
		"hide": func(r *rig) string { return filepath.Join(r.folder, "secret.env") },
	} {
		t.Run(kind, func(t *testing.T) {
			r, _, _ := lookRig(t)
			r.must(t, Request{Op: "start", Agent: "alice"})
			r.e.refuseBinds = true
			q := Request{Op: "grant", Agent: "alice", Kind: kind, Value: value(r)}
			look := q
			look.Look = &Look{}
			foretold := r.must(t, look)
			made := r.must(t, q)
			if made.Live || !strings.Contains(strings.Join(foretold.Would, "\n"), "if this machine lets a running box be changed") {
				t.Errorf("the look: at once %v, %q, warnings %q\nthe deed: at once %v, warnings %q", foretold.Live, foretold.Would, foretold.Warnings, made.Live, made.Warnings)
			}
		})
	}
}

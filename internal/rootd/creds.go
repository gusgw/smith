package rootd

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"smith/internal/creds"
	"smith/internal/signing"
)

// ViewFile is the box's view of its grants: what the agent may use and
// whether each is in order, as the host sees it, never a value. It lies
// beside the box's other secrets, where the creds command inside the box
// reads it, and is written at each start and each grant change, as the box
// launcher writes its agent-state/NAME/view/creds.
const ViewFile = "creds"

// writeView writes an agent's view into its box's secrets, if the box has
// them. The root service cannot ask the owner's ssh agent, so an ssh key's
// state is left to the check inside the box.
func (s *Server) writeView(agent string) {
	dir := filepath.Join(s.RunDir, "boxes", agent, "secrets")
	if _, err := os.Stat(dir); err != nil {
		return
	}
	a, err := s.readAgent(agent)
	if err != nil {
		return
	}
	o, err := s.owner(*a)
	if err != nil {
		log.Printf("writing %s's view of its grants: %v", agent, err)
		return
	}
	all, err := s.record(agent).Read()
	if err != nil {
		log.Printf("writing %s's view of its grants: %v", agent, err)
		return
	}
	e := creds.Env{Home: o.Home,
		Read:          func(p string) ([]byte, error) { return readAsOwner(o, p) },
		Exists:        func(p string) bool { _, err := os.Stat(p); return err == nil },
		SigningPublic: func() (string, error) { return signing.PublicLine(s.signingDir(agent)) },
		ClaudeDir:     s.claudeDir(agent)}
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by the root service at %s.\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(&b, "%s: what it may use, as the host recorded it\n", agent)
	for _, g := range all {
		b.WriteString(creds.Check(g.Kind, g.Value, e).Line() + "\n")
	}
	if len(all) == 0 {
		b.WriteString(creds.None + "\n")
	}
	b.WriteString(creds.Footer + "\n")
	b.WriteString("grants:\n")
	for _, g := range all {
		b.WriteString("  " + g.String() + "\n")
	}
	if err := replaceFor(filepath.Join(dir, ViewFile), []byte(b.String()), o.GID); err != nil {
		log.Printf("writing %s's view of its grants: %v", agent, err)
	}
}

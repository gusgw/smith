package cli

import (
	"log"
	"os"
	"testing"
)

// The commands look for their owner's ssh agent in three places, GnuPG's
// agent among them, and remember where that one is. The tests are to find
// none of them, whatever runs on the machine that they run on: its keys are
// not the tests' to ask about, and an agent without the keys that a test
// grants is a problem that the doctor rightly reports.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "no-agents-")
	if err != nil {
		log.Fatal(err)
	}
	os.Setenv("GNUPGHOME", dir)
	os.Setenv("XDG_RUNTIME_DIR", dir)
	os.Unsetenv("SSH_AUTH_SOCK")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

package box

import (
	"strings"
	"testing"
)

// The granted variables are read back from their file as they were
// written: quotes, spaces and line ends inside a value included, and
// comments passed over.
func TestGrantedVariablesAreReadBack(t *testing.T) {
	text := "# Written from the agent's grants; loaded by its shells.\n" +
		"export PLAIN='a value'\n" +
		`export QUOTED='it'\''s here'` + "\n" +
		"export LINES='first\nsecond'\n" +
		"\n" +
		"export EMPTY=''\n" +
		`export EDGES=\''both'\'` + "\n"
	got, err := ParseEnv(text)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"PLAIN=a value", "QUOTED=it's here", "LINES=first\nsecond", "EMPTY=", "EDGES='both'"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Anything in the file that is not a variable in that form is an error,
// so that a supervisor never starts a program with half its variables.
func TestAVariablesFileInAnotherFormIsRefused(t *testing.T) {
	for _, text := range []string{
		"PLAIN='no export'\n",
		"export NAME=unquoted\n",
		"export NAME='never ended\n",
		"export ='no name'\n",
		"export BAD NAME='x'\n",
		"echo something\n",
	} {
		if got, err := ParseEnv(text); err == nil {
			t.Errorf("%q was read as %q", text, got)
		}
	}
}

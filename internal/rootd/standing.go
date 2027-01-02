package rootd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"smith/internal/box"
	"smith/internal/grants"
	"smith/internal/name"
)

// The owner may have standing instructions, which every agent is given at
// every start: the text of one file in the configuration folder, where only
// root writes. An OpenCode agent has them at the end of its standing context
// (standing), and a Claude Code agent in the file in which Claude Code looks
// for an organisation's (prepareClaude). Both lie in a part of the box that
// is root's.

// standingFile is that file.
func (s *Server) standingFile() string {
	if s.Standing != "" {
		return s.Standing
	}
	return filepath.Join(name.ConfigDir(), "standing.md")
}

// maxStanding is the longest text that is given. It is in every request to
// the model, so a longer one is surely a mistake.
const maxStanding = 64 << 10

// ownersWords are the owner's standing instructions, or "" if there are
// none. The file is read as a plain file: where it is a link, the file that
// it leads to may be one that an agent can write, or that holds a secret.
func (s *Server) ownersWords() (string, error) {
	b, err := readPlain(s.standingFile())
	text := strings.TrimSpace(string(b))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case errors.Is(err, unix.ELOOP):
		return "", errors.New("the file is a link, and only a plain file is read")
	case err != nil:
		return "", err
	case len(b) > maxStanding:
		return "", fmt.Errorf("they are longer than %d KiB", maxStanding>>10)
	case !utf8.Valid(b) || strings.ContainsRune(text, 0):
		return "", errors.New("they are not plain text in UTF-8")
	case text == "":
		return "", nil
	}
	return text + "\n", nil
}

// standingHeading goes before the owner's words.
const standingHeading = "# The owner's standing instructions\n\n"

// wordsNotGiven warns that the owner's standing instructions do not reach
// an agent as it starts, or returns "". One that runs a program of the
// owner's has nowhere to be given them, which the guide says, and a warning
// at each start would only tire.
func (s *Server) wordsNotGiven(a Agent, all []grants.Grant) string {
	if a.Program != nil && a.Program.Kind != ClaudeCode {
		return ""
	}
	words, err := s.ownersWords()
	if err != nil {
		return fmt.Sprintf("your standing instructions, %s, are not given to %s: %v", s.standingFile(), a.Name, err)
	}
	covered := slices.ContainsFunc(folders(a, all), func(f folder) bool { return f.path == box.ClaudeManaged || within(f.path, box.ClaudeManaged) })
	if words != "" && a.Program != nil && covered {
		return fmt.Sprintf("your standing instructions, %s, are not given to %s: the machine's own %s, which is granted to it, is there in their place; write them in its CLAUDE.md",
			s.standingFile(), a.Name, box.ClaudeManaged)
	}
	return ""
}

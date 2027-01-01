package bridge

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// What the owner is shown of a request is what the owner decides on, so it
// must be the request's own words, all of them or with what is left out
// said, and nothing in them may change how the rest of the message looks.

// maxShown is the most shown of one command or path, and maxShownAll of all
// of a request's together. A Matrix event holds 65,536 bytes, and a request
// is in it twice, once as HTML, in which a character can take six.
const (
	maxShown    = 2000
	maxShownAll = 4000
	// maxMessage is the most of a request in both forms together, in
	// bytes; beyond it, it goes without HTML.
	maxMessage = 28000
)

// visible writes the characters that show nothing, or that change how
// others show, by their numbers: a line of text can otherwise be made to
// read as another. Tabs and line breaks stay.
func visible(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"):
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n' || r == '\t' || unicode.IsPrint(r):
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, `\u{%x}`, r)
		}
	}
	return b.String()
}

// shown is a command or path for the room, cut to n bytes, with how much is
// left out.
func shown(s string, n int) string {
	s = visible(s)
	if len(s) <= n {
		return s
	}
	cut := strings.TrimSuffix(shorten(s, n), "…")
	return fmt.Sprintf("%s…\n[%d more bytes are not shown]", cut, len(s)-len(cut))
}

// indented is text as an indented block, every line of it.
func indented(s string) string { return "    " + strings.ReplaceAll(s, "\n", "\n    ") }

// exact reports whether a rule can allow exactly this command and no other:
// it is a single command, shown whole, and holds neither * nor ?, for which
// OpenCode's patterns have no escape.
func (r Request) exact() bool {
	return r.Action == "shell" && len(r.Resources) == 1 && !strings.ContainsAny(r.Resources[0], "*?") &&
		shown(r.Resources[0], maxShown) == r.Resources[0]
}

// grantable reports whether the request can be put as one standing
// permission that means only this.
func (r Request) grantable() bool {
	return r.Action != "plan" && len(r.Resources) == 1 && !strings.ContainsAny(r.Resources[0], "*?\n\t") &&
		shown(r.Resources[0], maxShown) == r.Resources[0]
}

// shellQuote quotes a word for a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

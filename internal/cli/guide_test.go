package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"smith/internal/name"
)

// The troubleshooting guide is kept in step with the programs, both ways:
// every problem the doctor can name is in the guide, and every message the
// guide quotes is one a program can still print.

var (
	guideSpace = regexp.MustCompile(`\s+`)
	guideVerb  = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z]`)
	guideQuote = regexp.MustCompile(`"([^"]+)"`)
	// rustBreak is a string carried over a line's end in the key holder.
	rustBreak = regexp.MustCompile(`\\\n\s*`)
)

// minPiece is the shortest piece of a message worth looking for.
const minPiece = 8

func repoFile(parts ...string) string {
	return filepath.Join(append([]string{"..", ".."}, parts...)...)
}

func guideText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(repoFile("docs", "TROUBLESHOOTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	return guideSpace.ReplaceAllString(string(b), " ")
}

// head is the part of a message to look for in the guide: its opening
// words, up to the first value or punctuation mark, or, if a value comes
// first, the longest run of words between values. It is empty for a text
// too short to say what the message is.
func head(text string) string {
	worth := func(s string) bool { return len(s) >= minPiece && strings.Contains(s, " ") }
	parts := guideVerb.Split(strings.TrimLeft(text, " ,;:"), -1)
	h := parts[0]
	if i := strings.IndexAny(h, ";,:"); i >= 0 {
		h = h[:i]
	}
	if h = strings.TrimSpace(h); worth(h) {
		return h
	}
	best := ""
	for _, p := range parts[1:] {
		if p = strings.Trim(p, " ,;:"); len(p) > len(best) {
			best = p
		}
	}
	if worth(best) {
		return best
	}
	return ""
}

// texts returns the string literals in a piece of code, in order, leaving
// out the layouts given to a time's Format.
func texts(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Format" {
				return false
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				if s, err := strconv.Unquote(n.Value); err == nil {
					out = append(out, s)
				}
			}
		}
		return true
	})
	return out
}

// doctorMessages reads the doctor's code for the problems it can name: the
// first argument of each call that makes a problem or a warning, and the
// texts of the functions that word an agent's self-check and ssh filter.
func doctorMessages(t *testing.T) map[string]string {
	t.Helper()
	makers := map[string]bool{"problem": true, "warning": true, "trouble": true}
	wording := map[string]bool{"selfCheckText": true, "sshProblem": true}
	out := map[string]string{}
	for _, file := range []string{repoFile("internal", "doctor", "doctor.go"), "doctor.go", "cli.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if wording[n.Name.Name] {
					for _, s := range texts(n.Body) {
						if h := head(s); h != "" {
							out[h] = s
						}
					}
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && makers[id.Name] && len(n.Args) > 0 {
					for _, s := range texts(n.Args[0]) {
						if h := head(s); h != "" {
							out[h] = s
							break
						}
					}
				}
			}
			return true
		})
	}
	return out
}

func TestTheGuideCoversEveryProblemTheDoctorNames(t *testing.T) {
	guide := guideText(t)
	found := doctorMessages(t)
	if len(found) < 25 {
		t.Fatalf("only %d of the doctor's messages were found in its code: %v", len(found), found)
	}
	for h, whole := range found {
		if !strings.Contains(guide, h) {
			t.Errorf("the troubleshooting guide does not have %q, from the doctor's message %q", h, whole)
		}
	}
}

// programText is the text of every program, as one line: the Go programs'
// and the key holder's.
func programText(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	for _, dir := range []string{repoFile("cmd"), repoFile("internal"), repoFile("matrix", "keyholder", "src")} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			isGo := strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
			if !isGo && !strings.HasSuffix(path, ".rs") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			all.WriteString(rustBreak.ReplaceAllString(string(b), ""))
			all.WriteString("\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return guideSpace.ReplaceAllString(all.String(), " ")
}

func TestEveryMessageTheGuideQuotesIsStillPrinted(t *testing.T) {
	guide, programs := guideText(t), programText(t)
	// What stands for a value in a quotation: the guide's mark for words
	// left out, the command's name, and the name of the guide's agent.
	value := regexp.MustCompile(`…|\b` + regexp.QuoteMeta(name.Command()) + `\b|\bhelper\b`)
	quotes := guideQuote.FindAllStringSubmatch(guide, -1)
	if len(quotes) < 60 {
		t.Fatalf("only %d quotations were found in the guide", len(quotes))
	}
	for _, q := range quotes {
		for _, piece := range value.Split(q[1], -1) {
			if piece = strings.TrimSpace(piece); len(piece) < minPiece {
				continue
			}
			if !strings.Contains(programs, piece) {
				t.Errorf("the guide quotes %q, but no program has %q", q[1], piece)
			}
		}
	}
}

package box

import (
	"fmt"
	"strings"
)

// ParseEnv reads the file of granted variables, EnvFile, as the root
// service writes it for the box's shells to load: comment lines, and lines
// of the form
//
//	export NAME='value'
//	export OTHER='it'\''s quoted'
//
// in which a quote inside the value is written as the second line has it,
// and a value may run over several lines. It returns each as NAME=value,
// in the file's order. A supervisor that starts a program without a shell
// reads the variables this way, since nothing else would load them.
func ParseEnv(text string) ([]string, error) {
	var out []string
	for i := 0; i < len(text); {
		switch {
		case text[i] == '\n' || text[i] == ' ' || text[i] == '\t':
			i++
			continue
		case text[i] == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
			continue
		case !strings.HasPrefix(text[i:], "export "):
			return nil, fmt.Errorf("the variables' file has a line that sets no variable: %q", line(text[i:]))
		}
		i += len("export ")
		eq := strings.IndexByte(text[i:], '=')
		if eq <= 0 || strings.ContainsAny(text[i:i+eq], " \t\n'") {
			return nil, fmt.Errorf("the variables' file has a line without a name: %q", line(text[i:]))
		}
		name := text[i : i+eq]
		i += eq + 1
		var value strings.Builder
		for i < len(text) && text[i] != '\n' {
			switch {
			case text[i] == '\'':
				end := strings.IndexByte(text[i+1:], '\'')
				if end < 0 {
					return nil, fmt.Errorf("the variables' file ends inside the value of %s", name)
				}
				value.WriteString(text[i+1 : i+1+end])
				i += end + 2
			case strings.HasPrefix(text[i:], `\'`):
				value.WriteByte('\'')
				i += 2
			default:
				return nil, fmt.Errorf("the variables' file gives %s a value that is not quoted", name)
			}
		}
		out = append(out, name+"="+value.String())
	}
	return out, nil
}

// line is the first line of a text, for a message.
func line(text string) string {
	l, _, _ := strings.Cut(text, "\n")
	if len(l) > 60 {
		l = l[:60] + "…"
	}
	return l
}

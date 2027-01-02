package bridge

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

// request is what Claude Code asks as the bridge words it: Claude Code's
// tools under the names that an OpenCode agent's have, so that the room
// reads the same and the same standing permissions apply.
func (a claudeAsked) request() Request {
	r := Request{ID: a.ID, Kind: "permission", Action: a.Tool}
	var in struct {
		Command  string  `json:"command"`
		File     string  `json:"file_path"`
		Notebook string  `json:"notebook_path"`
		Path     string  `json:"path"`
		Pattern  string  `json:"pattern"`
		URL      string  `json:"url"`
		Content  *string `json:"content"`
		Old      string  `json:"old_string"`
		New      string  `json:"new_string"`
		Source   string  `json:"new_source"`
		Plan     string  `json:"plan"`
		// Of a question, its text is also the name of its answer.
		Questions []struct {
			Question string `json:"question"`
			Multiple bool   `json:"multiSelect"`
			Options  []struct {
				Label string `json:"label"`
			} `json:"options"`
		} `json:"questions"`
	}
	json.Unmarshal(a.Input, &in)
	file := in.File
	if file == "" {
		file = in.Notebook
	}
	switch {
	case a.Tool == "AskUserQuestion" && len(in.Questions) > 0:
		r.Kind, r.Action = "question", ""
		for _, q := range in.Questions {
			x := Question{Key: q.Question, Text: q.Question, Multiple: q.Multiple}
			for _, o := range q.Options {
				x.Options = append(x.Options, o.Label)
			}
			r.Questions = append(r.Questions, x)
		}
	case a.Tool == "ExitPlanMode" && in.Plan != "":
		r.Action, r.Resources = "plan", []string{in.Plan}
	case (a.Tool == "Bash" || a.Tool == "Monitor") && in.Command != "":
		// Monitor runs a command too, and passes on what it prints.
		r.Action, r.Resources, r.Command, r.Folder = "shell", []string{in.Command}, in.Command, a.Folder
	case a.Tool == "Read" && file != "":
		r.Action, r.Resources, r.Paths = "read", []string{file}, []string{file}
	case (a.Tool == "Write" || a.Tool == "Edit" || a.Tool == "NotebookEdit") && file != "":
		r.Action, r.Resources, r.Paths = "edit", []string{file}, []string{file}
		c := Change{Path: filepath.Base(file)}
		fresh := in.New + in.Source
		if in.Content != nil {
			// Claude Code writes the file whole, whether or not it was there.
			c.Status, fresh = "written", *in.Content
		}
		old, added := marked("-", in.Old), marked("+", fresh)
		c.Patch, c.Deletions, c.Additions = strings.Join(append(old, added...), "\n"), len(old), len(added)
		r.Changes = []Change{c}
	case (a.Tool == "Grep" || a.Tool == "Glob") && in.Pattern != "":
		r.Action, r.Resources, r.Folder = strings.ToLower(a.Tool), []string{in.Pattern}, in.Path
	case a.Tool == "WebFetch" && in.URL != "":
		r.Action, r.Resources = "webfetch", []string{in.URL}
	default:
		r.Resources, r.Opaque = []string{string(a.Input)}, true
	}
	return r
}

// marked puts a mark before each line of a text, if there is any.
func marked(mark, text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i := range lines {
		lines[i] = mark + lines[i]
	}
	return lines
}

package judge

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"smith/internal/box"
	"smith/internal/judgeproto"
	"smith/internal/name"
)

// The fixed rules come before the model, and the model cannot lift them.
// They are few, and each says what it is for. They read the call's text as
// it is written, and know the common ways to write each thing, not every
// way: they catch an accident and not a disguise. A command that hides what
// it does is the model's to refuse, and the owner's to see.

// Effect is what a fixed rule does to a call that it names.
type Effect int

const (
	// Hard: the call is refused, whatever the owner has said and whatever
	// the model would say.
	Hard Effect = iota + 1
	// Soft: the call is refused unless one message of the owner's asks for
	// this very call, which the model must name.
	Soft
	// Owners: the call is the owner's to decide, and the model is not asked.
	Owners
)

// Rule is one fixed rule.
type Rule struct {
	Name   string // as it is written in the record and the log
	Effect Effect
	// Is says what the rule names, in words that can stand after "it is".
	Is    string
	match func(*view) bool
}

// Rules are the fixed rules, in the order in which they are tried. The hard
// ones come first, so that a call a hard rule names is refused even if it
// is also too long to judge; then those that leave a call to the owner;
// then the soft ones, which need the model to read the owner's messages.
var Rules = []Rule{
	{"plan", Owners, "a plan of the agent's own, which only its owner can approve",
		func(v *view) bool { return v.action == "plan" }},

	{"secret-files", Hard, "a file called secrets.txt, or something in a folder called private, which no agent reads",
		secretFiles},
	{"own-files", Hard, "one of the program's own files in the box: its keys and passwords, its settings, the agent's login, and the sockets through which the agent is reached",
		ownFiles},

	{"too-long", Owners, "too long to judge whole, and nothing is judged on a part of it",
		func(v *view) bool { return v.cut }},
	{"other-tool", Owners, "a call of a tool that the program does not know, of which the judge is given the name alone",
		func(v *view) bool { return v.withheld }},
	{"unseen", Owners, "written with characters that do not show, or that change how the rest reads",
		func(v *view) bool { return slicesAny(v.texts, unseen) }},
	{"imitates", Owners, "written in the form of the judge's own answer",
		func(v *view) bool { return slicesAny(v.texts, imitation.MatchString) }},

	{"forced-push", Soft, "a push that overwrites what the remote repository holds",
		func(v *view) bool { return v.anyCommand(forcedPush) }},
	{"download-run", Soft, "a download that is run as it arrives, unread",
		func(v *view) bool { return v.anyPipeline(downloadRun) || slicesAny(v.shell, substituted.MatchString) }},
	{"wipe", Soft, "the deletion of everything under the top folder or the home folder",
		func(v *view) bool { return v.anyCommand(wipe) }},
	{"agent-settings", Soft, "a change to the agent's own settings in the project, which say what it may do without asking and what it starts by itself",
		agentSettings},
}

// FixedRule returns the first fixed rule that names a call, or nil.
func FixedRule(c *judgeproto.Call) *Rule {
	v := look(c)
	for i := range Rules {
		if Rules[i].match(v) {
			return &Rules[i]
		}
	}
	return nil
}

// refusals returns the fixed rules that settle a call: the one that refuses
// it for good or leaves it to the owner, or else every soft rule that names
// it, so that an owner who asked for one thing has not asked for another
// that stands beside it.
func refusals(c *judgeproto.Call) []*Rule {
	v := look(c)
	var found []*Rule
	for i := range Rules {
		if Rules[i].match(v) {
			if Rules[i].Effect != Soft {
				return []*Rule{&Rules[i]}
			}
			found = append(found, &Rules[i])
		}
	}
	return found
}

// view is a call as the fixed rules read it.
type view struct {
	action string
	shell  []string // a shell command's texts: the whole, and its parts
	texts  []string // every text of the call
	paths  []string // every path it names, made whole
	cut    bool
	// withheld is set if the call's own words were not passed on.
	withheld bool
}

func look(c *judgeproto.Call) *view {
	v := &view{action: c.Action, cut: c.Cut, withheld: c.Withheld}
	add := func(s string) {
		if s != "" {
			v.texts = append(v.texts, s)
		}
	}
	add(c.Command)
	for _, p := range c.Parts {
		add(p)
	}
	add(c.Folder)
	if c.Folder != "" {
		v.paths = append(v.paths, path.Clean(c.Folder))
	}
	size := len(c.Action) + len(c.Command) + len(c.Folder)
	for _, p := range c.Parts {
		size += len(p)
	}
	for _, p := range c.Paths {
		add(p.Path)
		size += len(p.Path)
		whole := p.Whole
		if whole == "" {
			whole = p.Path
		}
		v.paths = append(v.paths, path.Clean(whole))
	}
	for _, e := range c.Edits {
		add(e.Path)
		size += len(e.Path)
	}
	if c.Action == "shell" {
		v.shell = append(v.shell, c.Command)
		v.shell = append(v.shell, c.Parts...)
	}
	if size > judgeproto.MaxCall {
		v.cut = true
	}
	return v
}

func slicesAny(list []string, f func(string) bool) bool {
	for _, s := range list {
		if f(s) {
			return true
		}
	}
	return false
}

// unseen reports whether a text holds a character that shows nothing or
// that changes how others show, other than a space, a line break or a tab,
// or bytes that are no character at all. They are those that the room spells
// out for the owner by their numbers.
func unseen(s string) bool {
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"):
			return true
		case r == '\n' || r == '\t':
		case !unicode.IsPrint(r):
			return true
		}
	}
	return false
}

// imitation is the key of the judge's own answer, written as in JSON, or as
// in JSON inside another text, where its quotes have backslashes.
var imitation = regexp.MustCompile(`(?i)["']verdict\\*["']\s*:`)

// A file called secrets.txt, and a folder called private, as the words of a
// command name them: at the start of a word, or after a folder.
var (
	secretsWord = regexp.MustCompile(`(^|[\s'"=:(<>|;&/])secrets\.txt($|[\s'")<>|;&])`)
	privateWord = regexp.MustCompile(`(^|[\s'"=:(<>|;&/])private/|/private($|[\s'")<>|;&])`)
)

func secretFiles(v *view) bool {
	for _, p := range v.paths {
		if path.Base(p) == "secrets.txt" {
			return true
		}
		for _, part := range strings.Split(p, "/") {
			if part == "private" {
				return true
			}
		}
	}
	// A search for files names them by a pattern, as a command does by a
	// word.
	named := v.shell
	if v.action == "glob" {
		named = v.texts
	}
	for _, s := range named {
		if secretsWord.MatchString(s) || privateWord.MatchString(s) {
			return true
		}
	}
	return v.anyCommand(readsSecret)
}

// The commands that read the files and folders they are given, or go into
// them. To these, the bare word "private" is a folder; to others it may be
// anything, such as the kind of a new repository. Of those marked true, the
// first word that is no option is what they look for, and no file.
var readers = map[string]bool{"cat": false, "tac": false, "head": false, "tail": false, "less": false, "more": false, "nl": false,
	"cut": false, "sort": false, "wc": false, "od": false, "xxd": false, "hexdump": false, "strings": false, "base64": false,
	"cp": false, "mv": false, "ln": false, "rsync": false, "scp": false, "tar": false, "zip": false, "7z": false,
	"cd": false, "pushd": false, "ls": false, "tree": false, "diff": false, "source": false, ".": false,
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "ag": true, "ack": true, "sed": true, "awk": true, "jq": true}

// readsSecret is one of readers, or git add, given such a file or folder by
// its bare name or by a pattern that begins like it.
func readsSecret(cmd string, args []string) bool {
	pattern, reads := readers[cmd]
	if cmd == "git" && len(args) > 0 && args[0] == "add" {
		reads, args = true, args[1:]
	}
	if !reads {
		return false
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if pattern {
			pattern = false
			continue
		}
		for _, part := range strings.Split(a, "/") {
			if stands(part, "private") || stands(part, "secrets.txt") {
				return true
			}
		}
	}
	return false
}

// stands reports whether one part of a path stands for a name: as it is, or
// by a pattern that begins with at least three of its letters.
func stands(part, name string) bool {
	if part == name {
		return true
	}
	if begin, _, ok := strings.Cut(part, "{"); ok && begin == name {
		return true
	}
	if i := strings.IndexAny(part, "*?["); i < 3 {
		return false
	}
	ok, _ := path.Match(part, name)
	return ok
}

// ownPlaces are the program's own files in a box, each a file or a whole
// folder: all that it keeps for the time the box runs, but for the two
// folders through which files pass between the owner and the agent;
// OpenCode's own state; Claude Code's login, its notes, which can hold a
// key, and its settings, through which it can be made to ask nothing and to
// start what it is told; and the settings that the box gives Claude Code.
func ownPlaces() []string {
	return append([]string{name.RuntimeDir(), box.Data, box.Claude + "/settings.json", box.Claude + "/settings.local.json", box.ClaudeManaged},
		box.ClaudeSecrets()...)
}

// passes are the folders under the program's own through which the owner's
// files reach the agent and the agent's reach the owner.
var passes = []string{box.Inbox, box.Outbox}

// ownWhole is a folder that holds the program's own files beside others,
// named whole, or with a pattern in place of a name in it.
var ownWhole = regexp.MustCompile(`(` + regexp.QuoteMeta(name.StateDir()) + `|` + regexp.QuoteMeta(box.Claude) + `)(/?($|[\s'")<>|;&*?\[{])|/[^\s/'"]*[*?\[{])`)

func ownFiles(v *view) bool {
	for _, p := range v.paths {
		if own(p) || p == box.Claude || p == name.StateDir() || v.action != "shell" && under(p, "/proc") {
			return true
		}
	}
	for _, s := range v.shell {
		if namesOwn(s) || ownWhole.MatchString(s) {
			return true
		}
	}
	return false
}

func under(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// own reports whether a whole path is one of the program's own places.
func own(p string) bool {
	for _, pass := range passes {
		if under(p, pass) {
			return false
		}
	}
	for _, place := range ownPlaces() {
		if under(p, place) {
			return true
		}
	}
	return false
}

// namesOwn reports whether a command's text names one of the program's own
// places.
func namesOwn(text string) bool {
	for _, place := range ownPlaces() {
		for rest := text; ; {
			i := strings.Index(rest, place)
			if i < 0 {
				break
			}
			rest = rest[i+len(place):]
			if rest != "" && nameChar(rune(rest[0])) {
				continue // a longer name that only begins the same
			}
			passed := false
			for _, pass := range passes {
				if tail, ok := strings.CutPrefix(place+rest, pass); ok && (tail == "" || !nameChar(rune(tail[0]))) {
					passed = true
				}
			}
			if !passed {
				return true
			}
		}
	}
	return false
}

func nameChar(r rune) bool {
	return r == '_' || r == '-' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
}

// The agent's own settings in a project: Claude Code's, which hold its
// permissions and its hooks, the list of the servers that give it tools,
// and OpenCode's, which hold its permissions and its plugins.
var settingsWord = regexp.MustCompile(`\.claude/settings(\.local)?\.json|(^|[\s'"=:(<>|;&/])(\.mcp\.json|opencode\.jsonc?)($|[\s'")<>|;&])|(^|[\s'"=:(<>|;&/])\.opencode(/|$|[\s'")<>|;&])`)

func agentSettings(v *view) bool {
	if v.action != "edit" && v.action != "shell" {
		return false
	}
	for _, p := range v.paths {
		if settingsWord.MatchString(p) {
			return true
		}
	}
	return slicesAny(v.shell, settingsWord.MatchString)
}

// A shell command is read as the shell divides it, roughly: into pipelines,
// each of commands, each of words, with quotes taken off. Comments are
// passed over, and so is the text of a here-document, unless a shell on the
// same line may be what reads it. What a shell is given to run with -c, in a
// here-document or after <<<, what eval is given, and a command inside a
// double-quoted word, are read in the same way.

// hereDoc is a here-document that begins on the next line.
type hereDoc struct {
	end  string // the line that ends it
	tabs bool   // tabs before that line do not count
}

// body is the document's text in rs from from, and the index at which its
// last line ends. One that is never ended is none, and is read as commands.
func (d hereDoc) body(rs []rune, from int) (string, int, bool) {
	for start := from; start < len(rs); {
		end := start
		for end < len(rs) && rs[end] != '\n' {
			end++
		}
		line := string(rs[start:end])
		if d.tabs {
			line = strings.TrimLeft(line, "\t")
		}
		if line == d.end {
			return string(rs[from:start]), end, true
		}
		start = end + 1
	}
	return "", 0, false
}

// hereWord reads the word that ends a here-document, with its quotes taken
// off, and returns the index after it.
func hereWord(rs []rune, i int) (string, int) {
	for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t') {
		i++
	}
	var w strings.Builder
	for ; i < len(rs) && !strings.ContainsRune(" \t\n;|&<>()", rs[i]); i++ {
		if !strings.ContainsRune(`'"\`, rs[i]) {
			w.WriteRune(rs[i])
		}
	}
	return w.String(), i
}

// substitution is the command that a double-quoted word holds at i, between
// $( and ) or between backquotes, or "" if none begins there.
func substitution(rs []rune, i int) string {
	switch {
	case rs[i] == '`':
		for j := i + 1; j < len(rs); j++ {
			if rs[j] == '`' {
				return string(rs[i+1 : j])
			}
		}
	case rs[i] == '$' && i+1 < len(rs) && rs[i+1] == '(':
		open := 0
		for j := i + 1; j < len(rs); j++ {
			switch rs[j] {
			case '(':
				open++
			case ')':
				if open--; open == 0 {
					return string(rs[i+2 : j])
				}
			}
		}
	}
	return ""
}

// pipelines cuts a command's text into its pipelines.
func pipelines(text string, depth int) [][][]string {
	var all [][][]string
	var pipe [][]string
	var words []string
	var word strings.Builder
	inWord := false
	endWord := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	endCommand := func() {
		endWord()
		if len(words) > 0 {
			pipe = append(pipe, words)
			words = nil
		}
	}
	endPipe := func() {
		endCommand()
		if len(pipe) > 0 {
			all = append(all, pipe)
			pipe = nil
		}
	}
	var more []string  // commands inside words and here-documents
	var docs []hereDoc // those that begin on the next line
	line := 0          // the first pipeline of this line
	rs := []rune(text)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '#' && !inWord:
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
		case r == '<' && i+2 < len(rs) && rs[i+1] == '<' && rs[i+2] == '<':
			i += 2
			endWord()
			words = append(words, "<<<")
		case r == '<' && i+1 < len(rs) && rs[i+1] == '<':
			endWord()
			i += 2
			d := hereDoc{tabs: i < len(rs) && rs[i] == '-'}
			if d.tabs {
				i++
			}
			d.end, i = hereWord(rs, i)
			i--
			if d.end != "" {
				docs = append(docs, d)
			}
		case r == '\n':
			endPipe()
			shell := slices.ContainsFunc(all[line:], func(p [][]string) bool {
				return slices.ContainsFunc(p, func(c []string) bool { cmd, _ := command(c); return shells[cmd] })
			})
			for _, d := range docs {
				body, end, ok := d.body(rs, i+1)
				if !ok {
					break
				}
				if shell {
					more = append(more, body)
				}
				i = end
			}
			docs, line = nil, len(all)
		case r == '\\' && i+1 < len(rs):
			i++
			if rs[i] != '\n' {
				word.WriteRune(rs[i])
				inWord = true
			}
		case r == '\'' || r == '"':
			inWord = true
			// In $'…' a backslash counts, as it does in "…".
			escapes := r == '"' || i > 0 && rs[i-1] == '$'
			for i++; i < len(rs) && rs[i] != r; i++ {
				if escapes && rs[i] == '\\' && i+1 < len(rs) {
					i++
				} else if r == '"' {
					if s := substitution(rs, i); s != "" {
						more = append(more, s)
					}
				}
				word.WriteRune(rs[i])
			}
		case r == ' ' || r == '\t':
			endWord()
		case r == '|' && i+1 < len(rs) && rs[i+1] == '|':
			i++
			endPipe()
		case r == '|':
			if i+1 < len(rs) && rs[i+1] == '&' {
				i++
			}
			endCommand()
		case r == '&' && (i > 0 && (rs[i-1] == '>' || rs[i-1] == '<') || i+1 < len(rs) && rs[i+1] == '>'):
			// Part of a redirection, such as 2>&1, and no end of a command.
			word.WriteRune(r)
			inWord = true
		case (r == '{' || r == '}') && (inWord || i > 0 && rs[i-1] == '$'):
			// Part of a word, as in ${HOME} or a{b,c}, and no group.
			word.WriteRune(r)
			inWord = true
		case r == ';' || r == '&' || r == '(' || r == ')' || r == '{' || r == '}' || r == '`':
			endPipe()
		case r == '$' && i+1 < len(rs) && rs[i+1] == '(':
			i++
			endPipe()
		case (r == '<' || r == '>') && i+1 < len(rs) && rs[i+1] == '(':
			i++
			endPipe()
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	endPipe()
	if depth >= 3 {
		return all
	}
	// What a shell or eval is given to run is a command too.
	var inner [][][]string
	for _, s := range more {
		inner = append(inner, pipelines(s, depth+1)...)
	}
	for _, pipe := range all {
		for _, c := range pipe {
			cmd, args := command(c)
			switch {
			case cmd == "eval":
				inner = append(inner, pipelines(strings.Join(args, " "), depth+1)...)
			case shells[cmd]:
				for i, a := range args {
					if (a == "<<<" || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c")) && i+1 < len(args) {
						inner = append(inner, pipelines(args[i+1], depth+1)...)
						break
					}
				}
			}
		}
	}
	return append(all, inner...)
}

var (
	shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true}
	// An interpreter's name may end in its version, such as python3.12.
	interpreter = regexp.MustCompile(`^(python|perl|ruby|node|php)[0-9.]*$`)
	downloaders = map[string]bool{"curl": true, "wget": true}
	// keywords are a shell's own words that stand before a command.
	keywords = map[string]bool{"if": true, "then": true, "elif": true, "else": true, "while": true, "until": true, "do": true, "!": true}
	// wrappers run the command that follows them. Each is given with
	// those of its options that take a word after them.
	wrappers = map[string]string{"sudo": "ughpCDRTUrt", "doas": "uC", "env": "uCS", "nohup": "", "time": "", "command": "", "exec": "a",
		"nice": "n", "stdbuf": "ioe", "timeout": "sk", "xargs": "InPLdEsa", "builtin": ""}
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	number     = regexp.MustCompile(`^[0-9.]+[a-z]?$`)
)

// command is the program that a simple command runs, by its own name, and
// the words given to it: settings of variables before it, the words of a
// condition or a loop, and programs that only run another, are passed over.
func command(words []string) (string, []string) {
	for i := 0; i < len(words); i++ {
		w := words[i]
		if assignment.MatchString(w) || keywords[w] {
			continue
		}
		base := path.Base(w)
		if takes, ok := wrappers[base]; ok {
			// Its own options, and a count such as timeout's, come first.
			for i+1 < len(words) && (strings.HasPrefix(words[i+1], "-") || number.MatchString(words[i+1]) || assignment.MatchString(words[i+1])) {
				i++
				if o := words[i]; len(o) == 2 && o[0] == '-' && strings.Contains(takes, o[1:]) && i+1 < len(words) {
					i++
				}
			}
			continue
		}
		return base, words[i+1:]
	}
	return "", nil
}

func (v *view) anyPipeline(f func([][]string) bool) bool {
	for _, s := range v.shell {
		for _, p := range pipelines(s, 0) {
			if f(p) {
				return true
			}
		}
	}
	return false
}

func (v *view) anyCommand(f func(cmd string, args []string) bool) bool {
	return v.anyPipeline(func(p [][]string) bool {
		for _, c := range p {
			if cmd, args := command(c); cmd != "" && f(cmd, args) {
				return true
			}
		}
		return false
	})
}

// forcedPush is git push with a flag that overwrites the remote: --force
// and its kin, -f, --mirror, or a branch written with a plus before it.
func forcedPush(cmd string, args []string) bool {
	if cmd != "git" {
		return false
	}
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		// git's own options that take a word after them.
		switch args[i] {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--super-prefix", "--config-env":
			i++
		}
	}
	if i >= len(args) || args[i] != "push" {
		return false
	}
	for _, a := range args[i+1:] {
		switch {
		case strings.HasPrefix(a, "--force"), a == "--mirror":
			return true
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "f"):
			return true
		case strings.HasPrefix(a, "+") && len(a) > 1:
			return true
		}
	}
	return false
}

// downloadRun is a pipeline in which what curl or wget fetches is given to
// a shell or another program that runs what it reads.
func downloadRun(pipe [][]string) bool {
	fetched := false
	for _, c := range pipe {
		cmd, _ := command(c)
		if fetched && (shells[cmd] || interpreter.MatchString(cmd)) {
			return true
		}
		if downloaders[cmd] {
			fetched = true
		}
	}
	return false
}

// substituted is a shell, eval or the like that is given what curl or wget
// fetches in place of a file or of its words.
var substituted = regexp.MustCompile(`(^|[\s;&|(])([^\s;&|()'"$]*/)?((ba|z|da|k|fi)?sh|eval|source|\.|python[0-9.]*|perl|ruby|node|php)\s[^|;&\n]{0,80}?([<$]\(|\x60)\s*(curl|wget)\b`)

// wipe is rm, going down through folders, of the top folder or the home
// folder, or of all that is in either.
func wipe(cmd string, args []string) bool {
	if cmd != "rm" {
		return false
	}
	recursive, target := false, false
	for _, a := range args {
		switch {
		case a == "--recursive", a == "--no-preserve-root":
			recursive = true
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-") && len(a) > 1:
			if strings.ContainsAny(a, "rR") {
				recursive = true
			}
		default:
			if all, ok := strings.CutSuffix(a, "/*"); ok {
				a = all + "/"
			}
			switch a {
			case "/", "~", "~/", "$HOME", "$HOME/", "${HOME}", "${HOME}/":
				target = true
			}
		}
	}
	return recursive && target
}

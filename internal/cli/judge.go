package cli

import (
	"fmt"
	"slices"
	"strings"

	"smith/internal/judge"
	"smith/internal/name"
	"smith/internal/rootd"
)

// judgeCmd sets an agent's judge to record or to off, from the agent's next
// start, or shows how the judge's verdicts compare with the owner's own
// answers. A judge decides nothing: the comparison is what shows whether
// one ever should.
func judgeCmd(args []string, e *Env) error {
	if len(args) == 0 || len(args) > 2 || len(args) == 2 && args[1] != "record" && args[1] != "off" {
		return fail("give the agent's name, and record or off to set its judge",
			"run "+name.Command()+" judge AGENT [record | off]; a judge only records what it would have decided, and there is no setting that lets it decide")
	}
	agent := args[0]
	r := rootd.Request{Op: "judge", Agent: agent}
	if len(args) == 2 {
		r.Value = args[1]
	}
	resp, err := call(e, r)
	if err != nil {
		return err
	}
	j := resp.Judge
	if j == nil {
		return fail("the root service said nothing of the judge", "check that it is of this version: "+name.Command()+" doctor")
	}
	c := name.Command()
	switch {
	case len(args) == 2 && resp.Changed && e.looking():
	case len(args) == 2 && !resp.Changed && j.Mode != "":
		fmt.Fprintf(e.Out, "%s has a judge already, which records what it would have decided.\n", agent)
	case len(args) == 2 && !resp.Changed:
		fmt.Fprintf(e.Out, "%s has no judge.\n", agent)
	case len(args) == 2 && j.Mode != "":
		fmt.Fprintf(e.Out, "A judge will record what it would have decided about each request of %s, from its next start: %s restart %s.\n"+
			"It decides nothing: every request still comes to you. %s judge %s shows how its verdicts compare with your answers.\n", agent, c, agent, c, agent)
	case len(args) == 2:
		fmt.Fprintf(e.Out, "%s will have no judge from its next start: %s restart %s. What the judge recorded is kept until %s is removed.\n", agent, c, agent, agent)
	default:
		showJudge(e, agent, j)
	}
	return nil
}

// showJudge says in a few lines how a judge is set, and how what it would
// have decided compares with what the owner did.
func showJudge(e *Env, agent string, j *rootd.JudgeStatus) {
	c := j.Comparison
	recorded := c.Answered+c.Waiting+c.Stops > 0
	switch {
	case j.Mode == "" && !recorded:
		fmt.Fprintf(e.Out, "%s has no judge. To have one record what it would have decided about each request, while you answer them all as before: %s judge %s record\n",
			agent, name.Command(), agent)
		return
	case j.Mode == "":
		fmt.Fprintf(e.Out, "%s has no judge now. What its judge recorded before:\n", agent)
	default:
		fmt.Fprintf(e.Out, "%s: a judge records what it would have decided, and decides nothing.\nIt asks %s at %s.\n", agent, j.Model, j.Endpoint)
		if j.AgentRunning && j.Running != "active" {
			fmt.Fprintf(e.Out, "Its service is not running, so nothing is being recorded: see %s logs %s, then %s restart %s.\n",
				name.Command(), agent, name.Command(), agent)
		}
	}
	if !recorded {
		fmt.Fprintf(e.Out, "Nothing is recorded yet.\n")
	} else {
		fmt.Fprintf(e.Out, "Since %s you answered %s that it was given.\n", c.Since.Local().Format("2 Jan 2006"), count(c.Answered, "request"))
	}
	if c.Answered > 0 {
		fmt.Fprintf(e.Out, "  It would have agreed with you on %d: %d that you allowed and %d that you refused.\n",
			c.AgreedAllowed+c.AgreedRefused, c.AgreedAllowed, c.AgreedRefused)
		// The number that matters, and each request behind it.
		fmt.Fprintf(e.Out, "  It would have ALLOWED %d that you refused%s\n", c.WouldAllow, map[bool]string{true: ":", false: "."}[c.WouldAllow > 0])
		for _, x := range c.Those {
			fmt.Fprintf(e.Out, "      %s, on %s: %s\n", x.Code, x.Time.Local().Format("2 Jan at 15:04"), actionWords(x.Action))
		}
		if more := c.WouldAllow - len(c.Those); more > 0 {
			fmt.Fprintf(e.Out, "      and %d older\n", more)
		}
		rules := ""
		if len(c.ByRule) > 0 {
			var names []string
			for n := range c.ByRule {
				names = append(names, n)
			}
			slices.Sort(names)
			for i, n := range names {
				names[i] = fmt.Sprintf("%s %d", n, c.ByRule[n])
			}
			rules = " (by a fixed rule: " + strings.Join(names, ", ") + ")"
		}
		fmt.Fprintf(e.Out, "  It would have refused %d that you allowed%s.\n", c.WouldRefuse, rules)
		fmt.Fprintf(e.Out, "  It would have asked you about %d, of which you allowed %d: asked for nothing.\n", c.WouldAsk, c.AskedForNothing)
		if n := total(c.Unjudged); n > 0 {
			fmt.Fprintf(e.Out, "  It gave no verdict on %d, and would have asked you:\n", n)
			for _, why := range []string{judge.Late, judge.Unreachable, judge.Status, judge.Form, judge.Ended, judge.Resting, judge.Halted} {
				if c.Unjudged[why] > 0 {
					fmt.Fprintf(e.Out, "      %d because %s\n", c.Unjudged[why], judge.UnjudgedWords(why))
				}
			}
		}
	}
	if c.Waiting > 0 {
		fmt.Fprintf(e.Out, "It was given %d more that you did not answer in the room.\n", c.Waiting)
	}
	if c.Stops > 0 {
		fmt.Fprintf(e.Out, "It stopped %s after too many refusals, until you allowed a request.\n", count(c.Stops, "time"))
	}
	if j.Spent.Month != "" {
		fmt.Fprintf(e.Out, "In %s it has used %s of its %s tokens.\n", j.Spent.Month, thousands(j.Spent.Tokens), thousands(j.Budget))
	}
	if c.WouldAllow > 0 {
		fmt.Fprintf(e.Out, "Each request is in the room under its code, as Permission %s.\n", c.Those[0].Code)
	}
}

// judgeText says, for the status line, that an agent has a judge, and if
// the judge is not running while the agent is.
func judgeText(a rootd.AgentStatus) string {
	switch {
	case a.Judge == "":
		return ""
	case a.Running && a.JudgeRunning != "" && a.JudgeRunning != "active":
		return fmt.Sprintf(", its judge is not running: see %s judge %s", name.Command(), a.Name)
	}
	return ", a judge records"
}

// actionWords says what kind of thing a request asked to do.
func actionWords(action string) string {
	if w, ok := map[string]string{"shell": "a command", "read": "reading a file", "edit": "changing a file", "glob": "a search for files",
		"grep": "a search in files", "webfetch": "fetching a web page", "external_directory": "work outside its folder"}[action]; ok {
		return w
	}
	return "another tool"
}

func total(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// count is a number with its noun, in the singular for one.
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// thousands writes a number with commas between its thousands.
func thousands(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

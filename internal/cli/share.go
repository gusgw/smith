package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"smith/internal/name"
	"smith/internal/rootd"
)

// share grants a room to several agents as one that they share. The owner
// makes the room in Element and invites each agent's account; this command
// finds the room that all of them were invited to, so that nobody has to
// look for a room's id, shows it and asks, and grants it to each. An agent
// that shares the room already is left as it is, so that another can be
// brought into a room that agents share. Where all of them share a room
// already, their lists of each other are brought up to date, unasked.
func share(args []string, e *Env) error {
	c := name.Command()
	if len(args) < 2 || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") }) {
		return fail("name the agents that are to share a room, two or more",
			"in Element, make an encrypted room and invite each agent's account to it; then run "+c+" share AGENT AGENT...")
	}
	var agents []string
	for _, a := range args {
		if !slices.Contains(agents, a) {
			agents = append(agents, a)
		}
	}
	// For each agent, the rooms that the owner has invited it to, with
	// their names, and the rooms that it shares already.
	invited := map[string]map[string]string{}
	shares := map[string]map[string]bool{}
	var rooms []string
	for _, a := range agents {
		resp, err := call(e, rootd.Request{Op: "invited", Agent: a})
		if err != nil {
			return err
		}
		invited[a] = map[string]string{}
		for _, i := range resp.Invited {
			invited[a][i.Room] = i.Name
			if !slices.Contains(rooms, i.Room) {
				rooms = append(rooms, i.Room)
			}
		}
		if resp, err = call(e, rootd.Request{Op: "grants", Agent: a}); err != nil {
			return err
		}
		shares[a] = map[string]bool{}
		for _, g := range resp.Grants {
			if room, ok := strings.CutPrefix(g, "shared-room="); ok {
				shares[a][room] = true
				if !slices.Contains(rooms, room) {
					rooms = append(rooms, room)
				}
			}
		}
	}
	slices.Sort(rooms)
	// A room that every one of them was invited to, or shares already.
	rooms = slices.DeleteFunc(rooms, func(room string) bool {
		return slices.ContainsFunc(agents, func(a string) bool { _, ok := invited[a][room]; return !ok && !shares[a][room] })
	})
	list := strings.Join(agents, ", ")
	if len(rooms) == 0 {
		return fail("no room has an invitation of yours waiting for every one of "+list,
			"in Element, make an encrypted room and invite each agent's account to it; a running agent sees the invitation within a minute. Then run this again")
	}
	// The names in an invitation come from the homeserver.
	plain := func(s string) string {
		q := strconv.QuoteToGraphic(s)
		return strings.ReplaceAll(q[1:len(q)-1], `\"`, `"`)
	}
	again := func(room string) error {
		var notes []string
		for _, a := range agents {
			resp, err := call(e, rootd.Request{Op: "grant", Agent: a, Kind: "shared-room", Value: room})
			if err != nil {
				return err
			}
			notes = resp.Notes
		}
		for _, n := range notes {
			fmt.Fprintf(e.Out, "%s.\n", n)
		}
		return nil
	}
	shared := 0
	for _, room := range rooms {
		if !slices.ContainsFunc(agents, func(a string) bool { return !shares[a][room] }) {
			fmt.Fprintf(e.Out, "%s share the room %s already.\n", list, plain(room))
			if err := again(room); err != nil {
				return err
			}
			continue
		}
		label := plain(room)
		for _, a := range agents {
			if n := invited[a][room]; n != "" {
				label = fmt.Sprintf("\"%s\" (%s)", plain(n), plain(room))
				break
			}
		}
		fmt.Fprintf(e.Out, "You have invited %s to the room %s.\n", list, label)
		fmt.Fprintln(e.Out, "In a room that agents share, each answers only what you address to it, and they write to each other only after you have written to one of them, within a budget.")
		if e.looking() {
			e.would("ask you whether to share it between them; the next lines are what follows if you do")
		} else if !strings.HasPrefix(strings.ToLower(ask(e, "Share it between them? [y/N] ")), "y") {
			fmt.Fprintln(e.Out, "Not shared.")
			continue
		}
		if err := again(room); err != nil {
			return err
		}
		shared++
	}
	if shared > 0 && !e.looking() {
		fmt.Fprintln(e.Out, "Done; each agent joins the room within a minute. Then write to one of them there, beginning with its name and a colon, or with a mention.")
	}
	return nil
}

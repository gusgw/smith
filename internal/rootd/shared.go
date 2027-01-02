package rootd

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/units"
)

// A room shared between agents holds the owner and several of the owner's
// agents on this machine. An agent takes part in one with the grant
// shared-room, and each agent that holds the grant for the same room is
// passed what the others say there, under the bridge's rules.
//
// A Matrix id does not show that a message comes from one of the owner's
// agents. This service made every agent here, so it can ask each one's key
// holder for the agent's own Matrix identity, and hand that to the others:
// the key goes from one key holder's record to another's by way of this
// service, as the owner's identity does (passOn), and no caller can name
// one. An agent on another machine is unknown here, and is a stranger in
// the room.
const sharedKind = "shared-room"

// sharedKeysFile is where an agent's key holder reads the rooms it shares
// and, for each, the agents that share it: a line ROOM, and a line ROOM
// ACCOUNT KEY for each of them. sharedNamesFile is the same for its bridge,
// which needs the agents' names and not their keys: ROOM, and ROOM NAME
// ACCOUNT.
func (s *Server) sharedKeysFile(agent string) string {
	return filepath.Join(s.agentDir(agent), "shared.keys")
}

func (s *Server) sharedNamesFile(agent string) string {
	return filepath.Join(s.agentDir(agent), "shared.names")
}

// sharedRooms are the rooms an agent shares, in the order they were granted.
func sharedRooms(all []grants.Grant) []string {
	var out []string
	for _, g := range all {
		if g.Kind == sharedKind {
			out = append(out, g.Value)
		}
	}
	return out
}

// otherRoomGrant says why a room cannot be granted as one kind of room
// while the agent holds it as the other, or returns "". In a room of its
// own an agent takes every message of the owner's for itself, and in a
// shared one only what is addressed to it: a room is one or the other.
func otherRoomGrant(agent string, all []grants.Grant, g grants.Grant) string {
	other := map[string]string{"room": sharedKind, sharedKind: "room"}[g.Kind]
	if other == "" || !slices.Contains(all, grants.Grant{Kind: other, Value: g.Value}) {
		return ""
	}
	return fmt.Sprintf("%s already has that room as %s; revoke it first: %s revoke %s %s %s",
		agent, other, name.Command(), agent, other, g.Value)
}

// writeShared writes again the lists of every agent that shares one of
// these rooms, and of the agents named besides, as when one of them has
// just given up its grant. It returns what the owner should know: who
// shares each room, and which agents are not yet taken as such, with the
// reason.
//
// An agent is another's peer in a room only if both hold the grant for it,
// both belong to the same owner, and its key holder has recorded its own
// identity. Anyone else in the room is a stranger to the key holder, which
// then stops acting there until the owner has accepted them.
func (s *Server) writeShared(ctx context.Context, rooms []string, also ...string) (notes, warnings []string) {
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	holds := map[string][]string{}   // each agent's shared rooms
	holders := map[string][]string{} // each shared room's agents
	var agents []string
	for _, e := range entries {
		// An agent that has moved to another machine, or has not finished
		// arriving from one, is not among this machine's agents.
		a, err := s.readAgent(e.Name())
		if err != nil || !a.inMatrix() || held(a) != "" {
			continue
		}
		all, err := s.record(a.Name).Read()
		if err != nil {
			continue
		}
		agents = append(agents, a.Name)
		holds[a.Name] = sharedRooms(all)
		for _, room := range holds[a.Name] {
			holders[room] = append(holders[room], a.Name)
		}
	}
	sort.Strings(agents)
	ids := map[string]identity{}
	asked := map[string]error{} // the agents that could not be asked, and why
	who := func(agent string) identity {
		if id, ok := ids[agent]; ok {
			return id
		}
		id, err := s.whoami(ctx, agent)
		if err != nil {
			log.Printf("%s: asking its key holder who it is: %v", agent, err)
			asked[agent] = err
		}
		ids[agent] = id
		return id
	}
	// Why one agent is not taken as another's peer, or "".
	not := func(id, peer identity, peerName string) string {
		switch {
		case !peer.LoggedIn || !matrixID.MatchString(peer.UserID):
			return fmt.Sprintf("%s is not logged in to Matrix; finish making it with %s new %s", peerName, name.Command(), peerName)
		case peer.Owner == "" || peer.Owner != id.Owner:
			return fmt.Sprintf("%s belongs to another owner", peerName)
		case !masterKey.MatchString(peer.Self):
			return fmt.Sprintf("the key holder of %s has not recorded its own identity; restart it with %s restart %s",
				peerName, name.Command(), peerName)
		}
		return ""
	}
	for _, agent := range agents {
		if !slices.Contains(also, agent) && !slices.ContainsFunc(holds[agent], func(r string) bool { return slices.Contains(rooms, r) }) {
			continue
		}
		wasKeys, _ := os.ReadFile(s.sharedKeysFile(agent))
		wasNames, _ := os.ReadFile(s.sharedNamesFile(agent))
		var keys, names strings.Builder
		for _, room := range holds[agent] {
			keys.WriteString(room + "\n")
			names.WriteString(room + "\n")
			var with []string
			for _, peer := range holders[room] {
				if peer == agent {
					continue
				}
				id := who(peer)
				// A key holder that cannot be asked at this moment is the one
				// that it was: to drop it would make a stranger of the agent,
				// and stop the room.
				if asked[peer] != nil || asked[agent] != nil {
					if key, account, ok := listed(string(wasKeys), string(wasNames), room, peer); ok {
						keys.WriteString(key)
						names.WriteString(account)
						with = append(with, peer)
						continue
					}
				}
				if why := not(who(agent), id, peer); why != "" {
					if slices.Contains(rooms, room) {
						warnings = append(warnings, fmt.Sprintf("in %s, %s does not yet take %s for one of your agents: %s", room, agent, peer, why))
					}
					continue
				}
				fmt.Fprintf(&keys, "%s %s %s\n", room, id.UserID, id.Self)
				fmt.Fprintf(&names, "%s %s %s\n", room, peer, id.UserID)
				with = append(with, peer)
			}
			if slices.Contains(rooms, room) {
				switch {
				case len(with) == 0:
					notes = append(notes, fmt.Sprintf("%s shares %s with no other agent yet", agent, room))
				default:
					notes = append(notes, fmt.Sprintf("%s shares %s with %s", agent, room, strings.Join(with, ", ")))
				}
			}
		}
		if err := s.sharedLists(agent, keys.String(), names.String()); err != nil {
			warnings = append(warnings, fmt.Sprintf("the lists of %s's shared rooms could not be written: %v", agent, err))
		}
	}
	return notes, warnings
}

// listed finds another agent's line for a room in an agent's two lists as
// they were last written.
func listed(keys, names, room, peer string) (key, account string, ok bool) {
	for _, n := range strings.Split(names, "\n") {
		f := strings.Fields(n)
		if len(f) != 3 || f[0] != room || f[1] != peer {
			continue
		}
		for _, k := range strings.Split(keys, "\n") {
			if g := strings.Fields(k); len(g) == 3 && g[0] == room && g[1] == f[2] {
				return k + "\n", n + "\n", true
			}
		}
	}
	return "", "", false
}

// sharedLists puts an agent's two lists in its record, each whole or not at
// all, where only root can write: one for its key holder's group to read,
// and one for its bridge's. A list that is right already is left as it is.
func (s *Server) sharedLists(agent, keys, names string) error {
	kgid, bgid := 0, 0
	if s.Accounts != nil {
		if _, g, err := s.Accounts.Lookup(units.KeyHolderUser(agent)); err == nil {
			kgid = g
		}
		if _, g, err := s.Accounts.Lookup(units.BridgeUser(agent)); err == nil {
			bgid = g
		}
	}
	put := func(path, text string, gid int) error {
		if fi, err := os.Lstat(path); err == nil && fi.Mode() == 0o640 {
			st, ok := fi.Sys().(*syscall.Stat_t)
			b, err := os.ReadFile(path)
			// Only root can give a file to a group that is not its own.
			if err == nil && string(b) == text && ok && (int(st.Gid) == gid || os.Geteuid() != 0) {
				return nil
			}
		}
		return replaceFile(path, []byte(text), 0, gid, 0o640)
	}
	if err := put(s.sharedKeysFile(agent), keys, kgid); err != nil {
		return err
	}
	return put(s.sharedNamesFile(agent), names, bgid)
}

// Invitation is a room that the owner has invited an agent to, and that the
// agent has not been granted: its key holder has not joined it.
type Invitation struct {
	Room string `json:"room"`
	Name string `json:"name,omitempty"`
}

// invited reads the invitations that an agent's key holder has written
// down. The room's name is the homeserver's word, and is only shown.
func (s *Server) invited(agent string) []Invitation {
	b, err := readPlain(filepath.Join(s.agentDir(agent), "keyholder", "invited.json"))
	if err != nil {
		return nil
	}
	var all []Invitation
	if json.Unmarshal(b, &all) != nil {
		return nil
	}
	var out []Invitation
	for _, i := range all {
		if _, err := grants.Parse(sharedKind, i.Room); err == nil && len(out) < 50 {
			if len(i.Name) > 200 {
				i.Name = strings.ToValidUTF8(i.Name[:200], "")
			}
			out = append(out, i)
		}
	}
	return out
}

// sharedAgain writes the lists again for the rooms an agent shares, as
// when it has moved to another machine, or come from one: the agents here
// then no longer take it for one of this machine's, or now do.
func (s *Server) sharedAgain(ctx context.Context, d *deeds, agent string) {
	if rooms := s.sharedOf(agent); len(rooms) > 0 && !d.looking() {
		s.writeShared(ctx, rooms, agent)
	}
}

// sharedOf are the rooms an agent shares, by its record.
func (s *Server) sharedOf(agent string) []string {
	all, err := s.record(agent).Read()
	if err != nil {
		return nil
	}
	return sharedRooms(all)
}

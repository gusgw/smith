package rootd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"smith/internal/name"
	"smith/internal/units"
)

// Accounts creates and removes an agent's two system accounts: one for its
// key holder and one for its bridge, so that neither can read the other's
// state. Tests replace it.
type Accounts interface {
	Create(ctx context.Context, user string) error
	Remove(ctx context.Context, user string) error
	Lookup(user string) (uid, gid int, err error)
}

// SystemAccounts uses useradd and userdel.
type SystemAccounts struct {
	R interface {
		Run(ctx context.Context, argv ...string) ([]byte, error)
	}
}

func (a SystemAccounts) Create(ctx context.Context, u string) error {
	if _, err := user.Lookup(u); err == nil {
		return nil // made by an earlier, interrupted new
	}
	out, err := a.R.Run(ctx, "useradd", "--system", "--no-create-home", "--user-group",
		"--home-dir", "/nonexistent", "--shell", "/usr/bin/nologin", "--comment", name.Name+" agent account", u)
	if err != nil {
		return fmt.Errorf("creating the account %s: %v: %s", u, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a SystemAccounts) Remove(ctx context.Context, u string) error {
	if _, err := user.Lookup(u); err != nil {
		return nil
	}
	out, err := a.R.Run(ctx, "userdel", u)
	if err != nil {
		return fmt.Errorf("removing the account %s: %v: %s", u, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (SystemAccounts) Lookup(u string) (int, int, error) {
	acc, err := user.Lookup(u)
	if err != nil {
		return 0, 0, err
	}
	uid, _ := strconv.Atoi(acc.Uid)
	gid, _ := strconv.Atoi(acc.Gid)
	return uid, gid, nil
}

// setUpServices makes an agent's accounts, its key holder's and bridge's
// folders, a fresh store passphrase, and their settings files. It is safe
// to repeat.
func (s *Server) setUpServices(ctx context.Context, a Agent) error {
	if s.Accounts == nil {
		return nil // tests of the box alone
	}
	k, b := units.KeyHolderUser(a.Name), units.BridgeUser(a.Name)
	for _, u := range []string{k, b} {
		if err := s.Accounts.Create(ctx, u); err != nil {
			return err
		}
	}
	kuid, kgid, err := s.Accounts.Lookup(k)
	if err != nil {
		return err
	}
	buid, bgid, err := s.Accounts.Lookup(b)
	if err != nil {
		return err
	}
	dir := s.agentDir(a.Name)
	// The key holder and the bridge pass through these folders, without
	// listing them, to reach their own parts: the agents' records here, and
	// the key holder's socket in the runtime folder.
	for _, d := range []string{filepath.Dir(dir), dir, filepath.Join(s.RunDir, "agents"), filepath.Join(s.RunDir, "agents", a.Name)} {
		if err := os.MkdirAll(d, 0o711); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o711); err != nil {
			return err
		}
	}
	for _, d := range []struct {
		path     string
		uid, gid int
	}{{filepath.Join(dir, "keyholder"), kuid, kgid}, {filepath.Join(dir, "bridge"), buid, bgid}} {
		if err := os.MkdirAll(d.path, 0o700); err != nil {
			return err
		}
		if err := ownedBy(d.path, d.uid, d.gid, 0o700); err != nil {
			return err
		}
	}
	pass := filepath.Join(dir, "passphrase")
	if _, err := os.Stat(pass); os.IsNotExist(err) {
		p := make([]byte, 32)
		rand.Read(p)
		if err := os.WriteFile(pass, []byte(hex.EncodeToString(p)), 0o400); err != nil {
			return err
		}
	}
	// The room list is read by the key holder, and the standing
	// permissions by the bridge.
	rec := s.record(a.Name)
	all, err := rec.Read()
	if err != nil {
		return err
	}
	if err := rec.WriteLists(all); err != nil {
		return err
	}
	rooms := rec.RoomsFile()
	keyEnv := strings.Join([]string{
		"KEYHOLDER_PROGRAM_NAME=" + name.KeyHolder(),
		"KEYHOLDER_STATE_DIR=" + filepath.Join(dir, "keyholder"),
		"KEYHOLDER_HOMESERVER=" + s.Config.Homeserver,
		"KEYHOLDER_ROOMS_FILE=" + rooms,
		"KEYHOLDER_ACCEPTED_FILE=" + filepath.Join(dir, "accepted"),
		"KEYHOLDER_BRIDGE_UID=" + strconv.Itoa(buid),
	}, "\n") + "\n"
	bridgeEnv := strings.Join([]string{
		"BRIDGE_AGENT=" + a.Name,
		"BRIDGE_STATE_DIR=" + filepath.Join(dir, "bridge"),
		"BRIDGE_KEYHOLDER_SOCKET=" + units.KeyHolderSocket(a.Name),
		"BRIDGE_OPENCODE_URL=http://127.0.0.1:" + strconv.Itoa(a.Port),
		"BRIDGE_DIRECTORY=" + a.Folder,
		"BRIDGE_ALLOWS_FILE=" + rec.AllowsFile(),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "keyholder.env"), []byte(keyEnv), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "bridge.env"), []byte(bridgeEnv), 0o644)
}

// RoomChange is a room an agent has stopped acting on, as its key holder
// records it: how the room changed, and the digest of its new state that
// the owner may accept.
type RoomChange struct {
	Room    string `json:"room"`
	Changes string `json:"changes"`
	Digest  string `json:"digest"`
}

// roomChanges reads the key holder's record of the rooms it has stopped
// acting on.
func (s *Server) roomChanges(agent string) []RoomChange {
	b, err := os.ReadFile(filepath.Join(s.agentDir(agent), "keyholder", "suspended.json"))
	if err != nil {
		return nil
	}
	var m map[string]struct {
		Changes string `json:"changes"`
		Digest  string `json:"digest"`
	}
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	var out []RoomChange
	for room, c := range m {
		out = append(out, RoomChange{Room: room, Changes: c.Changes, Digest: c.Digest})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Room < out[j].Room })
	return out
}

// accept adds a room's accepted digest to the list the key holder reads,
// readable by root and the key holder's group only.
func (s *Server) accept(agent string, c RoomChange) error {
	path := filepath.Join(s.agentDir(agent), "accepted")
	old, _ := os.ReadFile(path)
	text := string(old) + c.Room + " " + c.Digest + "\n"
	gid := 0
	if s.Accounts != nil {
		if _, g, err := s.Accounts.Lookup(units.KeyHolderUser(agent)); err == nil {
			gid = g
		}
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(text), 0o640); err != nil {
		return err
	}
	if err := ownedBy(tmp, 0, gid, 0o640); err != nil {
		return err
	}
	log.Printf("%s: accepted the change to %s: %s", agent, c.Room, c.Changes)
	return os.Rename(tmp, path)
}

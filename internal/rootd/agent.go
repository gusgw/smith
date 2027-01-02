package rootd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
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
	// Files from the owner pass through two folders. The key holder leaves
	// each, decrypted, in the first, which is its own, for the bridge's
	// group to take. The bridge puts it in the second, the inbox, which is
	// the owner's, so that the owner's box can read it there and no one
	// else on the machine can reach it. Files to the owner pass through
	// two more, the other way: the agent puts one in the outbox, which is
	// the owner's, for the bridge's group to read, and the bridge leaves a
	// copy in a folder of its own for the key holder's group to send. New
	// files in each take the folder's group.
	owner, err := s.owner(a)
	if err != nil {
		return err
	}
	for _, d := range []struct {
		path     string
		uid, gid int
	}{
		{s.filesInDir(a.Name), kuid, bgid}, {s.inboxDir(a.Name), owner.UID, bgid},
		{s.outboxDir(a.Name), owner.UID, bgid}, {s.filesOutDir(a.Name), buid, kgid},
	} {
		if err := os.MkdirAll(d.path, 0o770); err != nil {
			return err
		}
		if err := ownedBy(d.path, d.uid, d.gid, os.ModeSetgid|0o770); err != nil {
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
	// permissions and the granted folders by the bridge.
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
		"KEYHOLDER_IDENTITY_FILE=" + filepath.Join(dir, "identity"),
		"KEYHOLDER_SHARED_FILE=" + s.sharedKeysFile(a.Name),
		"KEYHOLDER_BRIDGE_UID=" + strconv.Itoa(buid),
		"KEYHOLDER_FILES_DIR=" + s.filesInDir(a.Name),
		"KEYHOLDER_MAX_FILE_BYTES=" + strconv.Itoa(s.Config.Files.MaxBytes()),
		"KEYHOLDER_SEND_DIR=" + s.filesOutDir(a.Name),
	}, "\n") + "\n"
	// The speech-to-text endpoint's key, if there is one, is copied for the
	// bridge alone, which makes the requests, in the agent's record, where
	// the bridge cannot put anything in its place. Releases up to 0.2.15
	// kept it in the bridge's own folder.
	speech := []string{"BRIDGE_SPEECH_ENDPOINT=" + s.Config.Speech.Endpoint, "BRIDGE_SPEECH_MODEL=" + s.Config.Speech.Model}
	speechToken := filepath.Join(dir, "speech-token")
	os.Remove(filepath.Join(dir, "bridge", "speech-token"))
	os.Remove(speechToken)
	if s.Config.Speech.Endpoint != "" && s.Config.Speech.TokenFile != "" {
		token, err := os.ReadFile(s.Config.Speech.TokenFile)
		if err != nil {
			return fmt.Errorf("reading the speech endpoint's key: %w", err)
		}
		if err := replaceFile(speechToken, token, 0, bgid, 0o440); err != nil {
			return err
		}
		speech = append(speech, "BRIDGE_SPEECH_TOKEN_FILE="+speechToken)
	}
	pin := ""
	if a.Pin != nil {
		pin = a.Pin.String()
	}
	// The bridge's way to what the agent runs.
	way := []string{"BRIDGE_OPENCODE_URL=http://127.0.0.1:" + strconv.Itoa(a.Port),
		"BRIDGE_OPENCODE_SOCKET=" + filepath.Join(s.serverDir(a.Name), units.ServerSocketName),
		"BRIDGE_MODEL=" + s.ModelOf(a)}
	if a.Program != nil {
		way = []string{"BRIDGE_CLAUDE_SOCKET=" + filepath.Join(s.serverDir(a.Name), units.ServerSocketName)}
	}
	// The agent's judge, if its owner has set it one. What goes wrong with
	// it never keeps the agent from starting: the agent then has no judge
	// for this run, and the start says why.
	judged, err := s.setUpJudge(ctx, a, buid, bgid)
	if err != nil {
		log.Printf("%s: its judge cannot be set up: %v", a.Name, err)
		s.judgeTrouble.Store(a.Name, err.Error())
		os.Remove(s.judgeEnvFile(a.Name))
		judged = nil
	} else {
		s.judgeTrouble.Delete(a.Name)
	}
	way = append(way, judged...)
	bridgeEnv := strings.Join(append(append([]string{
		"BRIDGE_AGENT=" + a.Name,
		"BRIDGE_STATE_DIR=" + filepath.Join(dir, "bridge"),
		"BRIDGE_KEYHOLDER_SOCKET=" + units.KeyHolderSocket(a.Name),
		"BRIDGE_DIRECTORY=" + a.Folder,
		"BRIDGE_PIN=" + pin,
		"BRIDGE_ALLOWS_FILE=" + rec.AllowsFile(),
		"BRIDGE_FOLDERS_FILE=" + rec.FoldersFile(),
		"BRIDGE_BACKLOG_MESSAGES=" + strconv.Itoa(s.Config.Backlog.Messages),
		"BRIDGE_BACKLOG_MINUTES=" + strconv.Itoa(s.Config.Backlog.Minutes),
		"BRIDGE_SHARED_FILE=" + s.sharedNamesFile(a.Name),
		"BRIDGE_SHARED_MESSAGES=" + strconv.Itoa(s.Config.Shared.Messages),
		"BRIDGE_SHARED_PAIR=" + strconv.Itoa(s.Config.Shared.Pair),
		"BRIDGE_SHARED_MINUTES=" + strconv.Itoa(s.Config.Shared.Minutes),
		"BRIDGE_INBOX_DIR=" + s.inboxDir(a.Name),
		"BRIDGE_INBOX_DAYS=" + strconv.Itoa(s.Config.Files.KeepDays),
		"BRIDGE_OUTBOX_DIR=" + s.outboxDir(a.Name),
		"BRIDGE_SEND_DIR=" + s.filesOutDir(a.Name),
		"BRIDGE_MAX_FILE_BYTES=" + strconv.Itoa(s.Config.Files.MaxBytes()),
		"BRIDGE_SECRETS_FILE=" + s.leakCheckFile(a.Name),
	}, way...), speech...), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "keyholder.env"), []byte(keyEnv), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "bridge.env"), []byte(bridgeEnv), 0o644)
}

// filesInDir is where an agent's key holder leaves the owner's files for
// its bridge, and inboxDir where the bridge puts them for the box.
func (s *Server) filesInDir(agent string) string {
	return filepath.Join(s.agentDir(agent), "files-in")
}

func (s *Server) inboxDir(agent string) string { return filepath.Join(s.agentDir(agent), "inbox") }

// outboxDir is where an agent puts files for the owner, and filesOutDir
// where its bridge leaves them for its key holder to send.
func (s *Server) outboxDir(agent string) string { return filepath.Join(s.agentDir(agent), "outbox") }

func (s *Server) filesOutDir(agent string) string {
	return filepath.Join(s.agentDir(agent), "files-out")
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
	b, err := readPlain(filepath.Join(s.agentDir(agent), "keyholder", "suspended.json"))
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
	if err := s.forKeyHolder(agent, path, string(old)+c.Room+" "+c.Digest+"\n"); err != nil {
		return err
	}
	log.Printf("%s: accepted the change to %s: %s", agent, c.Room, c.Changes)
	return nil
}

// forKeyHolder puts a file in an agent's record, whole or not at all, that
// its key holder can read and only root can write.
func (s *Server) forKeyHolder(agent, path, text string) error {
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
	return os.Rename(tmp, path)
}

// masterKey is an identity's public key: 32 bytes in base64, unpadded.
var masterKey = regexp.MustCompile(`^[A-Za-z0-9+/]{43}$`)

// passOn hands the owner's identity, as one agent has confirmed it by emoji,
// to another agent of the same owner. The key goes from one key holder's
// record to the other's by way of this service, so that no caller can name
// one; and the agent that takes it accepts it only if the homeserver shows
// the same (the key holder's settle_identity).
func (s *Server) passOn(ctx context.Context, d *deeds, from, to string) (bool, error) {
	if from == to {
		return false, errors.New("an agent cannot hand your identity to itself")
	}
	taker, err := s.readAgent(to)
	if err != nil {
		return false, err
	}
	giver, err := s.readAgent(from)
	if err != nil {
		return false, err
	}
	if d.looking() {
		// Which identity each has, its key holder alone knows, and a look
		// runs no key holder.
		for _, a := range []*Agent{giver, taker} {
			if login, _ := s.loginByRecord(a); !login {
				return false, fmt.Errorf("%s is not logged in to Matrix yet; finish making it with %s new %s", a.Name, name.Command(), a.Name)
			}
		}
		if s.OwnerOf(*giver) != s.OwnerOf(*taker) {
			return false, fmt.Errorf("%s belongs to %s, and %s to %s", to, s.OwnerOf(*taker), from, s.OwnerOf(*giver))
		}
		return true, d.do(fmt.Sprintf("have %s take your identity from %s, unless it trusts that one already", to, from), nil)
	}
	src, err := s.whoami(ctx, from)
	if err != nil {
		return false, fmt.Errorf("asking %s: %w", from, err)
	}
	if !masterKey.MatchString(src.Identity) {
		return false, fmt.Errorf("%s has not recorded that it confirmed your identity; restart it with %s restart %s, or compare emoji with %s verify %s",
			from, name.Command(), from, name.Command(), from)
	}
	dst, err := s.whoami(ctx, to)
	if err != nil {
		return false, fmt.Errorf("asking %s: %w", to, err)
	}
	if !dst.LoggedIn || dst.Owner == "" {
		return false, fmt.Errorf("%s has not compared emoji with anyone yet; finish making it with %s new %s", to, name.Command(), to)
	}
	if dst.Owner != src.Owner {
		return false, fmt.Errorf("%s belongs to %s, and %s to %s", to, dst.Owner, from, src.Owner)
	}
	if dst.Identity == src.Identity {
		return false, nil
	}
	if err := s.forKeyHolder(to, filepath.Join(s.agentDir(to), "identity"), src.Identity+"\n"); err != nil {
		return false, err
	}
	log.Printf("%s: given the identity of %s that %s confirmed", to, src.Owner, from)
	return true, nil
}

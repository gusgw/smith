package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"smith/internal/khproto"
	"smith/internal/opencode"
)

// MaxSendsPerHour is how many files an agent may send the owner in an hour.
var MaxSendsPerHour = 20

// minSecret is the shortest granted secret looked for in a file: a shorter
// one would be found by chance.
const minSecret = 8

// secret is a secret the agent has been granted, as the root service
// lists them for the bridge: a name that can be shown, and the value.
type secret struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// secrets reads the list of granted secrets, which the root service writes
// whenever it gives the box its secrets. If the list is missing or cannot
// be read, no file is sent: the check is never skipped.
func (b *Bridge) secrets() ([]secret, error) {
	if b.cfg.SecretsFile == "" {
		return nil, nil
	}
	data, err := os.ReadFile(b.cfg.SecretsFile)
	if err != nil {
		return nil, err
	}
	var all, out []secret
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	for _, s := range all {
		if len(s.Value) >= minSecret {
			out = append(out, s)
		}
	}
	return out, nil
}

// openBeneath opens a file in the outbox for reading, following no link
// and never leaving the folder, whatever the path says: the agent writes
// the outbox, and the bridge reads it as another account, outside the box.
// It walks the path one name at a time, each opened from the folder before
// it and refused if it is a link, so that swapping a folder for a link on
// the way gains nothing. The kernel's openat2 would do the same in one
// call, but the bridge's service forbids that call: systemd's
// RestrictSUIDSGID= blocks it, since its arguments cannot be inspected
// (found on the installation machines).
func openBeneath(dir, rel string) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			unix.Close(fd)
			return nil, unix.EXDEV
		}
		// Not blocking at the last, so that a pipe left there cannot hold
		// the bridge; a folder at every step before it.
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if i < len(parts)-1 {
			flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if errors.Is(err, unix.ENOTDIR) {
			// A link where a folder should be is refused as "not a
			// folder"; say that it is a link.
			var st unix.Stat_t
			if unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
				err = unix.ELOOP
			}
		}
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), rel), nil
}

// outboxPath turns the path the agent gave into one inside the outbox: a
// whole path as the box sees the outbox, or one that starts there.
func (b *Bridge) outboxPath(path string) (string, error) {
	rel := path
	if filepath.IsAbs(path) {
		var ok bool
		if rel, ok = strings.CutPrefix(filepath.Clean(path), filepath.Clean(b.cfg.OutboxBox)+"/"); !ok {
			return "", fmt.Errorf("only a file in %s can be sent; put it there first", b.cfg.OutboxBox)
		}
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("only a file in %s can be sent; put it there first", b.cfg.OutboxBox)
	}
	return rel, nil
}

// scanner looks for granted secrets in what is written through it,
// across the joins between writes.
type scanner struct {
	secrets []secret
	tail    []byte
	keep    int
	found   string
}

func newScanner(secrets []secret) *scanner {
	s := &scanner{secrets: secrets}
	for _, sec := range secrets {
		s.keep = max(s.keep, len(sec.Value)-1)
	}
	return s
}

func (s *scanner) Write(p []byte) (int, error) {
	if s.found == "" && len(s.secrets) > 0 {
		window := make([]byte, 0, len(s.tail)+len(p))
		window = append(append(window, s.tail...), p...)
		for _, sec := range s.secrets {
			if bytes.Contains(window, []byte(sec.Value)) {
				s.found = sec.Name
				break
			}
		}
		s.tail = append(s.tail[:0], window[max(0, len(window)-s.keep):]...)
	}
	return len(p), nil
}

// FileTool is the matrix_send_file tool, with which the agent sends the
// owner a file. It takes a file only from the outbox, following no link out
// of it; refuses one over the size limit, more than MaxSendsPerHour in an
// hour, or one that holds a secret the agent was granted, of which it also
// tells the owner; and sends only to a granted room, which the key holder
// enforces. A refusal reaches the model as a tool error.
func (b *Bridge) FileTool() opencode.Tool {
	return opencode.Tool{
		Name: "send_file",
		Description: fmt.Sprintf("Send the owner a file in a Matrix room. Put the file in %s first; path is its path there. "+
			"caption is a line or two to go with it. room defaults to the room of the latest message. "+
			"A file larger than %s is refused, and so is one that holds a secret you were granted.",
			b.cfg.OutboxBox, bytesText(b.maxFile())),
		InputSchema: map[string]any{
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "The file's path in the outbox, such as report.pdf."},
				"caption": map[string]any{"type": "string", "description": "Words to go with the file."},
				"room":    map[string]any{"type": "string", "description": "The room id, such as !abc:example.org."},
			},
			"required": []string{"path"},
		},
		Handler: func(ctx context.Context, args map[string]any, _ string) (string, error) {
			path, _ := args["path"].(string)
			caption, _ := args["caption"].(string)
			room, _ := args["room"].(string)
			return b.sendFile(ctx, path, strings.TrimSpace(caption), room)
		},
	}
}

func (b *Bridge) maxFile() int64 {
	if b.cfg.MaxFileBytes > 0 {
		return b.cfg.MaxFileBytes
	}
	return 25 << 20
}

func (b *Bridge) sendFile(ctx context.Context, path, caption, room string) (string, error) {
	if b.cfg.OutboxDir == "" || b.cfg.SendDir == "" {
		return "", errors.New("this agent cannot send files")
	}
	rel, err := b.outboxPath(path)
	if err != nil {
		return "", err
	}
	f, err := openBeneath(b.cfg.OutboxDir, rel)
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV):
		return "", fmt.Errorf("%s is a link, or goes through one: send the file itself, in %s", path, b.cfg.OutboxBox)
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return "", fmt.Errorf("there is no %s in %s; put the file there first", rel, b.cfg.OutboxBox)
	case errors.Is(err, unix.EACCES):
		return "", fmt.Errorf("%s cannot be read; let its group read it (chmod g+r)", path)
	case err != nil:
		return "", fmt.Errorf("opening %s: %v", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a file", path)
	}
	limit := b.maxFile()
	if fi.Size() > limit {
		return "", fmt.Errorf("%s is %s, over the limit of %s for a file", path, bytesText(fi.Size()), bytesText(limit))
	}
	secrets, err := b.secrets()
	if err != nil {
		log.Printf("reading the granted secrets: %v", err)
		return "", errors.New("the file cannot be checked for secrets just now, so it is not sent")
	}
	name := safeName(filepath.Base(rel))
	now := b.cfg.Now()
	b.mu.Lock()
	recent := b.sends[:0]
	for _, t := range b.sends {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	b.sends = recent
	tooMany := len(recent) >= MaxSendsPerHour
	target := room
	if target == "" {
		target = b.state.LastRoom
	}
	b.mu.Unlock()
	if tooMany {
		return "", fmt.Errorf("%d files have been sent in the last hour, which is the limit; tell the owner in words instead", MaxSendsPerHour)
	}

	// One pass over the file: it is copied for the key holder, summed and
	// searched for secrets as it is read, so that what is checked is what
	// is sent.
	tmp, err := os.CreateTemp(b.cfg.SendDir, ".part-")
	if err != nil {
		return "", fmt.Errorf("making room for the file: %v", err)
	}
	defer os.Remove(tmp.Name())
	sum := sha256.New()
	scan := newScanner(secrets)
	head := &headWriter{}
	n, err := io.Copy(io.MultiWriter(tmp, sum, scan, head), io.LimitReader(f, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return "", fmt.Errorf("reading %s: %v", path, err)
	case n > limit:
		return "", fmt.Errorf("%s is over the limit of %s for a file", path, bytesText(limit))
	}
	// A secret in the file's name or its caption counts too.
	scan.tail = nil
	scan.Write([]byte(filepath.Base(rel) + "\x00" + caption))
	if scan.found != "" {
		log.Printf("refused to send a file that holds %s", scan.found)
		b.say(ctx, target, randomID("secret-"), fmt.Sprintf(
			"The agent asked to send you the file %s, which holds %s. It was not sent.", name, scan.found))
		return "", fmt.Errorf("not sent: the file holds %s, a secret you were granted. Take it out, and never send a secret", scan.found)
	}

	// The same file to the same room again, for the same message, is not
	// sent, and the same request is the same file for the same message,
	// whichever run of the turn sends it.
	turn, terr := b.agent.CurrentTurn(ctx)
	b.mu.Lock()
	if terr != nil || turn == "" {
		turn = b.state.Turn
	}
	req := sha256.Sum256([]byte(b.standsFor(turn) + "\x00" + fileKey(target, sum)))
	key := hex.EncodeToString(req[:16])
	again := b.state.SentFiles[key] > 0
	b.mu.Unlock()
	if again {
		return "Not sent: you already sent exactly this file to this room in answer to the same message of the owner's.", nil
	}
	spool := key
	if err := os.Chmod(tmp.Name(), 0o640); err != nil {
		return "", fmt.Errorf("handing the file on: %v", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(b.cfg.SendDir, spool)); err != nil {
		return "", fmt.Errorf("handing the file on: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	send := khproto.SendFile{Request: "file-" + spool, Room: room, File: spool, Name: name,
		MimeType: mimeType(name, head.b), Caption: caption}
	if _, err := b.postFile(ctx, send); err != nil {
		os.Remove(filepath.Join(b.cfg.SendDir, spool))
		return "", err
	}
	b.mu.Lock()
	if b.state.SentFiles == nil {
		b.state.SentFiles = map[string]int{}
	}
	b.state.SentFiles[key]++
	b.sends = append(b.sends, now)
	b.state.Save()
	b.mu.Unlock()
	return fmt.Sprintf("sent as %s (%s)", name, bytesText(n)), nil
}

// fileKey names a file sent to a room by the sum of its bytes, without
// keeping anything of it.
func fileKey(room string, sum hash.Hash) string {
	k := sha256.Sum256(append([]byte(room+"\x00"), sum.Sum(nil)...))
	return hex.EncodeToString(k[:])
}

// postFile asks the key holder to send a file, waiting for it as a send
// does if it is restarting.
func (b *Bridge) postFile(ctx context.Context, s khproto.SendFile) (string, error) {
	var r Room
	for {
		b.mu.Lock()
		r = b.room
		if s.Room == "" {
			s.Room = b.state.LastRoom
		}
		b.mu.Unlock()
		if r != nil {
			break
		}
		select {
		case <-ctx.Done():
			return "", errors.New("the key holder is not connected")
		case <-time.After(200 * time.Millisecond):
		}
	}
	if s.Room == "" {
		return "", errors.New("no room to send to yet")
	}
	return r.SendFile(ctx, s)
}

// headWriter keeps the first bytes written through it, from which a
// file's type can be told.
type headWriter struct{ b []byte }

func (h *headWriter) Write(p []byte) (int, error) {
	if room := 512 - len(h.b); room > 0 {
		h.b = append(h.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// mimeType is a file's type, from its name's ending or, failing that, its
// first bytes.
func mimeType(name string, head []byte) string {
	t := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if t == "" {
		t = http.DetectContentType(head)
	}
	t, _, _ = strings.Cut(t, ";")
	return strings.TrimSpace(t)
}

package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"smith/internal/khproto"
)

// Limits on the inbox, the folder of the owner's files that the box sees
// read-only: how long a file is kept if Config.InboxDays is not set, and
// how much the folder may hold before its oldest files go.
const DefaultInboxDays = 7

var InboxMaxBytes int64 = 1 << 30

// fileTypes are the message types that bring a file.
var fileTypes = []string{"m.file", "m.image", "m.audio", "m.video"}

// takeFile puts a message's file in the inbox and returns the words that
// tell the agent of it: for a recording, the words spoken in it, if they
// can be had. The key holder has already fetched the file, checked it
// against the hash in the owner's message and decrypted it. If there is
// nothing to tell the agent, the owner is told why, and ok is false.
func (b *Bridge) takeFile(ctx context.Context, m *khproto.Message, msgtype string) (prompt string, ok bool, err error) {
	var content struct {
		Body     string `json:"body"`
		Filename string `json:"filename"`
		Info     struct {
			MimeType string `json:"mimetype"`
		} `json:"info"`
	}
	json.Unmarshal(m.Content, &content)
	if m.File == nil || b.cfg.InboxDir == "" {
		log.Printf("passed over %s: it brings a file, and none was handed over", m.EventID)
		b.say(ctx, m.Room, "nofile-"+m.EventID, "That message brings a file, which this agent cannot take yet; the agent has not seen it.")
		return "", false, nil
	}
	// With a caption, the name is given apart; without, it is the text.
	name, caption := content.Filename, ""
	if name == "" {
		name = content.Body
	} else if content.Body != name {
		caption = strings.TrimSpace(content.Body)
	}
	// The same message always gives the same name, so one delivered again
	// makes no second file.
	sum := sha256.Sum256([]byte(m.EventID))
	base := hex.EncodeToString(sum[:4]) + "-" + safeName(name)
	size, err := moveIn(m.File.Path, filepath.Join(b.cfg.InboxDir, base))
	if err != nil {
		return "", false, fmt.Errorf("putting the file of %s in the inbox: %w", m.EventID, err)
	}
	days := b.cfg.InboxDays
	if days <= 0 {
		days = DefaultInboxDays
	}
	if msgtype == "m.audio" {
		if prompt, done := b.hear(ctx, m, base, days); done {
			return prompt, prompt != "", nil
		}
	}
	kind := content.Info.MimeType
	if kind == "" || strings.ContainsFunc(kind, func(r rune) bool { return r < ' ' || r > '~' }) {
		kind = "of no stated type"
	}
	prompt = fmt.Sprintf("[The owner sent a file, which is at %s (%s, %s). It is read-only, and is removed after %d days; copy it if you need it for longer.]",
		filepath.Join(b.cfg.InboxBox, base), kind, bytesText(size), days)
	if caption != "" {
		prompt += "\n" + caption
	}
	return prompt, true, nil
}

// hear has a recording transcribed, shows the owner what was heard, and
// returns the words for the agent, marked as a machine's hearing. If there
// were no words, the owner is told and the agent is not: done is true and
// the prompt empty. If the recording cannot be transcribed, the owner is
// told, done is false, and the agent gets the recording as any other file.
func (b *Bridge) hear(ctx context.Context, m *khproto.Message, base string, days int) (prompt string, done bool) {
	if b.cfg.Speech == nil {
		b.say(ctx, m.Room, "unheard-"+m.EventID, "Voice messages are not transcribed here, because no speech-to-text endpoint is set. The agent has the recording as a file.")
		return "", false
	}
	text, err := b.cfg.Speech.Transcribe(ctx, filepath.Join(b.cfg.InboxDir, base), base)
	if err != nil {
		log.Printf("transcribing %s: %v", m.EventID, err)
		b.say(ctx, m.Room, "unheard-"+m.EventID, fmt.Sprintf("Your voice message could not be transcribed (%v). The agent has the recording as a file.", err))
		return "", false
	}
	if text == "" {
		b.say(ctx, m.Room, "unheard-"+m.EventID, "No words were heard in your voice message, so the agent has not been told of it.")
		return "", true
	}
	b.say(ctx, m.Room, "heard-"+m.EventID, "Heard:\n\n"+text)
	return fmt.Sprintf("[The owner sent a voice message. A machine wrote down the words below, and may have misheard some. The recording is at %s, and is removed after %d days.]\n%s",
		filepath.Join(b.cfg.InboxBox, base), days, text), true
}

// moveIn copies a file the key holder left into the inbox, readable by the
// owner's box, and removes the key holder's copy. It copies because the
// key holder's file is not the bridge's to give to others. A file already
// in the inbox is left as it is.
func moveIn(from, to string) (int64, error) {
	if fi, err := os.Stat(to); err == nil {
		os.Remove(from)
		return fi.Size(), nil
	}
	in, err := os.Open(from)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	tmp := to + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	size, err := io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// Whatever the bridge's own mask, the owner's box must read it.
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, to)
	}
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	os.Remove(from)
	return size, nil
}

// safeName makes a file's name, as the owner's app gave it, safe to use as
// one name in a folder and in a command: no folders, no leading dot or
// dash, only letters, digits, dots, dashes and underscores, and no longer
// than 100 bytes, keeping its ending.
func safeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	var s strings.Builder
	for _, r := range name {
		switch {
		case r == utf8.RuneError:
			s.WriteByte('_')
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '.', r == '-', r == '_':
			s.WriteRune(r)
		default:
			s.WriteByte('_')
		}
	}
	out := strings.TrimLeft(s.String(), ".-")
	if len(out) > 100 {
		ext := filepath.Ext(out)
		if len(ext) > 20 {
			ext = ""
		}
		stem := out[:100-len(ext)]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
		out = stem + ext
	}
	if strings.Trim(out, "._") == "" {
		return "file"
	}
	return out
}

// bytesText is a size in words a person reads at a glance.
func bytesText(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d bytes", n)
	case n < 1000*1000:
		return fmt.Sprintf("%d kB", (n+500)/1000)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/1e6)
}

// SweepInbox removes files kept longer than the inbox keeps them, and then
// the oldest, while the inbox holds more than it may.
func (b *Bridge) SweepInbox() {
	if b.cfg.InboxDir == "" {
		return
	}
	entries, err := os.ReadDir(b.cfg.InboxDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("reading the inbox: %v", err)
		}
		return
	}
	days := b.cfg.InboxDays
	if days <= 0 {
		days = DefaultInboxDays
	}
	type file struct {
		path string
		at   time.Time
		size int64
	}
	var kept []file
	var total int64
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		f := file{filepath.Join(b.cfg.InboxDir, e.Name()), fi.ModTime(), fi.Size()}
		if b.cfg.Now().Sub(f.at) > time.Duration(days)*24*time.Hour {
			if os.Remove(f.path) == nil {
				log.Printf("removed %s from the inbox after %d days", e.Name(), days)
			}
			continue
		}
		kept = append(kept, f)
		total += f.size
	}
	slices.SortFunc(kept, func(x, y file) int { return x.at.Compare(y.at) })
	for _, f := range kept {
		if total <= InboxMaxBytes {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
			log.Printf("removed %s from the inbox, which was too full", filepath.Base(f.path))
		}
	}
}

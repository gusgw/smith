package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A reader finds the digest that the writer gave to be sealed, and the seal
// that it wrote. The digest is that of the file up to the seal.
func TestAReaderFindsTheDigestAndTheSeal(t *testing.T) {
	var buf bytes.Buffer
	a, err := NewWriter(&buf, manifest())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	// Bytes that do not compress, and more of them than any buffer holds.
	noise := make([]byte, 3<<20)
	x := uint32(1)
	for i := range noise {
		x = x*1664525 + 1013904223
		noise[i] = byte(x >> 24)
	}
	os.WriteFile(filepath.Join(src, "noise"), noise, 0o600)
	os.WriteFile(filepath.Join(src, "words"), bytes.Repeat([]byte("words "), 1<<18), 0o600)
	if err := a.Tree(PartProject, src, Tree{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(buf.Bytes())
	if a.Sum() != hex.EncodeToString(want[:]) {
		t.Errorf("the writer gives %s to be sealed, and the archive's SHA-256 is %x", a.Sum(), want)
	}
	for _, bad := range []string{"", "5ea1", strings.ToUpper(aSeal), aSeal + "\n", aSeal[:63] + " "} {
		if a.Seal(bad) == nil {
			t.Errorf("%q was taken for a seal", bad)
		}
	}
	if err := a.Seal(aSeal); err != nil {
		t.Fatal(err)
	}
	c, err := Inspect(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if c.Sum != a.Sum() || c.Seal != aSeal {
		t.Errorf("the reader found the digest %s and the seal %s, not %s and %s", c.Sum, c.Seal, a.Sum(), aSeal)
	}
}

// Whatever single byte of the file is changed, it shows: the file is
// refused, or its digest or its seal is another, so that the key holder
// finds that they do not belong together. The same holds for a byte put in
// or taken out.
func TestEveryChangeOfAnArchiveShows(t *testing.T) {
	src := t.TempDir()
	put(t, filepath.Join(src, "README.md"), "the project\n", 0o644)
	data, _ := write(t, func(a *Writer) {
		if err := a.Tree(PartProject, src, Tree{}); err != nil {
			t.Fatal(err)
		}
	})
	was, err := Inspect(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	shows := func(what string, at int, changed []byte) {
		c, err := Inspect(bytes.NewReader(changed))
		if err == nil && c.Sum == was.Sum && c.Seal == was.Seal && !sameSealAlone(data, changed) {
			t.Errorf("%s at %d of %d does not show", what, at, len(data))
		}
		if err != nil && !errors.Is(err, ErrRefused) {
			t.Errorf("%s at %d: %v", what, at, err)
		}
	}
	for i := range data {
		b := bytes.Clone(data)
		b[i] ^= 1 << (i % 8)
		shows("a changed byte", i, b)
		shows("a missing byte", i, append(bytes.Clone(data[:i]), data[i+1:]...))
		shows("a byte more", i, append(append(bytes.Clone(data[:i]), 'x'), data[i:]...))
	}
}

// sameSealAlone reports whether two files differ only in how the seal's own
// line is wrapped, such as in the time that gzip notes beside it, which
// says nothing of the archive.
func sameSealAlone(a, b []byte) bool {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n >= bytes.LastIndex(a, []byte{0x1f, 0x8b, 0x08})
}

// A file without a seal is refused, and so is one with anything else after
// the archive, or after the seal.
func TestOnlyASealFollowsAnArchive(t *testing.T) {
	entries := tarOf(t, whole()...)
	seal := member(t, []byte("seal "+aSeal+"\n"))
	if _, err := Inspect(bytes.NewReader(append(member(t, entries), seal...))); err != nil {
		t.Fatalf("an archive with a seal: %v", err)
	}
	refused(t, "no seal", member(t, entries), "it has no seal")
	refused(t, "plain words after it", append(member(t, entries), "seal "+aSeal+"\n"...), "something follows its end")
	refused(t, "another member", append(member(t, entries), member(t, []byte("not a seal\n"))...), "something other than a seal")
	refused(t, "a long seal", append(member(t, entries), member(t, bytes.Repeat([]byte("5"), 1<<20))...), "larger than")
	refused(t, "half a seal", append(member(t, entries), seal[:len(seal)-9]...), "damaged")
	refused(t, "two seals", append(append(member(t, entries), seal...), seal...), "something follows its seal")
	refused(t, "a second archive", append(append(member(t, entries), member(t, entries)...), seal...), "")
}

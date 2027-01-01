package archive

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"regexp"
)

// The seal follows the archive as a second member of the same gzip file, of
// one line, "seal" and 64 hexadecimal digits. Tar, which stops at the end of
// the archive, never sees it. It is made of the digest of every byte before
// it, by the agent's key holder, with a key that nobody else has; so nothing
// in the archive can be changed without its showing.

var sealLine = regexp.MustCompile(`^seal ([0-9a-f]{64})\n$`)

// Sum is the SHA-256, in hexadecimal, of the archive as Close left it: what
// the key holder is given to seal.
func (a *Writer) Sum() string { return hex.EncodeToString(a.sum.Sum(nil)) }

// Seal writes the archive's seal after it. Without one, a reader refuses
// the file.
func (a *Writer) Seal(seal string) error {
	line := "seal " + seal + "\n"
	if !sealLine.MatchString(line) {
		return fmt.Errorf("%q is not a seal", seal)
	}
	gz := gzip.NewWriter(a.out)
	if _, err := io.WriteString(gz, line); err != nil {
		return err
	}
	return gz.Close()
}

// exact reads a file for a decompressor, which takes no more than it needs
// from a reader that can give it single bytes, and keeps the digest of just
// what was taken.
type exact struct {
	r    *bufio.Reader
	sum  hash.Hash
	some []byte // taken byte by byte, and not yet in the digest
}

func newExact(r *bufio.Reader) *exact {
	return &exact{r: r, sum: sha256.New(), some: make([]byte, 0, 4096)}
}

func (x *exact) settle() {
	x.sum.Write(x.some)
	x.some = x.some[:0]
}

func (x *exact) Read(p []byte) (int, error) {
	x.settle()
	n, err := x.r.Read(p)
	x.sum.Write(p[:n])
	return n, err
}

func (x *exact) ReadByte() (byte, error) {
	b, err := x.r.ReadByte()
	if err == nil {
		if x.some = append(x.some, b); len(x.some) == cap(x.some) {
			x.settle()
		}
	}
	return b, err
}

// digest is the SHA-256 of what has been taken, in hexadecimal.
func (x *exact) digest() string {
	x.settle()
	return hex.EncodeToString(x.sum.Sum(nil))
}

// readSeal reads the seal that follows an archive, and sees that nothing
// follows it.
func readSeal(r *bufio.Reader) (string, error) {
	if _, err := r.Peek(1); err == io.EOF {
		return "", refuse("it was cut short: it has no seal")
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return "", refuse("something follows its end")
	}
	gz.Multistream(false)
	line, err := small(gz, 128, "seal")
	if err != nil {
		return "", err
	}
	m := sealLine.FindSubmatch(line)
	if m == nil {
		return "", refuse("something other than a seal follows its end")
	}
	if _, err := r.Peek(1); err != io.EOF {
		return "", refuse("something follows its seal")
	}
	return string(m[1]), nil
}

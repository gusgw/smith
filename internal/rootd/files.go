package rootd

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// The root service reads files that other accounts wrote, in folders that
// are theirs, and writes files for them. Such an account can put a link or
// a named pipe in a file's place at any moment, so root never opens a name
// there as it stands: readPlain opens only a plain file, and replaceFile
// writes only in folders that belong to root.

// errNotPlain means that something other than a plain file is in its place.
var errNotPlain = errors.New("it is not a plain file")

// readPlain reads a plain file of at most maxSecret bytes. It follows no
// link in the file's own place, and does not wait, as a named pipe there
// would have it do.
func readPlain(path string) ([]byte, error) {
	return readFlags(path, unix.O_NOFOLLOW)
}

// readFlags is readPlain with other flags for the opening.
func readFlags(path string, flags int) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|flags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, errNotPlain)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSecret+1))
	if err == nil && len(b) > maxSecret {
		err = fmt.Errorf("%s is larger than %d bytes", path, maxSecret)
	}
	return b, err
}

// replaceFile puts a file of this content, owner and mode at path, in a
// folder that only root can write in, in one step.
func replaceFile(path string, content []byte, uid, gid int, mode os.FileMode) error {
	tmp := path + ".new"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = ownedBy(tmp, uid, gid, mode)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

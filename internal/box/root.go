// Package box builds and starts an agent's box: a systemd-nspawn container
// run as a temporary systemd service.
package box

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Owner is the account the agent runs as, inside and outside the box.
type Owner struct {
	Name  string
	UID   int
	GID   int
	Home  string
	Shell string
}

// topLevel are the folders that merged-/usr systems make links into /usr.
var topLevel = []string{"bin", "sbin", "lib", "lib32", "lib64"}

// BuildRoot makes a minimal root folder for a box in dir, without any
// distribution tools: standard folders, the links into /usr that the
// host has, and passwd and group entries for root and the owner. The box
// gets the host's /usr read-only at start. It returns the host folders to
// bind read-only because the host keeps them as real folders rather than
// links into /usr.
func BuildRoot(dir string, o Owner, host string) ([]string, error) {
	if o.Name == "" || o.UID <= 0 || o.Home == "" || !strings.HasPrefix(o.Home, "/") {
		return nil, fmt.Errorf("box: the owner needs a name, a user id above 0 and a home folder")
	}
	dirs := []struct {
		path string
		mode os.FileMode
	}{
		{"etc", 0o755}, {"usr", 0o755}, {"proc", 0o555}, {"sys", 0o555}, {"dev", 0o755},
		{"run", 0o755}, {"tmp", os.ModeSticky | 0o777}, {"var", 0o755}, {"var/tmp", os.ModeSticky | 0o777}, {"root", 0o700},
		{"home", 0o755},
	}
	for _, d := range dirs {
		p := filepath.Join(dir, d.path)
		if err := os.MkdirAll(p, d.mode); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, d.mode); err != nil { // MkdirAll is subject to the umask
			return nil, err
		}
	}
	var binds []string
	for _, name := range topLevel {
		hostPath := filepath.Join(host, name)
		fi, err := os.Lstat(hostPath)
		switch {
		case os.IsNotExist(err):
			continue
		case err != nil:
			return nil, err
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(hostPath)
			if err != nil {
				return nil, err
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				return nil, err
			}
		case fi.IsDir():
			if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
				return nil, err
			}
			binds = append(binds, "/"+name)
		}
	}
	home := filepath.Join(dir, o.Home)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chown(home, o.UID, o.GID); err != nil {
		return nil, err
	}
	shell := o.Shell
	if shell == "" {
		shell = "/bin/sh"
	}
	files := map[string]string{
		"etc/passwd": fmt.Sprintf("root:x:0:0:root:/root:/bin/sh\n%s:x:%d:%d:%s:%s:%s\n", o.Name, o.UID, o.GID, o.Name, o.Home, shell),
		"etc/group":  fmt.Sprintf("root:x:0:\n%s:x:%d:\n", o.Name, o.GID),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return nil, err
		}
	}
	return binds, nil
}

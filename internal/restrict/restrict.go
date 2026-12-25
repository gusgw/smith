// Package restrict confines a program, and every program it starts, with
// the kernel's Landlock feature. Landlock lets a process give up access it
// does not need without root, and nothing can give the access back.
//
// A Policy names paths to hide and, optionally, TCP ports to which
// connections are refused and on which nothing may listen. Landlock can only list what is allowed, so
// Apply allows everything else: every entry beside each folder on the way
// down to a hidden path, with all rights. The hidden paths, and the
// folders above them, get only the right to list a folder's names, which
// every folder has: a hidden file cannot be read, written or run, and
// nothing can be made in a hidden folder or in the folders above one. The
// names are listed because programs commonly list the top folder, and
// because a restriction inside another, as the agent's commands are inside
// OpenCode's, must list folders to make its own rules.
//
// Landlock also stops a restricted process from tracing a process outside
// its restriction, which covers reading another process's memory and its
// start-up environment in /proc.
package restrict

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Policy is what one restriction takes away.
type Policy struct {
	// Root is the top folder, "/" except in tests. Nothing outside it is
	// allowed.
	Root string
	// Hide are absolute paths under Root, which need not exist.
	Hide []string
	// FirstPort and LastPort, if not zero, are a range of TCP ports to
	// which connections are refused, and on which nothing may listen but
	// on ListenPort. Stream sockets for the internet are then plain TCP
	// only, since others would pass the rule by.
	FirstPort, LastPort, ListenPort int
	// AbstractSockets, if set, refuses connections to abstract Unix
	// sockets outside the restriction. Kernels before Landlock version 6
	// cannot, and the setting is then left out.
	AbstractSockets bool
}

// ErrUnavailable means the kernel has no Landlock, or has it switched off.
var ErrUnavailable = errors.New("the kernel's Landlock is not available")

// ABI is the kernel's Landlock version, or 0 if it has none.
func ABI() int {
	v, _ := version()
	return v
}

// version asks the kernel for its Landlock version. A system-call filter
// that refuses Landlock's calls makes them fail with EPERM, which says so
// in the error.
func version() (int, error) {
	v, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	switch {
	case e == unix.EPERM:
		return 0, fmt.Errorf("the system calls of the kernel's Landlock are refused (%v), as by a system-call filter", e)
	case e != 0:
		return 0, ErrUnavailable
	}
	return int(v), nil
}

// NetABI is the first Landlock version that can refuse TCP connections.
const NetABI = 4

const fileRights = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
	unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV

// fsRights are the file system rights a kernel of the given version
// knows; Apply handles them all.
func fsRights(abi int) uint64 {
	r := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM)
	if abi >= 2 {
		r |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		r |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 5 {
		r |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	return r
}

// Allowed returns the paths that get every right: the entries beside each
// folder on the way down from Root to a hidden path.
func (p Policy) Allowed() ([]string, error) {
	root := filepath.Clean(p.Root)
	hidden := map[string]bool{}
	above := map[string]bool{root: true}
	for _, h := range p.Hide {
		h = filepath.Clean(h)
		if h == root || !strings.HasPrefix(h, strings.TrimSuffix(root, "/")+"/") {
			return nil, fmt.Errorf("restrict: %s is not inside %s", h, root)
		}
		hidden[h] = true
		for d := filepath.Dir(h); d != root; d = filepath.Dir(d) {
			above[d] = true
		}
	}
	var allowed []string
	for d := range above {
		entries, err := os.ReadDir(d)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			c := filepath.Join(d, e.Name())
			if !hidden[c] && !above[c] {
				allowed = append(allowed, c)
			}
		}
	}
	return allowed, nil
}

// rulesetAttr is the kernel's landlock_ruleset_attr up to version 6.
type rulesetAttr struct {
	handledFS  uint64
	handledNet uint64
	scoped     uint64
}

// netPortAttr is the kernel's landlock_net_port_attr.
type netPortAttr struct {
	allowed uint64
	port    uint64
}

const ruleNetPort = 2 // LANDLOCK_RULE_NET_PORT

// Apply restricts the calling thread, which must be locked to its
// goroutine (runtime.LockOSThread) and should then start the program to
// restrict with an exec: Landlock binds a thread, and the program an exec
// starts inherits the restriction.
func (p Policy) Apply() error {
	abi, err := version()
	if err != nil {
		return err
	}
	allowed, err := p.Allowed()
	if err != nil {
		return err
	}
	attr := rulesetAttr{handledFS: fsRights(abi)}
	if p.FirstPort != 0 {
		if abi < NetABI {
			return fmt.Errorf("the kernel's Landlock is version %d; refusing connections needs version %d (Linux 6.7)", abi, NetABI)
		}
		attr.handledNet = unix.LANDLOCK_ACCESS_NET_CONNECT_TCP | unix.LANDLOCK_ACCESS_NET_BIND_TCP
	}
	if p.AbstractSockets && abi >= 6 {
		attr.scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET
	}
	rfd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if e != 0 {
		return fmt.Errorf("making the Landlock rule set: %w", e)
	}
	ruleset := int(rfd)
	defer unix.Close(ruleset)
	if err := addPathRights(ruleset, p.Root, unix.LANDLOCK_ACCESS_FS_READ_DIR); err != nil {
		return err
	}
	for _, path := range allowed {
		if err := addPath(ruleset, path, attr.handledFS); err != nil {
			return err
		}
	}
	// Port 0 stands for one the kernel chooses.
	for port := 0; attr.handledNet != 0 && port <= 65535; port++ {
		a := netPortAttr{allowed: attr.handledNet, port: uint64(port)}
		if port >= p.FirstPort && port <= p.LastPort {
			if port != p.ListenPort {
				continue
			}
			a.allowed = unix.LANDLOCK_ACCESS_NET_BIND_TCP
		}
		if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), ruleNetPort, uintptr(unsafe.Pointer(&a)), 0, 0, 0); e != 0 {
			return fmt.Errorf("allowing port %d: %w", port, e)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("setting no new privileges: %w", err)
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); e != 0 {
		return fmt.Errorf("applying the Landlock restriction: %w", e)
	}
	if p.FirstPort != 0 {
		return applyTCPOnly()
	}
	return nil
}

// addPath gives path, and everything beneath it if it is a folder, every
// right in handled. A path that has gone, or cannot be opened, is left out
// and so stays denied.
func addPath(ruleset int, path string, handled uint64) error {
	return addPathRights(ruleset, path, handled)
}

// addPathRights gives path the rights given, less those a file cannot
// have if it is not a folder.
func addPathRights(ruleset int, path string, rights uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		rights &= fileRights
	}
	a := unix.LandlockPathBeneathAttr{Allowed_access: rights, Parent_fd: int32(fd)}
	if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&a)), 0, 0, 0); e != 0 {
		return fmt.Errorf("allowing %s: %w", path, e)
	}
	return nil
}

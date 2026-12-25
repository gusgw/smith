package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// The mounts of a running box are changed from inside its mount namespace.
// The programs mount and umount cannot do it all: entered into that
// namespace alone, they find no table of their own mounts in the box's
// /proc, and then refuse a mounted file ("No such file or directory"). So
// the root service runs itself for each change, as
//
//	PROGRAM in-box LEADER part|unmount PATH
//
// and makes the kernel's own call there (InBox).

// InBoxCommand is the first argument of such a run.
const InBoxCommand = "in-box"

// inBox makes one change to the mounts of a box.
func (n Nspawn) inBox(ctx context.Context, leader, change, path string) error {
	self := n.Self
	if self == "" {
		var err error
		if self, err = os.Executable(); err != nil {
			return err
		}
	}
	if out, err := n.R.Run(ctx, self, InBoxCommand, leader, change, path); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// InBox makes the change that the arguments after InBoxCommand name, in the
// mount namespace of the process LEADER. The process must end after it: one
// of its threads stays in the box's namespace.
func InBox(args []string) error {
	if len(args) != 3 {
		return errors.New("give the box's first process, the change and the path")
	}
	fd, err := unix.Open("/proc/"+args[0]+"/ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("finding the box: %w", err)
	}
	defer unix.Close(fd)
	runtime.LockOSThread()
	// A thread that shares its folder with others cannot change namespace.
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return err
	}
	if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("entering the box: %w", err)
	}
	switch args[1] {
	case "part":
		err = unix.Mount("", args[2], "", unix.MS_SLAVE|unix.MS_REC, "")
	case "unmount":
		err = unix.Unmount(args[2], unix.UMOUNT_NOFOLLOW)
	default:
		return fmt.Errorf("%q is not a change to a box", args[1])
	}
	switch {
	case errors.Is(err, unix.EINVAL):
		return errors.New("nothing is mounted there, or it is there since the box started")
	case errors.Is(err, unix.EBUSY):
		return errors.New("it is in use")
	}
	return err
}

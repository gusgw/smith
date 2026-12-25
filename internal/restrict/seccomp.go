package restrict

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Landlock's rules on ports cover only sockets the kernel makes as plain
// TCP. A multipath TCP socket speaks to an ordinary TCP server without
// being one, and so passes them by, as does an SMC socket. tcpOnly closes
// that gap with a system-call filter: a stream socket for the internet is
// plain TCP or it is not made. io_uring, which can make sockets without
// the filter's seeing them, is refused as if the kernel lacked it, as other
// container programs do.

// arch is what the filter needs to know of one kind of system call.
type arch struct {
	audit      uint32 // the kernel's name for it, AUDIT_ARCH_*
	socket     uint32 // the numbers of its calls
	ioUring    uint32
	socketcall uint32 // an old call that makes any socket, or 0
}

// arches are the kinds of system call that programs on each of Go's
// architectures can make: its own, and its 32-bit forerunner's.
var arches = map[string][]arch{
	"amd64": {
		{audit: unix.AUDIT_ARCH_X86_64, socket: 41, ioUring: 425},
		{audit: unix.AUDIT_ARCH_I386, socket: 359, ioUring: 425, socketcall: 102},
	},
	"arm64": {
		{audit: unix.AUDIT_ARCH_AARCH64, socket: 198, ioUring: 425},
		{audit: unix.AUDIT_ARCH_ARM, socket: 281, ioUring: 425},
	},
}

// Offsets into the kernel's seccomp_data, on a little-endian machine.
const (
	dataNr   = 0
	dataArch = 4
	dataArgs = 16 // eight bytes for each argument, the low half first
)

// x32 marks a system call of the x32 form, whose numbers are otherwise
// x86-64's.
const x32 = 0x40000000

// tcpOnly is the filter's program for one of Go's architectures.
func tcpOnly(goarch string) ([]unix.SockFilter, error) {
	kinds, ok := arches[goarch]
	if !ok {
		return nil, fmt.Errorf("no system-call filter is written for %s", goarch)
	}
	const (
		load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		and  = unix.BPF_ALU | unix.BPF_AND | unix.BPF_K
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
	)
	allow := unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW}
	errno := func(e unix.Errno) unix.SockFilter {
		return unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(e)}
	}
	var prog []unix.SockFilter
	for _, a := range kinds {
		block := []unix.SockFilter{
			{Code: load, K: dataNr},
			{Code: and, K: ^uint32(x32)},
			{Code: jeq, K: a.ioUring, Jf: 1},
			errno(unix.ENOSYS),
		}
		if a.socketcall != 0 {
			// Its arguments are in memory, where a filter cannot read
			// them; C libraries of the last ten years use socket.
			block = append(block, unix.SockFilter{Code: jeq, K: a.socketcall, Jf: 1}, errno(unix.ENOSYS))
		}
		block = append(block,
			unix.SockFilter{Code: jeq, K: a.socket, Jt: 1},
			allow,
			unix.SockFilter{Code: load, K: dataArgs}, // the family
			unix.SockFilter{Code: jeq, K: unix.AF_INET, Jt: 2},
			unix.SockFilter{Code: jeq, K: unix.AF_INET6, Jt: 1},
			allow,
			unix.SockFilter{Code: load, K: dataArgs + 8}, // the type, less its flags
			unix.SockFilter{Code: and, K: 0xf},
			unix.SockFilter{Code: jeq, K: unix.SOCK_STREAM, Jt: 1},
			allow,
			unix.SockFilter{Code: load, K: dataArgs + 16}, // the protocol
			unix.SockFilter{Code: jeq, K: 0, Jt: 1},
			unix.SockFilter{Code: jeq, K: unix.IPPROTO_TCP, Jf: 1},
			allow,
			errno(unix.EPROTONOSUPPORT),
		)
		prog = append(prog, unix.SockFilter{Code: load, K: dataArch},
			unix.SockFilter{Code: jeq, K: a.audit, Jf: uint8(len(block))})
		prog = append(prog, block...)
	}
	return append(prog, allow), nil
}

// applyTCPOnly puts the filter on the calling thread, which must have no
// new privileges set.
func applyTCPOnly() error {
	prog, err := tcpOnly(runtime.GOARCH)
	if err != nil {
		return err
	}
	p := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&p)), 0, 0); err != nil {
		return fmt.Errorf("applying the system-call filter: %w", err)
	}
	runtime.KeepAlive(prog)
	return nil
}

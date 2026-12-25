package restrict

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

// The filter's answer for every kind of call it is written for, worked out
// here as the kernel works it out, since one machine can make only its own.
func TestTheFilterAllowsOnlyPlainTCP(t *testing.T) {
	const allow = uint32(unix.SECCOMP_RET_ALLOW)
	errno := func(e unix.Errno) uint32 { return unix.SECCOMP_RET_ERRNO | uint32(e) }
	stream := uint32(unix.SOCK_STREAM | unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK)
	for _, c := range []struct {
		what, goarch string
		arch, nr     uint32
		args         [3]uint32
		want         uint32
	}{
		{"TCP", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_INET, stream, 0}, allow},
		{"TCP by its name", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_INET6, stream, unix.IPPROTO_TCP}, allow},
		{"multipath TCP", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, errno(unix.EPROTONOSUPPORT)},
		{"multipath TCP, version 6", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_INET6, unix.SOCK_STREAM, unix.IPPROTO_MPTCP}, errno(unix.EPROTONOSUPPORT)},
		{"SMC", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_INET, stream, 256}, errno(unix.EPROTONOSUPPORT)},
		{"multipath TCP by the x32 call", "amd64", unix.AUDIT_ARCH_X86_64, x32 | 41, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, errno(unix.EPROTONOSUPPORT)},
		{"UDP", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_UDP}, allow},
		{"a Unix socket", "amd64", unix.AUDIT_ARCH_X86_64, 41, [3]uint32{unix.AF_UNIX, stream, 0}, allow},
		{"io_uring", "amd64", unix.AUDIT_ARCH_X86_64, 425, [3]uint32{}, errno(unix.ENOSYS)},
		{"reading", "amd64", unix.AUDIT_ARCH_X86_64, 0, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, allow},
		{"a 32-bit program's TCP", "amd64", unix.AUDIT_ARCH_I386, 359, [3]uint32{unix.AF_INET, stream, 0}, allow},
		{"a 32-bit program's multipath TCP", "amd64", unix.AUDIT_ARCH_I386, 359, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, errno(unix.EPROTONOSUPPORT)},
		{"a 32-bit program's old call", "amd64", unix.AUDIT_ARCH_I386, 102, [3]uint32{1}, errno(unix.ENOSYS)},
		{"a 32-bit program's io_uring", "amd64", unix.AUDIT_ARCH_I386, 425, [3]uint32{}, errno(unix.ENOSYS)},
		{"a 32-bit program's other calls", "amd64", unix.AUDIT_ARCH_I386, 41, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, allow},
		{"TCP on ARM", "arm64", unix.AUDIT_ARCH_AARCH64, 198, [3]uint32{unix.AF_INET, stream, 0}, allow},
		{"multipath TCP on ARM", "arm64", unix.AUDIT_ARCH_AARCH64, 198, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, errno(unix.EPROTONOSUPPORT)},
		{"multipath TCP on 32-bit ARM", "arm64", unix.AUDIT_ARCH_ARM, 281, [3]uint32{unix.AF_INET, stream, unix.IPPROTO_MPTCP}, errno(unix.EPROTONOSUPPORT)},
	} {
		prog, err := tcpOnly(c.goarch)
		if err != nil {
			t.Fatal(err)
		}
		data := make([]byte, 64)
		binary.LittleEndian.PutUint32(data[dataNr:], c.nr)
		binary.LittleEndian.PutUint32(data[dataArch:], c.arch)
		for i, a := range c.args {
			binary.LittleEndian.PutUint32(data[dataArgs+8*i:], a)
		}
		if got := runFilter(t, prog, data); got != c.want {
			t.Errorf("%s: %#x, want %#x", c.what, got, c.want)
		}
	}
	if _, err := tcpOnly("riscv64"); err == nil {
		t.Error("an architecture without a filter was accepted")
	}
}

// runFilter runs a filter's program over a system call's data.
func runFilter(t *testing.T, prog []unix.SockFilter, data []byte) uint32 {
	t.Helper()
	var a uint32
	for pc := 0; pc < len(prog); pc++ {
		switch i := prog[pc]; i.Code {
		case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
			a = binary.LittleEndian.Uint32(data[i.K:])
		case unix.BPF_ALU | unix.BPF_AND | unix.BPF_K:
			a &= i.K
		case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
			if a == i.K {
				pc += int(i.Jt)
			} else {
				pc += int(i.Jf)
			}
		case unix.BPF_RET | unix.BPF_K:
			return i.K
		default:
			t.Fatalf("instruction %d is not one the filter uses: %+v", pc, i)
		}
	}
	t.Fatal("the program ends without an answer")
	return 0
}

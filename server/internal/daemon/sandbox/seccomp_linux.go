//go:build linux

package sandbox

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

const seccompAuditArchOffset = 4
const seccompSyscallOffset = 0
const seccompArg0Offset = 16
const seccompX32SyscallBit = 0x40000000

func seccompArch() (uint32, error) {
	switch runtime.GOARCH {
	case "amd64":
		return 0xc000003e, nil // AUDIT_ARCH_X86_64
	case "arm64":
		return 0xc00000b7, nil // AUDIT_ARCH_AARCH64
	default:
		return 0, fmt.Errorf("sandbox: seccomp is unsupported on linux/%s", runtime.GOARCH)
	}
}

func seccompSyscalls() map[string]uint32 {
	return map[string]uint32{
		"bpf":               unix.SYS_BPF,
		"io_uring_setup":    unix.SYS_IO_URING_SETUP,
		"io_uring_enter":    unix.SYS_IO_URING_ENTER,
		"io_uring_register": unix.SYS_IO_URING_REGISTER,
		"kexec_load":        unix.SYS_KEXEC_LOAD,
		"kexec_file_load":   unix.SYS_KEXEC_FILE_LOAD,
		"ptrace":            unix.SYS_PTRACE,
		"mount":             unix.SYS_MOUNT,
		"umount2":           unix.SYS_UMOUNT2,
		"pivot_root":        unix.SYS_PIVOT_ROOT,
		"setns":             unix.SYS_SETNS,
		"unshare":           unix.SYS_UNSHARE,
		"clone3":            unix.SYS_CLONE3,
		"open_tree":         unix.SYS_OPEN_TREE,
		"move_mount":        unix.SYS_MOVE_MOUNT,
		"fsopen":            unix.SYS_FSOPEN,
		"fsconfig":          unix.SYS_FSCONFIG,
		"fsmount":           unix.SYS_FSMOUNT,
		"fspick":            unix.SYS_FSPICK,
		"mount_setattr":     unix.SYS_MOUNT_SETATTR,
	}
}

func seccompProgram() ([]unix.SockFilter, error) {
	arch, err := seccompArch()
	if err != nil {
		return nil, err
	}
	// Load and validate the audit architecture before interpreting syscall numbers.
	program := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompAuditArchOffset},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, K: arch},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompSyscallOffset},
		// x32 shares the x86_64 audit arch but uses a syscall-number bit.
		// Reject it so its alternate numbering cannot bypass the deny list.
		{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, Jf: 1, K: seccompX32SyscallBit},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
	}
	syscalls := seccompSyscalls()
	for _, name := range []string{"bpf", "io_uring_setup", "io_uring_enter", "io_uring_register", "kexec_load", "kexec_file_load", "ptrace", "mount", "umount2", "pivot_root", "setns", "unshare", "clone3", "open_tree", "move_mount", "fsopen", "fsconfig", "fsmount", "fspick", "mount_setattr"} {
		nr := syscalls[name]
		errno := uint32(unix.EPERM)
		// Go probes clone3 for thread creation. ENOSYS safely selects its
		// legacy clone fallback while still making clone3 unavailable.
		if name == "clone3" {
			errno = uint32(unix.ENOSYS)
		}
		program = append(program,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: nr},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | errno},
		)
	}
	// clone(CLONE_NEWUSER) is denied; other clone flags remain available to Go.
	program = append(program,
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 4, K: unix.SYS_CLONE},
		unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompArg0Offset},
		unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, Jf: 1, K: unix.CLONE_NEWUSER},
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: seccompSyscallOffset},
		unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	)
	return program, nil
}

func seccompFile() (*os.File, error) {
	program, err := seccompProgram()
	if err != nil {
		return nil, err
	}
	fd, err := unix.MemfdCreate("multica-seccomp", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("sandbox: create seccomp descriptor: %w", err)
	}
	file := os.NewFile(uintptr(fd), "multica-seccomp")
	buf := make([]byte, len(program)*unix.SizeofSockFilter)
	for i, ins := range program {
		off := i * unix.SizeofSockFilter
		binary.NativeEndian.PutUint16(buf[off:], ins.Code)
		buf[off+2], buf[off+3] = ins.Jt, ins.Jf
		binary.NativeEndian.PutUint32(buf[off+4:], ins.K)
	}
	if _, err := file.Write(buf); err != nil {
		file.Close()
		return nil, fmt.Errorf("sandbox: write seccomp program: %w", err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		file.Close()
		return nil, fmt.Errorf("sandbox: rewind seccomp program: %w", err)
	}
	return file, nil
}

// attachSeccomp adds bwrap's inherited filter fd after the pinned mount fds.
func attachSeccomp(args []string, pins []*os.File) ([]string, []*os.File, error) {
	filter, err := seccompFile()
	if err != nil {
		return nil, nil, err
	}
	fd := 3 + len(pins)
	sep := len(args) - len(pins) - 1
	// bwrap arguments end in -- and the command. Insert the option before --.
	for i := range args {
		if args[i] == "--" {
			sep = i
			break
		}
	}
	out := append([]string(nil), args[:sep]...)
	out = append(out, "--seccomp", strconv.Itoa(fd))
	out = append(out, args[sep:]...)
	return out, append(append([]*os.File(nil), pins...), filter), nil
}

func seccompDenies(program []unix.SockFilter, name string) bool {
	nr, ok := seccompSyscalls()[name]
	if !ok {
		return false
	}
	for i := 0; i+1 < len(program); i++ {
		if program[i].Code == unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K && program[i].K == nr && program[i+1].K&unix.SECCOMP_RET_ACTION_FULL == unix.SECCOMP_RET_ERRNO {
			return true
		}
	}
	return false
}

func seccompDeniesCloneUserNamespace(program []unix.SockFilter) bool {
	for i := 0; i+3 < len(program); i++ {
		if program[i].K == unix.SYS_CLONE && program[i+1].K == seccompArg0Offset && program[i+2].K == unix.CLONE_NEWUSER && program[i+3].K == unix.SECCOMP_RET_ERRNO|uint32(unix.EPERM) {
			return true
		}
	}
	return false
}

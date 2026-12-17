//go:build linux

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSeccompProgramDeniesHighRiskSyscalls(t *testing.T) {
	program, err := seccompProgram()
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"bpf", "io_uring_setup", "io_uring_enter", "io_uring_register", "kexec_load", "kexec_file_load", "ptrace", "mount", "umount2", "pivot_root", "setns", "unshare", "clone3", "open_tree", "move_mount", "fsopen", "fsconfig", "fsmount", "fspick", "mount_setattr"} {
		if !seccompDenies(program, call) {
			t.Errorf("seccomp program allows %s", call)
		}
	}
	if !seccompDeniesCloneUserNamespace(program) {
		t.Error("seccomp program allows clone(CLONE_NEWUSER)")
	}
	if seccompDenies(program, "write") {
		t.Error("seccomp program denies write")
	}
}

func TestSeccompBwrapDeniesPtraceAndKeepsNormalCommand(t *testing.T) {
	l := newLauncher()
	requireSandbox(t, l)
	ly := newLayout(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range []string{"ptrace", "setns", "io-uring", "clone-userns"} {
		t.Run(probe, func(t *testing.T) {
			if probe == "clone-userns" {
				control := exec.Command("/usr/bin/true")
				control.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}
				if err := control.Run(); err != nil {
					t.Skipf("host does not permit the clone-userns control: %v", err)
				}
			}
			cmd := exec.Command(exe, "-test.run=^TestSeccompProbeHelper$")
			cmd.Env = []string{"MULTICA_SECCOMP_PROBE=" + probe}
			run, err := l.Wrap(cmd, Spec{
				WorkDir: ly.work, TempDir: ly.tmp, Home: ly.home,
				ReadOnly: []string{exe}, NoDaemonAPI: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer run.Close()
			out, err := cmd.CombinedOutput()
			run.Started()
			if err != nil || !strings.Contains(string(out), "SECCOMP_DENIED") {
				t.Fatalf("probe %s did not report seccomp denial: err=%v output=%q", probe, err, out)
			}
		})
	}
	if out, err := runSandbox(t, l, ly.spec("printf seccomp-ok")); err != nil || out != "seccomp-ok" {
		t.Fatalf("normal command failed under seccomp: output=%q err=%v", out, err)
	}
	if out, err := runSandbox(t, l, ly.spec("git --version")); err != nil || !strings.Contains(out, "git version") {
		t.Fatalf("git failed under seccomp: output=%q err=%v", out, err)
	}
}

// TestSeccompProbeHelper runs only as the child inside the bwrap integration test.
func TestSeccompProbeHelper(t *testing.T) {
	probe := os.Getenv("MULTICA_SECCOMP_PROBE")
	if probe == "" {
		return
	}
	var err error
	switch probe {
	case "ptrace":
		_, _, errno := syscall.RawSyscall(syscall.SYS_PTRACE, 0, 0, 0)
		if errno != 0 {
			err = errno
		}
	case "setns":
		_, _, errno := syscall.RawSyscall(unix.SYS_SETNS, ^uintptr(0), 0, 0)
		if errno != 0 {
			err = errno
		}
	case "io-uring":
		_, _, errno := syscall.RawSyscall(unix.SYS_IO_URING_SETUP, 1, 0, 0)
		if errno != 0 {
			err = errno
		}
	case "clone-userns":
		cmd := exec.Command("/usr/bin/true")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}
		err = cmd.Run()
	default:
		t.Fatalf("unknown probe %q", probe)
	}
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("probe %s: got %v, want EPERM", probe, err)
	}
	println("SECCOMP_DENIED")
}

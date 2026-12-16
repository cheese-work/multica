//go:build linux

package supervisor

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func verifyBinaryOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: unable to read file ownership", ErrInsecureBinary)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%w: binary owned by uid %d, expected %d", ErrInsecureBinary, st.Uid, os.Getuid())
	}
	if info.Mode().Perm()&0o020 != 0 && int(st.Gid) != os.Getgid() {
		return fmt.Errorf("%w: binary is group-writable by gid %d (expected %d)", ErrInsecureBinary, st.Gid, os.Getgid())
	}
	return nil
}

func ReadProcessIdentity(pid int) (ProcessIdentity, error) {
	if pid <= 0 {
		return ProcessIdentity{}, fmt.Errorf("invalid pid %d", pid)
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ProcessIdentity{}, err
	}
	// /proc/<pid>/stat format: pid (comm) state ppid pgrp ... starttime (field 22)
	// comm may contain spaces or parentheses, so locate the final ')'.
	s := string(raw)
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 || rparen+2 >= len(s) {
		return ProcessIdentity{}, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[rparen+2:])
	// After "(comm)", index 0 is field 3 (state), so field 5 (pgrp) is index 2
	// and field 22 (starttime) is index 19.
	if len(fields) <= 19 {
		return ProcessIdentity{}, fmt.Errorf("incomplete /proc/%d/stat", pid)
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return ProcessIdentity{}, fmt.Errorf("parse pgid for pid %d: %w", pid, err)
	}
	startToken := fields[19]
	if _, err := strconv.ParseUint(startToken, 10, 64); err != nil {
		return ProcessIdentity{}, fmt.Errorf("parse starttime for pid %d: %w", pid, err)
	}
	return ProcessIdentity{
		PID:        pid,
		StartToken: startToken,
		PGID:       pgid,
	}, nil
}

func CurrentProcessIdentity() (ProcessIdentity, error) {
	return ReadProcessIdentity(os.Getpid())
}

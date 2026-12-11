//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func protectPreviewHelper() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }

// Inputs come from the trusted task-local supervisor, not a repository URL.
// This prototype does not integrate or establish provenance for production.
type previewInputs struct {
	declared, isolated  bool
	kind, repositoryURL string
	blockStart, port    int
}

type previewProfile struct{ inputs previewInputs }

func newPreviewProfile(p previewInputs) (previewProfile, error) {
	if !p.declared {
		return previewProfile{}, errors.New("local-only: serving profile not declared")
	}
	if !p.isolated {
		return previewProfile{}, errors.New("local-only: serving profile not isolated")
	}
	if p.kind != "http" {
		return previewProfile{}, errors.New("local-only: requires declared HTTP profile")
	}
	if p.repositoryURL != "" {
		return previewProfile{}, errors.New("local-only: repository URL is not a target")
	}
	if p.blockStart < 41000 || p.blockStart > 48990 || p.port < p.blockStart || p.port >= p.blockStart+10 {
		return previewProfile{}, errors.New("local-only: preview port outside allocated block")
	}
	return previewProfile{inputs: p}, nil
}

// WrapPreview is a task-local prototype for a trusted supervisor. It creates
// the listener itself and never accepts a caller-provided file descriptor.
func (l *Launcher) WrapPreview(cmd *exec.Cmd, spec Spec, parent string, profile previewProfile) (*Run, string, error) {
	if l.Mode != ModeOn {
		return nil, "", errors.New("preview requires sandbox mode on")
	}
	if err := checkWrap(cmd, spec); err != nil {
		return nil, "", err
	}
	if _, err := newPreviewProfile(profile.inputs); err != nil {
		return nil, "", err
	}
	if !filepath.IsAbs(parent) || filepath.Clean(parent) != parent {
		return nil, "", errors.New("invalid private parent")
	}
	real, err := filepath.EvalSymlinks(parent)
	if err != nil || real != parent {
		return nil, "", errors.New("preview parent must not contain symlinks")
	}
	st, err := os.Stat(parent)
	if err != nil {
		return nil, "", err
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.IsDir() || st.Mode().Perm() != 0700 || stat.Uid != uint32(os.Geteuid()) {
		return nil, "", errors.New("preview parent is not private and owned")
	}
	dir, err := os.MkdirTemp(parent, "preview-")
	if err != nil {
		return nil, "", err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()
	for _, b := range spec.binds(l.bridgeExe()) {
		if within(dir, b.path) || within(b.path, dir) {
			return nil, "", errors.New("preview directory overlaps a sandbox mount")
		}
	}
	path := filepath.Join(dir, "relay.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, "", err
	}
	ln.SetUnlinkOnClose(false)
	f, err := ln.File()
	_ = ln.Close()
	if err != nil {
		return nil, "", err
	}
	spec.previewPort = profile.inputs.port
	run, err := l.Wrap(cmd, spec)
	if err != nil {
		_ = f.Close()
		return nil, "", fmt.Errorf("preview wrap: %w", err)
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	run.pins = append(run.pins, f)
	run.previewDir = dir
	keep = true
	return run, path, nil
}

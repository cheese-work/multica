package execenv

import "path/filepath"

const (
	codexHomeDirName       = "codex-home"
	codexSandboxBinDirName = ".sandbox-bin"

	// SandboxHomeDirName is the per-run HOME under a task env root when the
	// sandbox is on (see daemon.prepareRestrictedHome).
	SandboxHomeDirName = "home"
)

// SandboxHomeDisposableSubpaths returns the exact package-manager and build
// cache directories a sandboxed run leaves under its per-run HOME, relative to
// the task env root. Each is regenerable by the toolchain that wrote it and
// holds no credential, session or config. The bubblewrap sandbox keeps HOME
// private per task, so without reclaiming these every task re-pays a full
// cache (the Go module cache alone is hundreds of MiB) for as long as its task
// directory lives.
//
// This list is deliberately closed: credentials (.claude/, .claude.json,
// .codex), shell dotfiles and workdir/ are never members.
func SandboxHomeDisposableSubpaths() []string {
	rels := []string{
		".cache",
		"go",
		filepath.Join(".npm", "_cacache"),
		filepath.Join(".local", "share", "pnpm", "store"),
		filepath.Join(".cargo", "registry"),
		filepath.Join(".gradle", "caches"),
		filepath.Join(".m2", "repository"),
	}
	out := make([]string, len(rels))
	for i, rel := range rels {
		out[i] = filepath.Join(SandboxHomeDirName, rel)
	}
	return out
}

// ManagedReclaimableArtifactSubpaths returns daemon-owned, regenerable
// directories inside a task env root. Callers must match these as exact
// relative paths rather than basenames: a repository may legitimately contain
// a directory with the same leaf name.
func ManagedReclaimableArtifactSubpaths() []string {
	managed := []string{
		filepath.Join(codexHomeDirName, codexSandboxBinDirName),
		filepath.Join(codexHomeDirName, ".tmp", "plugins"),
		filepath.Join(codexHomeDirName, ".tmp", "marketplaces"),
		filepath.Join(codexHomeDirName, "cache", "remote_plugin_catalog"),
	}
	return append(managed, SandboxHomeDisposableSubpaths()...)
}

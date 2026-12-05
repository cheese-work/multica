package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

const repositoryProgressScope = "real_git_worktrees_below_task_env_root_and_work_dir_excluding_codex_home"

const (
	repositoryProgressChanged   = "changed"
	repositoryProgressUnchanged = "unchanged"
	repositoryProgressUnknown   = "unknown"
)

// RepositoryProgress is a run-scoped, fail-closed summary of managed Git
// checkouts discovered below the task environment root.
type RepositoryProgress struct {
	SchemaVersion int                       `json:"schema_version"`
	State         string                    `json:"state"`
	Scope         string                    `json:"scope"`
	Complete      bool                      `json:"complete"`
	Reason        string                    `json:"reason,omitempty"`
	Repositories  []RepositoryProgressEntry `json:"repositories"`
}

type RepositoryProgressEntry struct {
	Path       string `json:"path"`
	BeforeHead string `json:"before_head,omitempty"`
	AfterHead  string `json:"after_head,omitempty"`
}

type repositoryHeadSnapshot struct {
	Repositories map[string]string
	Complete     bool
	Reason       string
	Scope        string
}

func captureRepositoryHeads(ctx context.Context, root, workDir, codexHome string, localWorktrees ...*execenv.LocalWorktree) (repositoryHeadSnapshot, error) {
	var localWorktree *execenv.LocalWorktree
	if len(localWorktrees) > 0 {
		localWorktree = localWorktrees[0]
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return repositoryHeadSnapshot{}, err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return repositoryHeadSnapshot{}, fmt.Errorf("task environment root unavailable: %w", err)
	}
	snapshot := repositoryHeadSnapshot{Repositories: make(map[string]string), Complete: true, Scope: repositoryProgressScope}
	var walkErr error
	roots := []struct{ path, prefix string }{{root, ""}}
	if workDir != "" {
		workDir, err = filepath.Abs(workDir)
		if err != nil {
			return repositoryHeadSnapshot{}, err
		}
		if workDir != root {
			if rel, relErr := filepath.Rel(root, workDir); relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				roots = append(roots, struct{ path, prefix string }{workDir, "work_dir"})
			}
		}
	}
	if codexHome != "" {
		codexHome, err = filepath.Abs(codexHome)
		if err != nil {
			return repositoryHeadSnapshot{}, err
		}
	}
	for _, scanRoot := range roots {
		info, statErr := os.Stat(scanRoot.path)
		if statErr != nil || !info.IsDir() {
			if statErr == nil {
				statErr = errors.New("not a directory")
			}
			snapshot.Complete = false
			snapshot.Reason = "repository_scope_scan_failed"
			walkErr = errors.Join(walkErr, fmt.Errorf("scan root %s unavailable: %w", scanRoot.prefix, statErr))
			continue
		}
		err = filepath.WalkDir(scanRoot.path, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				snapshot.Complete = false
				snapshot.Reason = "repository_scope_scan_failed"
				walkErr = errors.Join(walkErr, err)
				return nil
			}
			if path == scanRoot.path {
				return nil
			}
			if localWorktree != nil && path == localWorktree.Path {
				return filepath.SkipDir
			}
			if codexHome != "" && (path == codexHome || strings.HasPrefix(path, codexHome+string(filepath.Separator))) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				// The contract covers real directories under the task root. A symlink
				// can point at an additional checkout, so its presence makes coverage
				// unknown instead of silently claiming the scope was complete.
				snapshot.Complete = false
				snapshot.Reason = "unsupported_symlink_scope"
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Name() != ".git" {
				return nil
			}
			repo := filepath.Dir(path)
			rel, relErr := filepath.Rel(scanRoot.path, repo)
			if relErr != nil {
				snapshot.Complete = false
				snapshot.Reason = "repository_scope_scan_failed"
				walkErr = errors.Join(walkErr, relErr)
				return nil
			}
			cmd := execCommandContext(ctx, "git", "-C", repo, "rev-parse", "--verify", "HEAD")
			out, probeErr := cmd.Output()
			if probeErr != nil {
				snapshot.Complete = false
				snapshot.Reason = "repository_head_probe_failed"
				walkErr = errors.Join(walkErr, fmt.Errorf("probe %s: %w", rel, probeErr))
			} else {
				key := filepath.ToSlash(rel)
				if scanRoot.prefix != "" {
					key = scanRoot.prefix + "/" + key
				}
				snapshot.Repositories[key] = strings.TrimSpace(string(out))
			}
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			snapshot.Complete = false
			snapshot.Reason = "repository_scope_scan_failed"
			walkErr = errors.Join(walkErr, err)
		}
	}
	if localWorktree != nil {
		key := "local_worktree/" + localWorktree.Branch
		if localWorktree.Branch == "" {
			snapshot.Complete = false
			snapshot.Reason = "local_worktree_branch_missing"
		} else if _, err := os.Stat(localWorktree.Path); err == nil {
			snapshot.Repositories[key] = localWorktree.BaseCommit
		} else {
			cmd := execCommandContext(ctx, "git", "-C", localWorktree.GitRoot, "rev-parse", "--verify", "refs/heads/"+localWorktree.Branch)
			out, probeErr := cmd.Output()
			if probeErr != nil {
				snapshot.Complete = false
				snapshot.Reason = "local_worktree_branch_probe_failed"
				walkErr = errors.Join(walkErr, probeErr)
			} else {
				snapshot.Repositories[key] = strings.TrimSpace(string(out))
			}
		}
	}
	return snapshot, walkErr
}

// execCommandContext is a seam for tests that need a failed or truncated probe.
var execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

func compareRepositoryHeads(before, after repositoryHeadSnapshot) *RepositoryProgress {
	progress := &RepositoryProgress{SchemaVersion: 1, State: repositoryProgressUnknown, Scope: repositoryProgressScope, Repositories: []RepositoryProgressEntry{}}
	if !before.Complete || !after.Complete || before.Scope != repositoryProgressScope || after.Scope != repositoryProgressScope {
		progress.Reason = firstNonEmpty(after.Reason, before.Reason, "incomplete_repository_evidence")
		return progress
	}
	paths := make(map[string]struct{}, len(before.Repositories)+len(after.Repositories))
	for path := range before.Repositories {
		paths[path] = struct{}{}
	}
	for path := range after.Repositories {
		paths[path] = struct{}{}
	}
	orderedPaths := make([]string, 0, len(paths))
	for path := range paths {
		orderedPaths = append(orderedPaths, path)
	}
	sort.Strings(orderedPaths)
	for _, path := range orderedPaths {
		oldHead, hadOld := before.Repositories[path]
		newHead, hasNew := after.Repositories[path]
		if hadOld && hasNew && oldHead == newHead {
			continue
		}
		if hadOld && !hasNew {
			progress.Reason = "repository_disappeared_between_scans"
			return progress
		}
		progress.State = repositoryProgressChanged
		progress.Repositories = append(progress.Repositories, RepositoryProgressEntry{Path: path, BeforeHead: oldHead, AfterHead: newHead})
	}
	if progress.State == repositoryProgressUnknown {
		progress.State = repositoryProgressUnchanged
	}
	progress.Complete = true
	return progress
}

func unknownRepositoryProgress(reason string) *RepositoryProgress {
	return &RepositoryProgress{SchemaVersion: 1, State: repositoryProgressUnknown, Scope: repositoryProgressScope, Reason: reason, Repositories: []RepositoryProgressEntry{}}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return "unknown"
}

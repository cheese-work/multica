package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

func (d *Daemon) postTaskTerminalTrim(receipt execenv.TerminalReceipt, meta execenv.GCMeta) {
	d.postTaskTerminalTrimWithRootHook(receipt, meta, nil)
}

func (d *Daemon) postTaskTerminalTrimWithRootHook(receipt execenv.TerminalReceipt, meta execenv.GCMeta, afterClaim func()) {
	if receipt.TaskID == "" || receipt.WorkspaceID == "" || receipt.EnvRoot == "" || receipt.Disposition == "" {
		return
	}
	if d.environments.servesFrom(receipt.EnvRoot) {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "active_environment_service")
		return
	}
	release, ok := d.reserveEnvRootForGC(receipt.EnvRoot)
	if !ok {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "root_busy")
		return
	}
	defer release()

	rootPath, err := filepath.Abs(d.cfg.WorkspacesRoot)
	if err != nil {
		d.logger.Warn("post-task trim skipped", "task", receipt.TaskID, "reason", "invalid_workspaces_root", "error", err)
		return
	}
	workspaceRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		d.logger.Warn("post-task trim skipped", "task", receipt.TaskID, "reason", "workspaces_root_unavailable", "error", err)
		return
	}
	defer workspaceRoot.Close()
	envRoot, err := filepath.Abs(receipt.EnvRoot)
	if err != nil {
		return
	}
	rel, err := filepath.Rel(rootPath, envRoot)
	if err != nil || !filepath.IsLocal(rel) {
		d.logger.Warn("post-task trim skipped", "task", receipt.TaskID, "reason", "root_outside_workspaces")
		return
	}
	claim, pinnedInfo, err := execenv.LockEnvRootForReuse(workspaceRoot, rel, envRoot)
	if err != nil || claim == nil {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "cross_process_claim_unavailable", "error", err)
		return
	}
	defer claim.Release()
	if afterClaim != nil {
		afterClaim()
	}
	if d.isActiveEnvRoot(envRoot) || d.environments.servesFrom(envRoot) {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "root_became_active")
		return
	}
	pinned := claim.PinnedRoot()
	pathInfo, err := os.Stat(envRoot)
	if err != nil || !os.SameFile(pinnedInfo, pathInfo) {
		d.logger.Warn("post-task trim skipped", "task", receipt.TaskID, "reason", "root_replaced", "error", err)
		return
	}
	owner, err := execenv.ReadEnvRootOwnerRoot(pinned)
	if err != nil || owner == nil || owner.TaskID != receipt.TaskID || owner.WorkspaceID != receipt.WorkspaceID {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "task_owner_changed", "error", err)
		return
	}
	if err := execenv.ValidateEnvRootOwnerPath(rootPath, envRoot, *owner); err != nil {
		d.logger.Warn("post-task trim skipped", "task", receipt.TaskID, "reason", "owner_path_invalid", "error", err)
		return
	}
	provenance, err := execenv.ReadManagedEnvProvenanceRoot(pinned)
	if err != nil || provenance.WorkspaceID != receipt.WorkspaceID {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "managed_provenance_unconfirmed", "error", err)
		return
	}
	currentMeta, err := execenv.ReadGCMetaRoot(pinned)
	if err != nil || currentMeta.TaskID != receipt.TaskID || currentMeta.WorkspaceID != receipt.WorkspaceID {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "task_metadata_changed", "error", err)
		return
	}
	if currentMeta.LocalDirectory || currentMeta.Kind != execenv.GCKindIssue || strings.TrimSpace(currentMeta.IssueID) == "" {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "ineligible_workdir")
		return
	}
	if provenance.IssueID != currentMeta.IssueID {
		d.logger.Info("post-task trim skipped", "task", receipt.TaskID, "reason", "issue_provenance_changed")
		return
	}
	meta = *currentMeta
	meta.TerminalReceipt = &receipt
	if err := execenv.WriteGCMetaRoot(pinned, meta); err != nil {
		d.logger.Warn("post-task trim skipped", "task", receipt.TaskID, "reason", "receipt_write_failed", "error", err)
		return
	}
	if !d.cfg.GCPostTaskTrimEnabled {
		return
	}
	budget := d.cfg.GCPostTaskTrimTimeout
	if budget <= 0 {
		budget = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	removed, bytes, complete := d.sweepTaskArtifactsPinned(ctx, pinned, envRoot, newArtifactMatcher(d.cfg.GCArtifactPatterns, execenv.ManagedReclaimableArtifactSubpaths()))
	d.logger.Info("post-task trim finished", "task", receipt.TaskID, "artifacts_removed", removed, "bytes_reclaimed", bytes, "complete", complete)
}

func (d *Daemon) sweepTaskArtifactsPinned(ctx context.Context, root *os.Root, rootPath string, matcher artifactMatcher) (removed int, bytes int64, complete bool) {
	if root == nil || ctx.Err() != nil {
		return 0, 0, false
	}
	complete = true
	var visit func(string) error
	visit = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := readPinnedDir(root, dir)
		if err != nil {
			complete = false
			return nil
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.IsDir() || entry.Name() == ".git" {
				continue
			}
			rel := filepath.Join(dir, entry.Name())
			info, err := root.Lstat(rel)
			if err != nil {
				complete = false
				continue
			}
			if info.Mode()&linkedDirModes != 0 {
				continue
			}
			abs := filepath.Join(rootPath, rel)
			pattern, eligible, err := evaluateArtifact(ctx, rootPath, abs, matcher)
			if err != nil {
				complete = false
				continue
			}
			if pattern != "" {
				if !eligible {
					continue
				}
				pathInfo, err := os.Lstat(abs)
				if err != nil || !os.SameFile(info, pathInfo) {
					complete = false
					continue
				}
				size, err := pinnedTreeSize(ctx, root, rel)
				if err != nil {
					complete = false
					continue
				}
				if err := removePinnedTree(ctx, root, rel); err != nil {
					complete = false
					continue
				}
				removed++
				bytes += size
				d.logger.Info("post-task artifact removed", "path", abs, "pattern", pattern, "bytes", size)
				continue
			}
			if err := visit(rel); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit("."); err != nil {
		complete = false
	}
	return removed, bytes, complete
}

func pinnedTreeSize(ctx context.Context, root *os.Root, path string) (int64, error) {
	var total int64
	if strings.TrimSpace(path) == "" {
		return 0, errors.New("empty pinned path")
	}
	var visit func(string) error
	visit = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		entries, err := readPinnedDir(root, dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return context.Cause(ctx)
			}
			child := filepath.Join(dir, entry.Name())
			if entry.IsDir() && entry.Type()&linkedDirModes == 0 {
				if err := visit(child); err != nil {
					return err
				}
				continue
			}
			if entry.IsDir() || entry.Type()&linkedDirModes != 0 {
				continue
			}
			file, err := root.Open(child)
			if err != nil {
				return err
			}
			info, statErr := file.Stat()
			_ = file.Close()
			if statErr != nil {
				return statErr
			}
			if info.Mode().IsRegular() {
				total += info.Size()
			}
		}
		return nil
	}
	if err := visit(filepath.Clean(path)); err != nil {
		return 0, err
	}
	return total, nil
}

func removePinnedTree(ctx context.Context, root *os.Root, path string) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	entries, err := readPinnedDir(root, path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		child := filepath.Join(path, entry.Name())
		if entry.IsDir() && entry.Type()&linkedDirModes == 0 {
			if err := removePinnedTree(ctx, root, child); err != nil {
				return err
			}
		}
		if err := root.Remove(child); err != nil {
			return err
		}
	}
	return root.Remove(path)
}

func readPinnedDir(root *os.Root, path string) ([]os.DirEntry, error) {
	dir, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.ReadDir(-1)
}

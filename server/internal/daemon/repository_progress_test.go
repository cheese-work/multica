package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepositoryProgressDetectsSilentCommit(t *testing.T) {
	root := t.TempDir()
	repo := initProgressRepo(t, filepath.Join(root, "repos", "one"))
	start, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	commitProgressFile(t, repo, "silent change")
	end, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	got := compareRepositoryHeads(start, end)
	if got.State != repositoryProgressChanged || !got.Complete {
		t.Fatalf("progress = %+v, want complete changed", got)
	}
}

func TestRepositoryProgressReportsUnchanged(t *testing.T) {
	root := t.TempDir()
	initProgressRepo(t, filepath.Join(root, "repos", "one"))
	start, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	end, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	got := compareRepositoryHeads(start, end)
	if got.State != repositoryProgressUnchanged || !got.Complete {
		t.Fatalf("progress = %+v, want complete unchanged", got)
	}
}

func TestRepositoryProgressIncludesLocalDirectoryOutsideEnvironmentRoot(t *testing.T) {
	root := t.TempDir()
	workDir := t.TempDir()
	repo := initProgressRepo(t, filepath.Join(workDir, "project"))
	start, err := captureRepositoryHeads(context.Background(), root, workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	commitProgressFile(t, repo, "local_directory change")
	end, err := captureRepositoryHeads(context.Background(), root, workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	got := compareRepositoryHeads(start, end)
	if got.State != repositoryProgressChanged || !got.Complete || len(got.Repositories) != 1 {
		t.Fatalf("progress = %+v, want complete changed for external local_directory", got)
	}
}

func TestRepositoryProgressIgnoresCodexHomeSidecarSymlinks(t *testing.T) {
	root := t.TempDir()
	initProgressRepo(t, filepath.Join(root, "repo"))
	codexHome := filepath.Join(root, "codex-home")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(codexHome, "skills")); err != nil {
		t.Fatal(err)
	}
	got, err := captureRepositoryHeads(context.Background(), root, root, codexHome)
	if err != nil || !got.Complete || got.Reason != "" || len(got.Repositories) != 1 {
		t.Fatalf("snapshot = %+v, error = %v; want complete scan ignoring Codex sidecars", got, err)
	}
}

func TestRepositoryProgressSnapshotRunsAfterFinalizationCommit(t *testing.T) {
	root := t.TempDir()
	repo := initProgressRepo(t, filepath.Join(root, "repo"))
	start, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	finalize := func() { commitProgressFile(t, repo, "finalized leftovers") }
	var got *RepositoryProgress
	func() {
		defer func() {
			end, scanErr := captureRepositoryHeads(context.Background(), root, root, "")
			if scanErr != nil {
				t.Fatal(scanErr)
			}
			got = compareRepositoryHeads(start, end)
		}()
		defer finalize()
	}()
	if got.State != repositoryProgressChanged || !got.Complete {
		t.Fatalf("progress = %+v, want complete changed after finalization commit", got)
	}
}

func TestRepositoryProgressIncludesCheckoutCreatedDuringRun(t *testing.T) {
	root := t.TempDir()
	start, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	repo := initProgressRepo(t, filepath.Join(root, "new", "checkout"))
	end, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	got := compareRepositoryHeads(start, end)
	if got.State != repositoryProgressChanged || !got.Complete || len(got.Repositories) != 1 || got.Repositories[0].BeforeHead != "" {
		t.Fatalf("progress = %+v, want new checkout at %s", got, gitHeadForProgress(t, repo))
	}
}

func TestRepositoryProgressFailsClosedOnProbeError(t *testing.T) {
	root := t.TempDir()
	initProgressRepo(t, filepath.Join(root, "repos", "one"))
	start, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err != nil {
		t.Fatal(err)
	}
	end := repositoryHeadSnapshot{Repositories: map[string]string{}, Complete: false, Scope: repositoryProgressScope}
	got := compareRepositoryHeads(start, end)
	if got.State != repositoryProgressUnknown || got.Complete {
		t.Fatalf("progress = %+v, want incomplete unknown", got)
	}
}

func TestRepositoryProgressCaptureReportsGitProbeFailure(t *testing.T) {
	root := t.TempDir()
	repo := initProgressRepo(t, filepath.Join(root, "repos", "broken"))
	if err := os.Remove(filepath.Join(repo, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	got, err := captureRepositoryHeads(context.Background(), root, root, "")
	if err == nil || got.Complete || got.Reason != "repository_head_probe_failed" {
		t.Fatalf("snapshot = %+v, error = %v; want incomplete failed probe", got, err)
	}
}

func TestRepositoryProgressOlderRuntimeIsUnknown(t *testing.T) {
	got := unknownRepositoryProgress("runtime_did_not_report")
	if got.State != repositoryProgressUnknown || got.Complete || got.Reason != "runtime_did_not_report" {
		t.Fatalf("progress = %+v, want explicit legacy unknown", got)
	}
}

func initProgressRepo(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	gitProgress(t, path, "init", "-q")
	gitProgress(t, path, "config", "user.email", "test@example.invalid")
	gitProgress(t, path, "config", "user.name", "test")
	commitProgressFile(t, path, "initial")
	return path
}

func commitProgressFile(t *testing.T, repo, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	gitProgress(t, repo, "add", "tracked.txt")
	gitProgress(t, repo, "commit", "-q", "-m", body)
}

func gitHeadForProgress(t *testing.T, repo string) string {
	t.Helper()
	return gitProgress(t, repo, "rev-parse", "HEAD")
}

func gitProgress(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

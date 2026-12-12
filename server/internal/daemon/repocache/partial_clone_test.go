package repocache

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// createFilterableTestRepo builds a source repository that can actually serve
// partial clones, and returns the URL to clone it from.
//
// Two details matter. First, `git clone --filter` is silently ignored for a
// plain filesystem path — git takes the local hardlink shortcut instead of
// speaking the pack protocol — so the URL has to be file://. Second, the
// server side must opt into filtering via uploadpack.allowFilter, exactly as
// GitHub and GitLab do.
//
// The commits carry real file contents, because a blobless clone only differs
// from a full one in whether those blobs were transferred.
func createFilterableTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git setup failed: %s: %v", out, err)
		}
	}
	run("init", dir)
	run("-C", dir, "config", "uploadpack.allowFilter", "true")
	for _, name := range partialCloneTestFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("contents of "+name+"\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		run("-C", dir, "add", name)
		run("-C", dir, "commit", "-m", "add "+name)
	}
	return "file://" + dir
}

var partialCloneTestFiles = []string{"a.txt", "b.txt"}

// seedBloblessCache creates the workspace's bare cache for sourceRepo as a
// blobless partial clone, using the same two steps Cache.Sync performs for a
// cold miss. Returns the bare repo path.
func seedBloblessCache(t *testing.T, cache *Cache, workspaceID, sourceRepo string) string {
	t.Helper()
	barePath := filepath.Join(cache.root, workspaceID, bareDirName(sourceRepo))
	if err := os.MkdirAll(filepath.Dir(barePath), 0o755); err != nil {
		t.Fatalf("create workspace cache dir: %v", err)
	}
	if out, err := runGitCombinedOutput("clone", "--bare", "--filter=blob:none", sourceRepo, barePath); err != nil {
		t.Fatalf("seed blobless cache: %s: %v", out, err)
	}
	if err := ensureRemoteTrackingLayout(barePath); err != nil {
		t.Fatalf("ensure refspec: %v", err)
	}
	if !isPartialClone(barePath) {
		t.Fatal("seeded cache is not a partial clone; the filter was ignored")
	}
	return barePath
}

// assertCheckoutIsComplete fails if the working tree is missing any tracked
// file. `git status --porcelain` reports missing blobs as deletions, which is
// how a silently-broken partial checkout shows up.
func assertCheckoutIsComplete(t *testing.T, checkoutPath string) {
	t.Helper()
	out, err := runGitOutput("-C", checkoutPath, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	if status := strings.TrimSpace(string(out)); status != "" {
		t.Fatalf("checkout is not clean, tracked files are missing:\n%s", status)
	}
	for _, name := range partialCloneTestFiles {
		data, err := os.ReadFile(filepath.Join(checkoutPath, name))
		if err != nil {
			t.Fatalf("read %s from checkout: %v", name, err)
		}
		if got, want := string(data), "contents of "+name+"\n"; got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}

// The isolated-checkout path (Linux and Windows Codex) clones the cache with
// `git clone --local`. That command neither inherits a promisor remote's
// configuration nor refuses to run against an incomplete object store: it
// exits 0 and leaves every tracked file missing from the working tree. Without
// the promisor config restored on the new checkout, an agent starts work in
// what looks like a repository where someone deleted all the files.
func TestCreateIsolatedCheckoutFromPartialCacheHasFileContents(t *testing.T) {
	t.Parallel()
	sourceRepo := createFilterableTestRepo(t)
	cache := New(t.TempDir(), testLogger())
	seedBloblessCache(t, cache, "ws-1", sourceRepo)

	result, err := cache.CreateWorktree(WorktreeParams{
		WorkspaceID:         "ws-1",
		RepoURL:             sourceRepo,
		WorkDir:             t.TempDir(),
		AgentName:           "Linux Codex",
		TaskID:              "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
		IsolatedGitMetadata: true,
	})
	if err != nil {
		t.Fatalf("CreateWorktree failed: %v", err)
	}
	assertCheckoutIsComplete(t, result.Path)

	// The checkout must keep resolving blobs on its own once the cache is out
	// of the picture, so origin stays the real remote and carries the
	// promisor marker.
	origin, err := runGitOutput("-C", result.Path, "remote", "get-url", "origin")
	if err != nil {
		t.Fatalf("get origin URL: %v", err)
	}
	if got := strings.TrimSpace(string(origin)); got != sourceRepo {
		t.Fatalf("origin URL = %q, want %q", got, sourceRepo)
	}
	if !isPartialClone(result.Path) {
		t.Fatal("isolated checkout of a partial cache must be marked as a partial clone")
	}
}

// A workdir created while the cache was still complete, then reused after the
// cache became partial, must be repaired on reuse rather than left
// half-populated.
func TestReusedIsolatedCheckoutRepairsPromisorConfig(t *testing.T) {
	t.Parallel()
	sourceRepo := createFilterableTestRepo(t)
	cache := New(t.TempDir(), testLogger())
	seedBloblessCache(t, cache, "ws-1", sourceRepo)

	params := WorktreeParams{
		WorkspaceID:         "ws-1",
		RepoURL:             sourceRepo,
		WorkDir:             t.TempDir(),
		AgentName:           "Linux Codex",
		TaskID:              "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
		IsolatedGitMetadata: true,
	}
	first, err := cache.CreateWorktree(params)
	if err != nil {
		t.Fatalf("first CreateWorktree failed: %v", err)
	}
	if err := runGit("-C", first.Path, "config", "--unset", "remote.origin.promisor"); err != nil {
		t.Fatalf("unset promisor: %v", err)
	}

	second, err := cache.CreateWorktree(params)
	if err != nil {
		t.Fatalf("second CreateWorktree failed: %v", err)
	}
	if !isPartialClone(second.Path) {
		t.Fatal("reused isolated checkout must have its promisor config restored")
	}
	assertCheckoutIsComplete(t, second.Path)
}

// The linked-worktree path used by every other runtime shares the cache's own
// object store and config, so it lazily fetches without any extra wiring. This
// pins that difference so the promisor handling is not "fixed" by pushing it
// into the shared cache later.
func TestCreateWorktreeFromPartialCacheHasFileContents(t *testing.T) {
	t.Parallel()
	sourceRepo := createFilterableTestRepo(t)
	cache := New(t.TempDir(), testLogger())
	seedBloblessCache(t, cache, "ws-1", sourceRepo)

	result, err := cache.CreateWorktree(WorktreeParams{
		WorkspaceID: "ws-1",
		RepoURL:     sourceRepo,
		WorkDir:     t.TempDir(),
		AgentName:   "tester",
		TaskID:      "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
	})
	if err != nil {
		t.Fatalf("CreateWorktree failed: %v", err)
	}
	assertCheckoutIsComplete(t, result.Path)
}

func TestIsPartialClone(t *testing.T) {
	t.Parallel()
	sourceRepo := createFilterableTestRepo(t)
	cache := New(t.TempDir(), testLogger())

	if err := cache.Sync("ws-1", []RepoInfo{{URL: sourceRepo}}); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if isPartialClone(cache.Lookup("ws-1", sourceRepo)) {
		t.Fatal("an ordinary full cache must not be reported as a partial clone")
	}

	blobless := seedBloblessCache(t, New(t.TempDir(), testLogger()), "ws-2", sourceRepo)
	if !isPartialClone(blobless) {
		t.Fatal("a blobless cache must be reported as a partial clone")
	}
	if isPartialClone(filepath.Join(t.TempDir(), "does-not-exist")) {
		t.Fatal("a missing repository must not be reported as a partial clone")
	}
}

// A blobless bare cache retains remote-tracking refs for branches that may
// later be force-pushed or deleted on the origin server so their unreferenced
// blobs can no longer be lazily fetched from the promisor remote. Syncing an
// isolated checkout (new or reused) must transfer refs with blob:none filtering
// and fall back cleanly to origin when a cached ref hits a missing promisor
// object, so checkout and local `git merge-base --is-ancestor` checks succeed.
func TestPartialCloneIsolatedCheckoutAndMergeAncestrySurviveMissingPromisorObjects(t *testing.T) {
	t.Parallel()
	sourceURL := createFilterableTestRepo(t)
	sourceDir := strings.TrimPrefix(sourceURL, "file://")

	gitInSource := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", sourceDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}

	defaultRef := gitInSource("symbolic-ref", "--short", "HEAD")

	// Create a feature branch and merge it into the default branch (the exact
	// post-merge closeout shape verified by `git merge-base --is-ancestor`).
	gitInSource("checkout", "-b", "feature-merged")
	if err := os.WriteFile(filepath.Join(sourceDir, "merged.txt"), []byte("merged feature\n"), 0o644); err != nil {
		t.Fatalf("write merged.txt: %v", err)
	}
	gitInSource("add", "merged.txt")
	gitInSource("commit", "-m", "add merged feature")
	mergedHead := gitInSource("rev-parse", "HEAD")

	gitInSource("checkout", defaultRef)
	gitInSource("merge", "--no-ff", "-m", "merge feature-merged", "feature-merged")
	gitInSource("branch", "-D", "feature-merged")

	// Also create a short-lived branch whose blob will be deleted and pruned on
	// origin after the blobless cache records its commit header.
	gitInSource("checkout", "-b", "ephemeral-stale")
	if err := os.WriteFile(filepath.Join(sourceDir, "ephemeral.txt"), []byte("ephemeral promisor blob that origin will prune\n"), 0o644); err != nil {
		t.Fatalf("write ephemeral.txt: %v", err)
	}
	gitInSource("add", "ephemeral.txt")
	gitInSource("commit", "-m", "ephemeral branch")
	gitInSource("checkout", defaultRef)

	cache := New(t.TempDir(), testLogger())
	barePath := seedBloblessCache(t, cache, "ws-promisor", sourceURL)

	// Delete the ephemeral branch on origin and prune its unreferenced blob so
	// any unfiltered fetch from barePath fails with "could not fetch ... from
	// promisor remote" / "bad pack header".
	gitInSource("branch", "-D", "ephemeral-stale")
	gitInSource("reflog", "expire", "--expire=now", "--all")
	gitInSource("gc", "--prune=now")

	workDir := t.TempDir()
	params := WorktreeParams{
		WorkspaceID:         "ws-promisor",
		RepoURL:             sourceURL,
		WorkDir:             workDir,
		AgentName:           "closeout-agent",
		TaskID:              "11111111-2222-3333-4444-555555555555",
		IsolatedGitMetadata: true,
	}
	first, err := cache.CreateWorktree(params)
	if err != nil {
		t.Fatalf("fresh isolated CreateWorktree failed on missing promisor blob: %v", err)
	}
	assertCheckoutIsComplete(t, first.Path)
	if err := runGit("-C", first.Path, "merge-base", "--is-ancestor", mergedHead, "origin/"+defaultRef); err != nil {
		t.Fatalf("merge-base --is-ancestor failed on fresh checkout: %v", err)
	}

	// Land a second merged PR on origin AND leave a broken stale remote ref in
	// barePath whose tree/commit object is missing locally and pruned on origin,
	// exercising the reused-checkout fallback path.
	gitInSource("checkout", "-b", "feature-second")
	if err := os.WriteFile(filepath.Join(sourceDir, "second.txt"), []byte("second merged feature\n"), 0o644); err != nil {
		t.Fatalf("write second.txt: %v", err)
	}
	gitInSource("add", "second.txt")
	gitInSource("commit", "-m", "add second feature")
	secondMergedHead := gitInSource("rev-parse", "HEAD")
	gitInSource("checkout", defaultRef)
	gitInSource("merge", "--no-ff", "-m", "merge feature-second", "feature-second")
	gitInSource("branch", "-D", "feature-second")

	// Inject a stale remote-tracking ref in barePath whose tree was pruned on
	// origin (simulating a broken promisor tree/commit in the shared cache).
	gitInSource("checkout", "--orphan", "broken-tree-branch")
	if err := os.WriteFile(filepath.Join(sourceDir, "ghost.txt"), []byte("ghost tree content\n"), 0o644); err != nil {
		t.Fatalf("write ghost.txt: %v", err)
	}
	gitInSource("add", "ghost.txt")
	gitInSource("commit", "-m", "orphan commit")
	ghostCommit := gitInSource("rev-parse", "HEAD")
	ghostTree := gitInSource("rev-parse", "HEAD^{tree}")
	gitInSource("checkout", defaultRef)
	if err := runGit("-C", barePath, "fetch", "--filter=tree:0", "--no-tags", sourceURL, ghostCommit+":refs/remotes/origin/broken-tree-branch"); err != nil {
		t.Fatalf("seed broken-tree ref in bare cache: %v", err)
	}
	gitInSource("branch", "-D", "broken-tree-branch")
	gitInSource("reflog", "expire", "--expire=now", "--all")
	gitInSource("gc", "--prune=now")
	if err := runGit("-C", barePath, "cat-file", "-e", ghostTree); err == nil {
		t.Fatal("precondition: ghost tree should be absent from bare cache")
	}

	params.TaskID = "66666666-7777-8888-9999-aaaaaaaaaaaa"
	params.Fresh = true
	second, err := cache.CreateWorktree(params)
	if err != nil {
		t.Fatalf("reused isolated CreateWorktree failed on broken promisor cache ref: %v", err)
	}
	if err := runGit("-C", second.Path, "merge-base", "--is-ancestor", secondMergedHead, "origin/"+defaultRef); err != nil {
		t.Fatalf("merge-base --is-ancestor failed for second merge on reused checkout: %v", err)
	}

	// Re-inject a broken promisor ref in barePath and verify a fresh
	// SharedObjects (alternates-backed) isolated checkout also falls back to
	// origin and verifies merge ancestry cleanly.
	if err := runGit("-C", barePath, "update-ref", "refs/remotes/origin/broken-tree-again", ghostCommit); err != nil {
		t.Fatalf("re-seed broken-tree ref in bare cache: %v", err)
	}
	sharedOut, err := cache.CreateWorktree(WorktreeParams{
		WorkspaceID:         "ws-promisor",
		RepoURL:             sourceURL,
		WorkDir:             t.TempDir(),
		AgentName:           "closeout-shared",
		TaskID:              "bbbbbbbb-cccc-dddd-eeee-ffffffffffff",
		IsolatedGitMetadata: true,
		SharedObjects:       true,
	})
	if err != nil {
		t.Fatalf("shared-objects isolated CreateWorktree failed on broken promisor cache ref: %v", err)
	}
	if err := runGit("-C", sharedOut.Path, "merge-base", "--is-ancestor", secondMergedHead, "origin/"+defaultRef); err != nil {
		t.Fatalf("merge-base --is-ancestor failed on shared-objects checkout: %v", err)
	}
}

func TestSyncWithPartialCloneEnabled(t *testing.T) {
	t.Parallel()
	sourceRepo := createFilterableTestRepo(t)
	cache := New(t.TempDir(), testLogger())
	cache.SetPartialClone(true)

	if err := cache.Sync("ws-1", []RepoInfo{{URL: sourceRepo}}); err != nil {
		t.Fatalf("sync with partial clone enabled failed: %v", err)
	}
	barePath := cache.Lookup("ws-1", sourceRepo)
	if barePath == "" {
		t.Fatal("expected bare repo cache to exist")
	}
	if !isPartialClone(barePath) {
		t.Fatal("expected bare cache cloned from filterable remote to be a partial clone")
	}

	// Both linked worktrees and isolated checkouts must resolve all file contents.
	wt, err := cache.CreateWorktree(WorktreeParams{
		WorkspaceID: "ws-1",
		RepoURL:     sourceRepo,
		WorkDir:     t.TempDir(),
		AgentName:   "tester",
		TaskID:      "11111111-1111-1111-1111-111111111111",
	})
	if err != nil {
		t.Fatalf("linked CreateWorktree failed: %v", err)
	}
	assertCheckoutIsComplete(t, wt.Path)

	isolated, err := cache.CreateWorktree(WorktreeParams{
		WorkspaceID:         "ws-1",
		RepoURL:             sourceRepo,
		WorkDir:             t.TempDir(),
		AgentName:           "tester",
		TaskID:              "22222222-2222-2222-2222-222222222222",
		IsolatedGitMetadata: true,
	})
	if err != nil {
		t.Fatalf("isolated CreateWorktree failed: %v", err)
	}
	assertCheckoutIsComplete(t, isolated.Path)
}

func TestSyncPartialCloneFallsBackWhenRemoteDisallowsFilter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %s: %v", args, out, err)
		}
	}
	run("init", dir)
	run("-C", dir, "config", "uploadpack.allowFilter", "false")
	for _, name := range partialCloneTestFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("contents of "+name+"\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		run("-C", dir, "add", name)
		run("-C", dir, "-c", "commit.gpgsign=false", "commit", "-m", "add "+name)
	}
	sourceRepo := "file://" + dir

	cache := New(t.TempDir(), testLogger())
	cache.SetPartialClone(true)
	if err := cache.Sync("ws-1", []RepoInfo{{URL: sourceRepo}}); err != nil {
		t.Fatalf("sync against non-filterable remote should succeed via fallback: %v", err)
	}
	barePath := cache.Lookup("ws-1", sourceRepo)
	if barePath == "" {
		t.Fatal("expected bare repo cache to exist after fallback")
	}
	if isPartialClone(barePath) {
		t.Fatal("cache cloned from non-filterable remote must not remain marked as a partial clone")
	}

	wt, err := cache.CreateWorktree(WorktreeParams{
		WorkspaceID: "ws-1",
		RepoURL:     sourceRepo,
		WorkDir:     t.TempDir(),
		AgentName:   "tester",
		TaskID:      "33333333-3333-3333-3333-333333333333",
	})
	if err != nil {
		t.Fatalf("CreateWorktree after fallback failed: %v", err)
	}
	assertCheckoutIsComplete(t, wt.Path)
}

func TestRunGitFetchPrunesDeletedRemoteBranches(t *testing.T) {
	t.Parallel()
	srcDir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %s: %v", args, out, err)
		}
	}
	run("init", "-b", "main", srcDir)
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("-C", srcDir, "add", "a.txt")
	run("-C", srcDir, "-c", "commit.gpgsign=false", "commit", "-m", "initial")
	run("-C", srcDir, "branch", "feat/ephemeral")

	cache := New(t.TempDir(), testLogger())
	if err := cache.Sync("ws-1", []RepoInfo{{URL: srcDir}}); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	barePath := cache.Lookup("ws-1", srcDir)
	if err := runGit("-C", barePath, "rev-parse", "--verify", "refs/remotes/origin/feat/ephemeral"); err != nil {
		t.Fatalf("expected remote tracking ref before delete: %v", err)
	}

	run("-C", srcDir, "branch", "-D", "feat/ephemeral")
	if err := cache.Fetch(barePath); err != nil {
		t.Fatalf("fetch failed: %v", err)
	}
	if err := runGit("-C", barePath, "rev-parse", "--verify", "refs/remotes/origin/feat/ephemeral"); err == nil {
		t.Fatal("expected deleted remote branch tracking ref to be pruned by git fetch --prune origin")
	}
}

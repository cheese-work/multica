//go:build linux

package daemon

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

const (
	twoProcEnvRoot = "GC_TWO_PROCESS_WORKSPACES_ROOT"
	twoProcEnvRepo = "GC_TWO_PROCESS_REPO"
	twoProcEnvHeld = "GC_TWO_PROCESS_HELD_ENV_ROOT"
	twoProcEnvOccu = "GC_TWO_PROCESS_OCCUPANCY_DIR"

	twoProcProbeRounds = 40

	// A real task's workspace and task identity: Prepare derives the env root
	// layout, owner marker and workdir from them exactly as a running task does.
	twoProcEnvWorkspace = "a05b0e10-ee7a-4603-a72d-a548b2390cb2"
	twoProcEnvTask      = "3f2b8c1e-5a4d-4e7b-9c10-2d6a7b8c9d01"

	// Environment of the git shim (see installGitShim).
	shimEnvReal = "GC_SHIM_REAL"
	shimEnvOcc  = "GC_SHIM_OCC"
	shimEnvBare = "GC_SHIM_BARE"
)

// gitShimScript wraps the git that repocache really spawns. A mutation of the
// shared bare repo (fetch, worktree add/prune, gc, repack, prune, pack-refs)
// claims one machine-wide occupancy slot with an atomic mkdir for the whole
// run of the real git and logs itself afterwards. A mutation that finds the
// slot taken is another process inside a repo mutation at the same moment: it
// is written to the violations file. The 20ms sleep inside the slot widens the
// window so a lock that stopped serializing is caught, not missed by luck.
const gitShimScript = `#!/bin/sh
if [ -n "$GC_SHIM_ACTIVE" ]; then exec "$GC_SHIM_REAL" "$@"; fi
sub=""; second=""; skip=0
for a in "$@"; do
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  if [ -n "$sub" ]; then second=$a; break; fi
  case "$a" in
    -c|-C) skip=1 ;;
    -*) ;;
    *) sub=$a ;;
  esac
done
case "$sub" in
  fetch|worktree|gc|repack|prune|pack-refs) ;;
  *) exec "$GC_SHIM_REAL" "$@" ;;
esac
case " $* " in
  *"$GC_SHIM_BARE"*) ;;
  *) exec "$GC_SHIM_REAL" "$@" ;;
esac
GC_SHIM_ACTIVE=1; export GC_SHIM_ACTIVE
if mkdir "$GC_SHIM_OCC/busy" 2>/dev/null; then
  sleep 0.02
  "$GC_SHIM_REAL" "$@"; rc=$?
  echo "$PPID $sub $second" >> "$GC_SHIM_OCC/log"
  rmdir "$GC_SHIM_OCC/busy"
  exit $rc
fi
echo "$PPID $sub $second" >> "$GC_SHIM_OCC/violations"
exec "$GC_SHIM_REAL" "$@"
`

// installGitShim puts the instrumented git first on PATH for this process and
// for every child it starts, and returns the directory the shim records into.
func installGitShim(t *testing.T, barePath string) string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not found: %v", err)
	}
	binDir, occ := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(gitShimScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(shimEnvReal, real)
	t.Setenv(shimEnvOcc, occ)
	t.Setenv(shimEnvBare, barePath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return occ
}

// shimMutations counts the git mutations of the shared bare repo each process
// completed, keyed by "<pid> <subcommand>", and returns the recorded overlaps.
func shimMutations(occ string) (counts map[string]int, violations []string) {
	counts = map[string]int{}
	if data, err := os.ReadFile(filepath.Join(occ, "log")); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if f := strings.Fields(l); len(f) >= 2 {
				counts[f[0]+" "+f[1]]++
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(occ, "violations")); err == nil {
		violations = strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	return counts, violations
}

// lockInodes maps every cross-process lock file under the repo cache root to
// its inode. The files are created once and never unlinked or replaced, so an
// entry may appear but must never change.
func lockInodes(cacheRoot string) map[string]uint64 {
	out := map[string]uint64{}
	entries, err := os.ReadDir(filepath.Join(cacheRoot, ".locks"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			out[e.Name()] = st.Ino
		}
	}
	return out
}

// probeRepoLock takes the repo's cross-process lock rounds times and, while
// holding it, claims a shared occupancy marker with O_EXCL. A marker that
// already exists means another process was inside its critical section at the
// same time: the mutual exclusion the cache promises was broken. It returns
// how many times that happened and how many critical sections completed.
func probeRepoLock(cache *repocache.Cache, bare, dir string, rounds int) (violations, completed int) {
	marker := filepath.Join(dir, "occupied")
	for range rounds {
		_ = cache.WithRepoLockContext(context.Background(), bare, func() error {
			f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				violations++
				return nil
			}
			time.Sleep(2 * time.Millisecond)
			_ = f.Close()
			_ = os.Remove(marker)
			completed++
			return nil
		})
	}
	return violations, completed
}

// TestGCTwoProcessHelperWorker is not a test: it is the child worker
// generation of TestGCTwoProcessCheckoutFetchAgainstConcurrentGC. It joins the
// supervisor over inherited fd 3, holds a running task's .task_lock, and does
// real checkouts and fetches against the shared repo cache.
func TestGCTwoProcessHelperWorker(t *testing.T) {
	root := os.Getenv(twoProcEnvRoot)
	if root == "" {
		t.Skip("helper process only")
	}
	say := func(format string, args ...any) { fmt.Fprintf(os.Stdout, format+"\n", args...) }

	client := supervisor.NewServiceClient(os.NewFile(3, "supervisor"), "gen-child", 1)
	client.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := client.PublishOwnership(ctx, supervisor.OwnershipFacts{Seq: 1, Complete: true}); err != nil {
		say("ERR publish: %v", err)
		return
	}
	lock, err := os.OpenFile(filepath.Join(os.Getenv(twoProcEnvHeld), ".task_lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil || unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		say("ERR task lock: %v", err)
		return
	}
	cache := repocache.New(filepath.Join(root, ".repos"), slog.New(slog.DiscardHandler))
	repoURL := os.Getenv(twoProcEnvRepo)

	// A real environment root, prepared the way a running task's is: layout,
	// owner marker and workdir all come from execenv. The claim is dropped so
	// nothing but this open generation protects the root from the other
	// process's GC, as for a root only the draining generation serves from.
	rootParams := execenv.RootDirParams{
		WorkspacesRoot: root, WorkspaceID: twoProcEnvWorkspace, TaskID: twoProcEnvTask, IssueIdentifier: "CHE-1",
	}
	claim, err := execenv.ClaimEnvRoot(rootParams)
	if err != nil {
		say("ERR claim env root: %v", err)
		return
	}
	env, err := execenv.Prepare(execenv.PrepareParams{
		WorkspacesRoot: root, WorkspaceID: twoProcEnvWorkspace, TaskID: twoProcEnvTask, IssueIdentifier: "CHE-1",
		AgentName: "Child", EnvRootPreclaimed: true,
	}, slog.New(slog.DiscardHandler))
	claim.Release()
	if err != nil {
		say("ERR prepare env: %v", err)
		return
	}
	say("ENVROOT %s", env.RootDir)
	say("ENVWORK %s", env.WorkDir)
	say("READY")
	bare := cache.BarePath("ws1", repoURL)
	probeDone := make(chan [2]int, 1)
	go func() {
		v, c := probeRepoLock(cache, bare, os.Getenv(twoProcEnvOccu), twoProcProbeRounds)
		probeDone <- [2]int{v, c}
	}()
	for i := range 6 {
		if err := cache.Sync("ws1", []repocache.RepoInfo{{URL: repoURL}}); err != nil {
			say("ERR sync: %v", err)
		}
		// The first checkout lands in the prepared environment's workdir, as
		// `multica repo checkout` does for a running task.
		workDir := filepath.Join(root, "child-work", fmt.Sprint(i))
		if i == 0 {
			workDir = env.WorkDir
		}
		if _, err := cache.CreateWorktree(repocache.WorktreeParams{
			WorkspaceID: "ws1", RepoURL: repoURL, WorkDir: workDir,
			AgentName: "Child", TaskID: fmt.Sprintf("00000000-0000-0000-0000-0000000001%02d", i),
		}); err != nil {
			say("ERR checkout %d: %v", i, err)
		}
	}
	pr := <-probeDone
	say("PROBE %d %d", pr[0], pr[1])
	say("DONE")
	// On the parent's command, take the canonical repo lock for the shared
	// bare repo and hold it until the parent kills this process: the crash
	// happens while the lock is held, not after the work is over.
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		say("ERR waiting for hold command: %v", err)
		return
	}
	if err := cache.WithRepoLockContext(ctx, bare, func() error {
		say("HOLDING")
		time.Sleep(time.Minute)
		return nil
	}); err != nil {
		say("ERR hold repo lock: %v", err)
	}
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", dir}, {"-C", dir, "commit", "--allow-empty", "-m", "initial"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git setup failed: %s: %v", out, err)
		}
	}
}

// Two real worker processes of one profile (this test process and a child
// process) check out and fetch the same local git repo while GC runs in this
// one. While the child generation is open GC must retain every root; once it
// is dead (SIGKILL) the lock it held is free and GC resumes and reclaims.
func TestGCTwoProcessCheckoutFetchAgainstConcurrentGC(t *testing.T) {
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 4})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	d := newGCTestDaemon(t, http.NewServeMux())
	d.cfg.GCOrphanTTL = time.Hour
	root := d.cfg.WorkspacesRoot
	repoURL := t.TempDir()
	gitInit(t, repoURL)
	repoCacheRoot := filepath.Join(root, ".repos")
	gitOcc := installGitShim(t, repocache.New(repoCacheRoot, slog.New(slog.DiscardHandler)).BarePath("ws1", repoURL))

	old := time.Now().Add(-48 * time.Hour)
	mkRoot := func(name string) string {
		dir := createTaskDir(t, root, "ws1", name, nil)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	orphan := mkRoot("orphan-0a1b2c3d")
	held := mkRoot("running-1b2c3d4e")
	occupancy := t.TempDir()
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	// Start the child generation and wait until it holds its task lock.
	workerSide, supervisorSide, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	childGone := make(chan struct{})
	go func() { served <- sup.ServeWorkerBudgetUntilGone(ctx, "gen-child", 1, supervisorSide, childGone) }()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGCTwoProcessHelperWorker$")
	cmd.Env = append(os.Environ(), twoProcEnvRoot+"="+root, twoProcEnvRepo+"="+repoURL, twoProcEnvHeld+"="+held,
		twoProcEnvOccu+"="+occupancy)
	cmd.ExtraFiles = []*os.File{workerSide}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	childStdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = workerSide.Close()
	var waitOnce sync.Once
	reap := func() { waitOnce.Do(func() { _ = cmd.Wait(); close(childGone) }) }
	t.Cleanup(func() { _ = cmd.Process.Kill(); reap() })
	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	var probeLine, envRoot, envWork string
	waitLine := func(want string) []string {
		var errs []string
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("child exited before %q", want)
				}
				if strings.HasPrefix(l, "ERR") {
					errs = append(errs, l)
				}
				if strings.HasPrefix(l, "PROBE ") {
					probeLine = l
				}
				if v, ok := strings.CutPrefix(l, "ENVROOT "); ok {
					envRoot = v
				}
				if v, ok := strings.CutPrefix(l, "ENVWORK "); ok {
					envWork = v
				}
				if l == want {
					return errs
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for child %q", want)
			}
		}
	}
	if errs := waitLine("READY"); len(errs) > 0 {
		t.Fatalf("child could not prepare its environment root: %v", errs)
	}
	if envRoot == "" || envWork == "" {
		t.Fatalf("child reported no environment root (root=%q workdir=%q)", envRoot, envWork)
	}
	// Old and unlocked like any root whose task ended long ago: only the open
	// child generation stands between it and this process's GC.
	if err := os.Chtimes(envRoot, old, old); err != nil {
		t.Fatal(err)
	}

	// This process becomes the other generation.
	active, _ := func() (*supervisor.ServiceClient, <-chan error) {
		ws, ss, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- sup.ServeWorkerBudget(ctx, "gen-active", 1, ss) }()
		c := supervisor.NewServiceClient(ws, "gen-active", 1)
		c.Start()
		t.Cleanup(func() { c.Close(); ss.Close() })
		return c, done
	}()
	d.cfg.WorkerMode = true
	d.cfg.BudgetClient = active

	// Both processes mutate the repo while GC is requested over and over here.
	cache, ok := d.repoCache.(*repocache.Cache)
	if !ok {
		t.Fatalf("daemon repo cache is %T", d.repoCache)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var parentErrs []string
	record := func(format string, args ...any) {
		mu.Lock()
		parentErrs = append(parentErrs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	stopGC := make(chan struct{})
	bare := cache.BarePath("ws1", repoURL)
	// Every lock file seen while GC and both processes run keeps its inode:
	// replacing one would let two processes hold "the" lock at once.
	seenInodes := map[string]uint64{}
	checkInodes := func() {
		for name, ino := range lockInodes(repoCacheRoot) {
			if prev, ok := seenInodes[name]; ok && prev != ino {
				record("lock file %s was replaced: inode %d -> %d", name, prev, ino)
			}
			seenInodes[name] = ino
		}
	}
	var parentViolations, parentCompleted int
	wg.Add(3)
	go func() {
		defer wg.Done()
		parentViolations, parentCompleted = probeRepoLock(cache, bare, occupancy, twoProcProbeRounds)
	}()
	go func() {
		defer wg.Done()
		for i := range 6 {
			if err := cache.Sync("ws1", []repocache.RepoInfo{{URL: repoURL}}); err != nil {
				record("sync: %v", err)
			}
			if _, err := cache.CreateWorktree(repocache.WorktreeParams{
				WorkspaceID: "ws1", RepoURL: repoURL, WorkDir: filepath.Join(root, "parent-work", fmt.Sprint(i)),
				AgentName: "Parent", TaskID: fmt.Sprintf("00000000-0000-0000-0000-0000000002%02d", i),
			}); err != nil {
				record("checkout %d: %v", i, err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopGC:
				return
			default:
				d.runGC(ctx)
				checkInodes()
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
	childErrs := waitLine("DONE")
	close(stopGC)
	wg.Wait()

	for _, e := range append(childErrs, parentErrs...) {
		t.Errorf("repo operation failed under concurrent mutation/GC: %s", e)
	}
	reported := len(parentErrs)
	// Maximum concurrent mutation across the two processes is one: neither
	// side ever found the other inside the critical section, and every round
	// of both sides completed.
	var childViolations, childCompleted int
	if _, err := fmt.Sscanf(probeLine, "PROBE %d %d", &childViolations, &childCompleted); err != nil {
		t.Fatalf("child reported no lock probe result (%q): %v", probeLine, err)
	}
	if parentViolations != 0 || childViolations != 0 {
		t.Fatalf("two processes were inside the repo lock at once: parent=%d child=%d violations", parentViolations, childViolations)
	}
	if parentCompleted != twoProcProbeRounds || childCompleted != twoProcProbeRounds {
		t.Fatalf("lock probe rounds completed: parent=%d child=%d, want %d each", parentCompleted, childCompleted, twoProcProbeRounds)
	}
	// The instrumented git saw every fetch and worktree mutation of the shared
	// repo that both processes made, and never two at once. This measures the
	// real checkout/fetch critical sections, not a lock taken by the test.
	counts, overlaps := shimMutations(gitOcc)
	if len(overlaps) > 0 {
		t.Fatalf("git mutated the shared repo from two processes at once (%d overlaps), first: %s", len(overlaps), overlaps[0])
	}
	for pid, who := range map[int]string{os.Getpid(): "parent", cmd.Process.Pid: "child"} {
		if f, w := counts[fmt.Sprint(pid)+" fetch"], counts[fmt.Sprint(pid)+" worktree"]; f < 1 || w < 6 {
			t.Fatalf("instrumented git recorded too few %s mutations: fetch=%d worktree=%d (all: %v)", who, f, w, counts)
		}
	}
	if !exists(orphan) || !exists(held) || !exists(envRoot) {
		t.Fatalf("GC removed a retained root while the child generation was open (orphan=%v held=%v env=%v)", exists(orphan), exists(held), exists(envRoot))
	}
	// The retained environment root is whole: the owner marker Prepare wrote
	// and the checkout in its workdir, which a GC delete would have taken.
	if !exists(filepath.Join(envRoot, ".task_owner")) {
		t.Fatal("environment root lost its owner marker")
	}
	if out, err := exec.Command("git", "-C", filepath.Join(envWork, filepath.Base(repoURL)), "rev-parse", "--verify", "HEAD").CombinedOutput(); err != nil {
		entries, _ := os.ReadDir(envWork)
		t.Fatalf("checkout in the environment workdir is not intact: %s: %v (workdir entries: %v)", out, err, entries)
	}
	if !exists(cache.BarePath("ws1", repoURL)) {
		t.Fatal("GC evicted the repo cache under live checkouts")
	}
	for _, dir := range []string{filepath.Join(root, "child-work"), filepath.Join(root, "parent-work")} {
		entries, err := os.ReadDir(dir)
		want := 6
		if filepath.Base(dir) == "child-work" {
			want = 5 // the child's first checkout is in its environment workdir
		}
		if err != nil || len(entries) != want {
			t.Fatalf("checkouts under %s: %d entries, want %d, err=%v", dir, len(entries), want, err)
		}
	}

	// The child takes the canonical repo lock and signals it holds it. While
	// it does, this process cannot take the same lock: the contention is real.
	if _, err := io.WriteString(childStdin, "hold\n"); err != nil {
		t.Fatal(err)
	}
	if errs := waitLine("HOLDING"); len(errs) > 0 {
		t.Fatalf("child could not take the repo lock: %v", errs)
	}
	contendCtx, contendCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	contendErr := cache.WithRepoLockContext(contendCtx, bare, func() error { return nil })
	contendCancel()
	if contendErr == nil {
		t.Fatal("this process took the repo lock while the child process held it")
	}

	// Kill the child while it holds the lock: the lock and its generation go
	// with it, and GC resumes.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	reap()
	// Creating .task_lock freshened the directory; age it again like a root
	// whose task ended long ago.
	if err := os.Chtimes(held, old, old); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for exists(orphan) || exists(held) || exists(envRoot) {
		d.runGC(ctx)
		if time.Now().After(deadline) {
			t.Fatalf("GC did not resume after the child died (orphan=%v held=%v env=%v)", exists(orphan), exists(held), exists(envRoot))
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor never closed the dead generation")
	}
	// The killed child's lock went with it, and the lock files are the very
	// inodes every process contended on from the start.
	checkInodes()
	if len(seenInodes) == 0 {
		t.Fatal("no cross-process lock file was ever created")
	}
	if got := lockInodes(repoCacheRoot); len(got) < len(seenInodes) {
		t.Fatalf("lock files disappeared: had %v, now %v", seenInodes, got)
	}
	// The holder died with the lock taken, yet this process acquires the very
	// same lock now: the kernel released it with the process.
	acquireCtx, acquireCancel := context.WithTimeout(ctx, 10*time.Second)
	defer acquireCancel()
	if err := cache.WithRepoLockContext(acquireCtx, bare, func() error { return nil }); err != nil {
		t.Fatalf("repo lock not released after the holder was killed while holding it: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, e := range parentErrs[reported:] {
		t.Errorf("after the kill: %s", e)
	}
}

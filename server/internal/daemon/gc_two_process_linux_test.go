//go:build linux

package daemon

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

const (
	twoProcEnvRoot = "GC_TWO_PROCESS_WORKSPACES_ROOT"
	twoProcEnvRepo = "GC_TWO_PROCESS_REPO"
	twoProcEnvHeld = "GC_TWO_PROCESS_HELD_ENV_ROOT"
	twoProcEnvEnv  = "GC_TWO_PROCESS_ENV_ROOT"
	twoProcEnvOccu = "GC_TWO_PROCESS_OCCUPANCY_DIR"

	twoProcProbeRounds = 40
)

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
		if _, err := cache.CreateWorktree(repocache.WorktreeParams{
			WorkspaceID: "ws1", RepoURL: repoURL, WorkDir: filepath.Join(root, "child-work", fmt.Sprint(i)),
			AgentName: "Child", TaskID: fmt.Sprintf("00000000-0000-0000-0000-0000000001%02d", i),
		}); err != nil {
			say("ERR checkout %d: %v", i, err)
		}
	}
	pr := <-probeDone
	say("PROBE %d %d", pr[0], pr[1])
	say("DONE")
	time.Sleep(time.Minute) // keep the lock and the generation until the parent kills this process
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
	// An environment root only the child generation knows it serves from: no
	// task lock, old, so this process could not tell it is in use. It is
	// retained only because the child generation is open.
	envRoot := mkRoot("env-2c3d4e5f")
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
		twoProcEnvEnv+"="+envRoot, twoProcEnvOccu+"="+occupancy)
	cmd.ExtraFiles = []*os.File{workerSide}
	stdout, err := cmd.StdoutPipe()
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
	var probeLine string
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
				if l == want {
					return errs
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for child %q", want)
			}
		}
	}
	waitLine("READY")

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
	if !exists(orphan) || !exists(held) || !exists(envRoot) {
		t.Fatalf("GC removed a retained root while the child generation was open (orphan=%v held=%v env=%v)", exists(orphan), exists(held), exists(envRoot))
	}
	if !exists(cache.BarePath("ws1", repoURL)) {
		t.Fatal("GC evicted the repo cache under live checkouts")
	}
	for _, dir := range []string{filepath.Join(root, "child-work"), filepath.Join(root, "parent-work")} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 6 {
			t.Fatalf("checkouts under %s: %d entries, err=%v", dir, len(entries), err)
		}
	}

	// Kill the child: its lock and its generation go with it, and GC resumes.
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
}

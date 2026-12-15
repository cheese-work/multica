//go:build !windows

package repocache

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two daemon worker generations of one profile share a single repo cache root.
// Every test below models the second generation with a second Cache over the
// same root (a separate repoLock table, exactly like a separate process) or,
// where the OS boundary matters, with a real child process.

const (
	crossProcessHelperEnv  = "REPOCACHE_CROSS_PROCESS_HELPER"
	crossProcessHelperBare = "REPOCACHE_CROSS_PROCESS_BARE"
)

// TestCrossProcessHelperHoldRepoLock is not a test: it is the body of the child
// process the crash test starts. It takes the repo lock, announces it, and
// holds it until the parent kills it.
func TestCrossProcessHelperHoldRepoLock(t *testing.T) {
	root := os.Getenv(crossProcessHelperEnv)
	if root == "" {
		t.Skip("helper process only")
	}
	cache := New(root, testLogger())
	err := cache.WithRepoLock(os.Getenv(crossProcessHelperBare), func() error {
		_, _ = os.Stdout.WriteString("LOCKED\n")
		time.Sleep(time.Minute)
		return nil
	})
	if err != nil {
		_, _ = os.Stdout.WriteString("ERROR " + err.Error() + "\n")
	}
}

func startLockHolderProcess(t *testing.T, root, barePath string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrossProcessHelperHoldRepoLock$")
	cmd.Env = append(os.Environ(), crossProcessHelperEnv+"="+root, crossProcessHelperBare+"="+barePath)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if text := sc.Text(); text == "LOCKED" || len(text) > 5 && text[:5] == "ERROR" {
				line <- text
				return
			}
		}
		line <- ""
	}()
	select {
	case got := <-line:
		if got != "LOCKED" {
			t.Fatalf("helper process did not take the lock: %q", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("helper process never took the lock")
	}
	return cmd
}

// A second generation must wait for the first generation's repo mutation.
func TestRepoLockSerializesFetchAcrossCaches(t *testing.T) {
	t.Parallel()
	source := createTestRepo(t)
	root := t.TempDir()
	first := New(root, testLogger())
	if err := first.Sync("ws-1", []RepoInfo{{URL: source}}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	barePath := first.Lookup("ws-1", source)
	second := New(root, testLogger())

	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	first.gitFetch = func(context.Context, string) error {
		close(enteredFirst)
		<-releaseFirst
		return nil
	}
	var secondEntered atomic.Bool
	second.gitFetch = func(context.Context, string) error {
		secondEntered.Store(true)
		return nil
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = first.Fetch(barePath) }()
	<-enteredFirst
	go func() { defer wg.Done(); _ = second.Fetch(barePath) }()

	time.Sleep(300 * time.Millisecond)
	if secondEntered.Load() {
		close(releaseFirst)
		wg.Wait()
		t.Fatal("second cache fetched the same bare repo while the first cache held its repo lock")
	}
	close(releaseFirst)
	wg.Wait()
	if !secondEntered.Load() {
		t.Fatal("second cache never ran its fetch after the first released the repo lock")
	}
}

// Many checkouts and fetches from two caches over one local git remote never
// overlap inside the repo mutation.
func TestRepoMutationsNeverOverlapAcrossCaches(t *testing.T) {
	t.Parallel()
	source := createTestRepo(t)
	root := t.TempDir()
	caches := []*Cache{New(root, testLogger()), New(root, testLogger())}
	if err := caches[0].Sync("ws-1", []RepoInfo{{URL: source}}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	barePath := caches[0].Lookup("ws-1", source)

	var active, maxActive atomic.Int32
	for _, c := range caches {
		c.gitFetch = func(ctx context.Context, path string) error {
			n := active.Add(1)
			for {
				cur := maxActive.Load()
				if n <= cur || maxActive.CompareAndSwap(cur, n) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			err := gitFetchContext(ctx, path)
			active.Add(-1)
			return err
		}
	}

	var wg sync.WaitGroup
	for i := range 6 {
		c := caches[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_ = c.Fetch(barePath)
				return
			}
			_, _ = c.CreateWorktree(WorktreeParams{
				WorkspaceID: "ws-1",
				RepoURL:     source,
				WorkDir:     t.TempDir(),
				AgentName:   "Worker",
				TaskID:      "00000000-0000-0000-0000-00000000020" + string(rune('0'+i)),
			})
		}()
	}
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent fetches into one bare repo = %d, want 1", got)
	}
}

// Low-priority maintenance in one generation must not start while another
// generation mutates the same repo.
func TestRepoMaintenanceSkipsWhenAnotherCacheHoldsRepo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	barePath := root + "/ws-1/repo.git"
	holder := New(root, testLogger())
	other := New(root, testLogger())

	release := make(chan struct{})
	held := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- holder.WithRepoLock(barePath, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ran, err := other.WithRepoMaintenance(context.Background(), barePath, func(context.Context) error { return nil })
	close(release)
	if werr := <-done; werr != nil {
		t.Fatal(werr)
	}
	if err != nil {
		t.Fatalf("maintenance: %v", err)
	}
	if ran {
		t.Fatal("maintenance ran in another cache while the repo lock was held elsewhere")
	}
}

// The kernel releases the lock when its holder dies, so a SIGKILLed worker
// cannot wedge the repo, and a live one is never bypassed.
func TestRepoLockReleasedWhenHolderProcessIsKilled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	barePath := root + "/ws-1/repo.git"
	holder := startLockHolderProcess(t, root, barePath)

	cache := New(root, testLogger())
	shortCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := cache.WithRepoLockContext(shortCtx, barePath, func() error { return nil })
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock held by a live process was taken or failed oddly: %v", err)
	}

	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()

	longCtx, cancelLong := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelLong()
	if err := cache.WithRepoLockContext(longCtx, barePath, func() error { return nil }); err != nil {
		t.Fatalf("lock was not released after the holder died: %v", err)
	}
}

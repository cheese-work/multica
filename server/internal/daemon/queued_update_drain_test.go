package daemon

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

// drainClock is a controllable clock for the update drain window.
type drainClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *drainClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *drainClock) Advance(delta time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(delta)
	c.mu.Unlock()
}

func canClaim(d *Daemon) bool {
	if !d.tryEnterClaim() {
		return false
	}
	d.exitClaim()
	return true
}

func drainTestDaemon(t *testing.T, respond func(updateReport) int) (*Daemon, *drainClock, func() []updateReport) {
	t.Helper()
	d, reports := queuedUpdateDaemon(t, respond)
	clock := &drainClock{now: time.Unix(1_700_000_000, 0)}
	d.updateClock = clock.Now
	return d, clock, reports
}

// CHE-12869: a pending server update must stop new claims so a busy daemon can
// drain to zero tasks instead of being refilled forever.
func TestQueuedUpdateDrain_StopsNewClaimsWhileUpdateHeld(t *testing.T) {
	d, _, _ := drainTestDaemon(t, nil)
	if !canClaim(d) {
		t.Fatal("precondition: claims must be open before any update is held")
	}
	d.activeTasks.Store(2)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())

	if canClaim(d) {
		t.Fatal("a held update must stop new task claims")
	}
	if d.updating.Load() {
		t.Fatal("draining must not take update ownership while tasks run")
	}
}

func TestQueuedUpdateDrain_InFlightTasksFinishThenUpdateInstalls(t *testing.T) {
	d, _, reports := drainTestDaemon(t, nil)
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	installed := make(chan struct{}, 1)
	d.runUpdateFn = func(context.Context, string) (string, error) {
		installed <- struct{}{}
		return "", errors.New("stop before restart")
	}
	d.finishTask()
	select {
	case <-installed:
	case <-time.After(2 * time.Second):
		t.Fatal("update did not install once the in-flight task finished")
	}
	// scheduled, running, failed: let the async failure report land.
	waitFor(t, func() bool { return len(reports()) == 3 }, "install result reported")
}

func TestQueuedUpdateDrain_TimeoutResumesClaimsAndKeepsUpdateHeld(t *testing.T) {
	d, clock, _ := drainTestDaemon(t, nil)
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if canClaim(d) {
		t.Fatal("claims must be stopped while draining")
	}

	clock.Advance(defaultUpdateDrainTimeout - time.Minute)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now()) // re-offer keeps it fresh
	if canClaim(d) {
		t.Fatal("claims must stay stopped before the drain timeout")
	}

	clock.Advance(2 * time.Minute)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if !canClaim(d) {
		t.Fatal("claims must resume once the drain timeout expires")
	}
	// A re-offer must not restart an expired drain window.
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if !canClaim(d) {
		t.Fatal("a re-offer of the same update must not re-arm the drain")
	}
	d.queuedUpdateMu.Lock()
	held := d.queuedUpdate
	d.queuedUpdateMu.Unlock()
	if held == nil {
		t.Fatal("the update must stay held after the drain timeout")
	}
}

func TestQueuedUpdateDrain_NegativeTimeoutDisablesDrain(t *testing.T) {
	d, _, _ := drainTestDaemon(t, nil)
	d.cfg.UpdateDrainTimeout = -1
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if !canClaim(d) {
		t.Fatal("a negative drain timeout must keep the old no-drain behaviour")
	}
}

func TestQueuedUpdateDrain_WithdrawnUpdateResumesClaims(t *testing.T) {
	var withdrawn bool
	var mu sync.Mutex
	d, _, _ := drainTestDaemon(t, func(r updateReport) int {
		mu.Lock()
		defer mu.Unlock()
		if withdrawn && r.payload["status"] == "scheduled" {
			return http.StatusConflict // cancelled meanwhile
		}
		return http.StatusOK
	})
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if canClaim(d) {
		t.Fatal("claims must be stopped while draining")
	}
	mu.Lock()
	withdrawn = true
	mu.Unlock()
	d.activeTasks.Store(2) // count change forces a new "scheduled" report
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if !canClaim(d) {
		t.Fatal("a cancelled update must release the drain")
	}
}

func TestQueuedUpdateDrain_StaleOfferResumesClaims(t *testing.T) {
	d, clock, _ := drainTestDaemon(t, nil)
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if canClaim(d) {
		t.Fatal("claims must be stopped while draining")
	}
	// The server stopped re-offering (cancelled or expired): the drain lapses.
	clock.Advance(10 * time.Minute)
	if !canClaim(d) {
		t.Fatal("an update the server no longer offers must not hold claims")
	}
}

func TestQueuedUpdateDrain_FailedInstallReleasesDrain(t *testing.T) {
	d, _, reports := drainTestDaemon(t, nil)
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	done := make(chan struct{}, 1)
	d.runUpdateFn = func(context.Context, string) (string, error) {
		done <- struct{}{}
		return "", errors.New("install failed")
	}
	d.finishTask()
	<-done
	waitFor(t, func() bool {
		d.queuedUpdateMu.Lock()
		defer d.queuedUpdateMu.Unlock()
		return d.queuedUpdate == nil
	}, "failed install dropped")
	waitFor(t, func() bool { return canClaim(d) }, "claims resume after a failed install")
	waitFor(t, func() bool { return len(reports()) == 3 }, "install result reported")
}

// The drain bound loaded from the environment must be the bound that releases
// claims, not only the compiled default.
func TestQueuedUpdateDrain_ConfiguredTimeoutFromEnvResumesClaims(t *testing.T) {
	stageFakeAgent(t)
	t.Setenv("MULTICA_DAEMON_UPDATE_DRAIN_TIMEOUT", "90s")
	cfg, err := LoadConfig(Overrides{
		ServerURL:      "http://localhost:8080",
		WorkspacesRoot: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.UpdateDrainTimeout != 90*time.Second {
		t.Fatalf("UpdateDrainTimeout = %v, want 90s", cfg.UpdateDrainTimeout)
	}

	d, clock, _ := drainTestDaemon(t, nil)
	d.cfg.UpdateDrainTimeout = cfg.UpdateDrainTimeout
	d.activeTasks.Store(1)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())

	clock.Advance(60 * time.Second)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if canClaim(d) {
		t.Fatal("claims must stay stopped before the configured bound")
	}
	clock.Advance(40 * time.Second)
	d.handleUpdate(context.Background(), "runtime-1", deferrable("update-1"), time.Now())
	if !canClaim(d) {
		t.Fatal("claims must resume at the configured bound, not the 1h default")
	}
}

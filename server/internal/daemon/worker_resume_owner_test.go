package daemon

import (
	"context"
	"testing"
)

// Resume may only undo the pause that Quiesce set. A claim barrier held by an
// update, or the permanent pause of a retired worker, belongs to someone else
// and must survive a stray Resume (CHE-11841 slice 2 carry-over).
func TestResumeOnlyClearsThePauseQuiesceOwns(t *testing.T) {
	ctx := context.Background()
	paused := func(d *Daemon) bool {
		d.claimMu.Lock()
		defer d.claimMu.Unlock()
		return d.pauseClaims
	}

	t.Run("update barrier survives Resume", func(t *testing.T) {
		d := &Daemon{}
		if !d.trySetClaimBarrier() {
			t.Fatal("barrier should be acquirable on an idle daemon")
		}
		if err := d.Resume(ctx); err == nil {
			t.Fatal("Resume without a preceding Quiesce must be refused")
		}
		if !paused(d) {
			t.Fatal("Resume cleared a claim barrier it does not own")
		}
	})

	t.Run("retired worker never resumes", func(t *testing.T) {
		d := &Daemon{}
		if _, err := d.Quiesce(ctx); err != nil {
			t.Fatalf("Quiesce: %v", err)
		}
		d.RetireControl()
		if err := d.Resume(ctx); err == nil {
			t.Fatal("Resume of a retired worker must be refused")
		}
		if !paused(d) {
			t.Fatal("Resume re-opened claims on a retired worker")
		}
	})

	t.Run("quiesce then resume still works", func(t *testing.T) {
		d := &Daemon{}
		if _, err := d.Quiesce(ctx); err != nil {
			t.Fatalf("Quiesce: %v", err)
		}
		if err := d.Resume(ctx); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if paused(d) {
			t.Fatal("Resume did not clear the Quiesce pause")
		}
	})
}

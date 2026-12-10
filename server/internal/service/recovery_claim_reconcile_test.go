package service

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// seedStaleClaims inserts n stale claims in state with no task behind them.
func (o ownerFixture) seedStaleClaims(t *testing.T, n int, state string) {
	t.Helper()
	o.Exec(t, `INSERT INTO recovery_claim (workspace_id, issue_id, failed_task_id, lineage_root_task_id, mode, state, claimed_at)
		SELECT $1, $2, g, g, 'fresh_replay', $3, now() - interval '1 hour'
		FROM (SELECT gen_random_uuid() AS g FROM generate_series(1, $4::int)) s`,
		o.WorkspaceID, o.issueID, state, n)
	o.Cleanup(t, "DELETE FROM recovery_claim WHERE workspace_id=$1", o.WorkspaceID)
}

func (o ownerFixture) openClaims(t *testing.T) int {
	t.Helper()
	return o.Count(t, `SELECT count(*) FROM recovery_claim WHERE workspace_id=$1 AND state IN ('claimed','submitted','ambiguous')`, o.WorkspaceID)
}

func (o ownerFixture) runningChild(t *testing.T, failed string) string {
	t.Helper()
	return o.Task(t, o.agentID, testutil.Cols{
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + o.agentID + "')"),
		"issue_id":   o.issueID, "status": "running", "parent_task_id": failed, "retry_of_task_id": failed,
	})
}

// One reap pass handles a bounded batch, so a table full of stale claims never
// runs one statement past the caller's deadline; later passes finish the rest.
func TestReaperBatchIsBounded(t *testing.T) {
	o := newClaimWritersFixture(t)
	o.seedStaleClaims(t, reapBatch+5, "claimed")
	ws := parseTestUUID(t, o.WorkspaceID)
	store := o.svc.TaskSvc.RecoveryClaims

	if err := store.ReapSettled(context.Background(), ws, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := o.openClaims(t); got != 5 {
		t.Fatalf("open claims after one pass = %d, want 5 (one batch of %d removed)", got, reapBatch)
	}
	if err := store.ReapSettled(context.Background(), ws, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := o.openClaims(t); got != 0 {
		t.Fatalf("open claims after two passes = %d, want 0", got)
	}
}

// Ambiguous claims keep their slot and no pass can change them; they must not
// fill the batch and starve the claims behind them.
func TestReaperBatchSkipsAmbiguousClaims(t *testing.T) {
	o := newClaimWritersFixture(t)
	o.seedStaleClaims(t, reapBatch, "ambiguous")
	failed := o.failedRun(t, nil)
	o.seedClaim(t, failed, "claimed", "", 10*time.Minute)

	if err := o.svc.TaskSvc.RecoveryClaims.ReapSettled(context.Background(), parseTestUUID(t, o.WorkspaceID), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := o.claimState(t, failed); got != "" {
		t.Fatalf("claim state behind %d ambiguous claims = %q, want removed", reapBatch, got)
	}
}

func TestReconcileFreesStaleClaimsButNeverLiveOnes(t *testing.T) {
	o := newClaimWritersFixture(t)
	ctx := context.Background()
	ws := parseTestUUID(t, o.WorkspaceID)
	store := o.svc.TaskSvc.RecoveryClaims

	stuck := o.failedRun(t, nil) // ambiguous, nothing behind it
	o.seedClaim(t, stuck, "ambiguous", "", 10*time.Minute)
	fresh := o.failedRun(t, nil) // ambiguous but inside the stale window
	o.seedClaim(t, fresh, "ambiguous", "", time.Minute)
	live := o.failedRun(t, nil) // bound to a task that is running
	child := o.runningChild(t, live)
	o.seedClaim(t, live, "submitted", child, time.Hour)

	listed, err := store.ListOpen(ctx, ws, 50)
	if err != nil {
		t.Fatal(err)
	}
	liveByFailed := map[string]bool{}
	for _, c := range listed {
		liveByFailed[util.UUIDToString(c.FailedTaskID)] = c.Live
	}
	if len(listed) != 3 || !liveByFailed[live] || liveByFailed[stuck] {
		t.Fatalf("ListOpen = %d claims live=%v, want 3 with only the running one live", len(listed), liveByFailed)
	}

	n, err := store.ReconcileIn(ctx, o.Pool, ws, pgtype.UUID{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("reconciled = %d, want 1", n)
	}
	for failed, want := range map[string]string{stuck: "reconciled", fresh: "ambiguous", live: "submitted"} {
		if got := o.claimState(t, failed); got != want {
			t.Errorf("claim of %s = %q, want %q", failed, got, want)
		}
	}
	if o.openClaims(t) != 2 {
		t.Fatalf("open claims after reconcile = %d, want 2", o.openClaims(t))
	}
}

func TestReconcileCanTargetOneClaim(t *testing.T) {
	o := newClaimWritersFixture(t)
	ws := parseTestUUID(t, o.WorkspaceID)
	a, b := o.failedRun(t, nil), o.failedRun(t, nil)
	o.seedClaim(t, a, "ambiguous", "", 10*time.Minute)
	o.seedClaim(t, b, "ambiguous", "", 10*time.Minute)
	var idA string
	if err := o.Pool.QueryRow(context.Background(), `SELECT id FROM recovery_claim WHERE failed_task_id=$1`, a).Scan(&idA); err != nil {
		t.Fatal(err)
	}
	n, err := o.svc.TaskSvc.RecoveryClaims.ReconcileIn(context.Background(), o.Pool, ws, parseTestUUID(t, idA), time.Now())
	if err != nil || n != 1 {
		t.Fatalf("reconcile one = %d err=%v, want 1", n, err)
	}
	if o.claimState(t, a) != "reconciled" || o.claimState(t, b) != "ambiguous" {
		t.Fatalf("states a=%q b=%q, want reconciled and ambiguous", o.claimState(t, a), o.claimState(t, b))
	}
}

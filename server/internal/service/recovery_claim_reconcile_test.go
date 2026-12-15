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

	listed, _, err := store.ListOpenPage(ctx, ws, 50, nil)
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

// A submitted claim whose task has ended is settled by the reaper, but not
// while its writer holds the row (a renewal in flight): the reaper skips it
// instead of queueing behind the writer, then settles it once the lock ends.
func TestReaperSettlePassSkipsClaimLockedByRenewingWriter(t *testing.T) {
	o := newClaimWritersFixture(t)
	ctx := context.Background()
	ws := parseTestUUID(t, o.WorkspaceID)
	failed := o.failedRun(t, nil)
	child := o.Task(t, o.agentID, testutil.Cols{
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + o.agentID + "')"),
		"issue_id":   o.issueID, "status": "completed", "parent_task_id": failed, "retry_of_task_id": failed,
	})
	o.seedClaim(t, failed, "submitted", child, 10*time.Minute)

	tx, err := o.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM recovery_claim WHERE failed_task_id=$1 FOR UPDATE`, failed); err != nil {
		t.Fatal(err)
	}

	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := o.svc.TaskSvc.RecoveryClaims.ReapSettled(bounded, ws, time.Now()); err != nil {
		t.Fatalf("reap while a writer holds the claim = %v, want it skipped without waiting", err)
	}
	if got := o.claimState(t, failed); got != "submitted" {
		t.Fatalf("claim state while its writer holds the row = %q, want submitted", got)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := o.svc.TaskSvc.RecoveryClaims.ReapSettled(ctx, ws, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := o.claimState(t, failed); got != "completed" {
		t.Fatalf("claim state after the writer let go = %q, want completed", got)
	}
}

// A writer that renews a claim and dispatches a new task between the reaper's
// read and its write must not have the renewed claim settled by the old task's
// outcome: the settle statement rechecks the claim's age and task.
func TestReaperSettlePassKeepsClaimRenewedAndRedispatched(t *testing.T) {
	o := newClaimWritersFixture(t)
	ctx := context.Background()
	ws := parseTestUUID(t, o.WorkspaceID)
	failed := o.failedRun(t, nil)
	done := o.Task(t, o.agentID, testutil.Cols{
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + o.agentID + "')"),
		"issue_id":   o.issueID, "status": "completed", "parent_task_id": failed, "retry_of_task_id": failed,
	})
	o.seedClaim(t, failed, "submitted", done, 10*time.Minute)
	// The writer's renewal and redispatch commit: the claim is fresh again and
	// points at a task that is still queued.
	next := o.derivedChild(t, failed)
	o.Exec(t, `UPDATE recovery_claim SET claimed_at = now(), successor_task_id = $2 WHERE failed_task_id = $1`, failed, next)

	if err := o.svc.TaskSvc.RecoveryClaims.ReapSettled(ctx, ws, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := o.claimState(t, failed); got != "submitted" {
		t.Fatalf("renewed claim state after reap = %q, want submitted", got)
	}
}

// Listing is paged by a keyset cursor so an operator can walk past a page of
// live claims to the stale ones behind it.
func TestListOpenPagesPastTheFirstPage(t *testing.T) {
	o := newClaimWritersFixture(t)
	ctx := context.Background()
	ws := parseTestUUID(t, o.WorkspaceID)
	store := o.svc.TaskSvc.RecoveryClaims
	// Five claims with the same timestamp exercise the id tiebreak.
	o.Exec(t, `INSERT INTO recovery_claim (workspace_id, issue_id, failed_task_id, lineage_root_task_id, mode, state, claimed_at)
		SELECT $1, $2, g, g, 'fresh_replay', 'ambiguous', '2026-01-01T00:00:00Z'
		FROM (SELECT gen_random_uuid() AS g FROM generate_series(1, 5)) s`, o.WorkspaceID, o.issueID)
	o.Cleanup(t, "DELETE FROM recovery_claim WHERE workspace_id=$1", o.WorkspaceID)

	seen := map[string]bool{}
	var cursor *RecoveryClaimCursor
	pages := 0
	for {
		page, next, err := store.ListOpenPage(ctx, ws, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if len(page) > 2 {
			t.Fatalf("page %d has %d claims, want at most 2", pages, len(page))
		}
		for _, c := range page {
			id := util.UUIDToString(c.ID)
			if seen[id] {
				t.Fatalf("claim %s listed twice", id)
			}
			seen[id] = true
		}
		if next == nil {
			break
		}
		cursor = next
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("walked %d claims in %d pages, want 5 in 3", len(seen), pages)
	}
}

// A native_resume claim is listed with the paced ones but is exempt from
// wait_cap, so the listing must say which rows hold a slot.
func TestListOpenMarksNativeResumeAsExemptAcrossPages(t *testing.T) {
	o := newClaimWritersFixture(t)
	ctx := context.Background()
	ws := parseTestUUID(t, o.WorkspaceID)
	store := o.svc.TaskSvc.RecoveryClaims
	for i, mode := range []string{"fresh_replay", "native_resume", "fresh_replay"} {
		o.Exec(t, `INSERT INTO recovery_claim (workspace_id, issue_id, failed_task_id, lineage_root_task_id, mode, state, claimed_at)
			VALUES ($1, $2, gen_random_uuid(), gen_random_uuid(), $3, 'ambiguous', now() - ($4::int * interval '1 hour'))`,
			o.WorkspaceID, o.issueID, mode, 3-i)
	}
	o.Cleanup(t, "DELETE FROM recovery_claim WHERE workspace_id=$1", o.WorkspaceID)

	var paced, exempt, pages int
	var cursor *RecoveryClaimCursor
	for {
		page, next, err := store.ListOpenPage(ctx, ws, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, c := range page {
			if c.Paced() != (c.Mode != "native_resume") {
				t.Fatalf("claim mode %q Paced() = %v", c.Mode, c.Paced())
			}
			if c.Paced() {
				paced++
			} else {
				exempt++
			}
		}
		if next == nil {
			break
		}
		cursor = next
	}
	if paced != 2 || exempt != 1 || pages != 2 {
		t.Fatalf("paced=%d exempt=%d pages=%d, want 2, 1 and 2", paced, exempt, pages)
	}
}

// Reconcile settles one bounded batch and says so when another may remain, so
// the CLI and Settings can tell the operator to run it again.
func TestReconcileBoundedBatchSignalsMore(t *testing.T) {
	o := newClaimWritersFixture(t)
	ctx := context.Background()
	ws := parseTestUUID(t, o.WorkspaceID)
	store := o.svc.TaskSvc.RecoveryClaims
	o.seedStaleClaims(t, reapBatch+1, "ambiguous")

	n, err := store.ReconcileIn(ctx, o.Pool, ws, pgtype.UUID{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != reapBatch || !ReconcileMayHaveMore(n) {
		t.Fatalf("first reconcile = %d (more=%v), want %d with more", n, ReconcileMayHaveMore(n), reapBatch)
	}
	if got := o.openClaims(t); got != 1 {
		t.Fatalf("open claims after first batch = %d, want 1", got)
	}
	n, err = store.ReconcileIn(ctx, o.Pool, ws, pgtype.UUID{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || ReconcileMayHaveMore(n) || o.openClaims(t) != 0 {
		t.Fatalf("second reconcile = %d (more=%v), open=%d, want 1 without more and 0 open", n, ReconcileMayHaveMore(n), o.openClaims(t))
	}
}

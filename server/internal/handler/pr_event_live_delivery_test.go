package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-2436: a conflict or checks-failed event raised by the snapshot pipeline
// reaches a live run that holds the PR-event channel, with no manual enqueue.

var liveDeliveryPRNumber atomic.Int32

type liveDeliveryFixture struct {
	supplementFixture
	prID    pgtype.UUID
	refresh func(t *testing.T, snap ghsnapshot.PRSnapshot)
}

// newLiveDeliveryFixture links an open PR to an issue whose task has the given
// status and capability, and wires a snapshot manager whose fetcher returns the
// snapshot passed to refresh.
func newLiveDeliveryFixture(t *testing.T, taskStatus string, withChannel bool) liveDeliveryFixture {
	t.Helper()
	f := newSupplementFixture(t, "codex", taskStatus, false)
	if withChannel {
		dbfx.Exec(t, `INSERT INTO task_pr_event_capability (task_id, workspace_id, issue_id, capability) VALUES ($1, $2, $3, $4)`,
			f.taskID, testWorkspaceID, f.issueID, protocol.DaemonCapabilityTaskSupplementPREventV1)
		dbfx.Cleanup(t, `DELETE FROM task_pr_event_capability WHERE task_id = $1`, f.taskID)
	}
	dbfx.Cleanup(t, `DELETE FROM task_pr_event_delivery WHERE task_id = $1`, f.taskID)

	const installationID int64 = 243601
	number := 243600 + liveDeliveryPRNumber.Add(1)
	now := time.Now().UTC()
	pr, err := testHandler.Queries.UpsertGitHubPullRequest(context.Background(), db.UpsertGitHubPullRequestParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installationID,
		RepoOwner: "acme", RepoName: "widget", PrNumber: number, Title: "live delivery", State: "open",
		HtmlUrl:     fmt.Sprintf("https://github.com/acme/widget/pull/%d", number),
		PrCreatedAt: pgtype.Timestamptz{Time: now, Valid: true}, PrUpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
		HeadSha: "che2436-head", ClearMergeableState: pgtype.Bool{Bool: true, Valid: true}, HeadRepoSame: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1`, pr.ID)
	dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1`, pr.ID)
	dbfx.Cleanup(t, `DELETE FROM issue_pr_event WHERE pull_request_id = $1`, pr.ID)
	if _, err := testHandler.Queries.LinkIssueToPullRequest(context.Background(), db.LinkIssueToPullRequestParams{
		IssueID: parseUUID(f.issueID), PullRequestID: pr.ID,
	}); err != nil {
		t.Fatal(err)
	}
	setWorkspacePRWakeSetting(t, "github_enabled", true)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	client, err := ghsnapshot.NewClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	var next atomic.Pointer[ghsnapshot.PRSnapshot]
	applied := make(chan struct{}, 4)
	manager := ghsnapshot.NewManagerWithFetcher(client, testHandler.Queries, testPool,
		func(context.Context, *ghsnapshot.Client, int64, string, string, int32) (*ghsnapshot.PRSnapshot, error) {
			return next.Load(), nil
		},
		func(ctx context.Context, prID pgtype.UUID) {
			testHandler.broadcastPRSnapshotApplied(ctx, prID)
			applied <- struct{}{}
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	manager.Start(ctx)
	t.Cleanup(cancel)

	return liveDeliveryFixture{supplementFixture: f, prID: pr.ID, refresh: func(t *testing.T, snap ghsnapshot.PRSnapshot) {
		t.Helper()
		next.Store(&snap)
		manager.Enqueue(installationID, "acme", "widget", number)
		select {
		case <-applied:
		case <-time.After(5 * time.Second):
			t.Fatal("snapshot refresh did not apply")
		}
	}}
}

func (f liveDeliveryFixture) conflicting() ghsnapshot.PRSnapshot {
	return ghsnapshot.PRSnapshot{HeadSHA: "che2436-head", BaseSHA: "base-1", Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"}
}

func (f liveDeliveryFixture) checksFailed() ghsnapshot.PRSnapshot {
	return ghsnapshot.PRSnapshot{HeadSHA: "che2436-head", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", HasChecks: true, RollupState: "FAILURE"}
}

func (f liveDeliveryFixture) deliveryRows(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM task_pr_event_delivery WHERE task_id = $1`, f.taskID)
}

func (f liveDeliveryFixture) claim(t *testing.T) (db.ClaimNextTaskPREventRow, error) {
	t.Helper()
	return testHandler.Queries.ClaimNextTaskPREvent(context.Background(), parseUUID(f.taskID))
}

func (f liveDeliveryFixture) nextTurnKinds(t *testing.T) []string {
	t.Helper()
	rows, err := testHandler.Queries.ListNextTurnPREvents(context.Background(), db.ListNextTurnPREventsParams{
		WorkspaceIds: []pgtype.UUID{parseUUID(testWorkspaceID)}, RowLimit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, row := range rows {
		if uuidToString(row.IssueID) == f.issueID {
			kinds = append(kinds, row.Kind)
		}
	}
	return kinds
}

func TestSnapshotConflictReachesLiveRunWithPREventChannel(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	f.refresh(t, f.conflicting())
	got, err := f.claim(t)
	if err != nil {
		t.Fatalf("ClaimNextTaskPREvent: %v", err)
	}
	if got.Kind != "conflict" || got.HeadSha != "che2436-head" {
		t.Fatalf("claimed %+v, want the conflict on che2436-head", got)
	}
}

func TestSnapshotChecksFailedReachesLiveRunWithPREventChannel(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	f.refresh(t, f.checksFailed())
	got, err := f.claim(t)
	if err != nil {
		t.Fatalf("ClaimNextTaskPREvent: %v", err)
	}
	if got.Kind != "checks_failed" || got.HeadSha != "che2436-head" {
		t.Fatalf("claimed %+v, want checks_failed on che2436-head", got)
	}
}

func TestSnapshotRepeatKeepsOneDeliveryRow(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	f.refresh(t, f.conflicting())
	f.refresh(t, f.conflicting())
	if got := f.deliveryRows(t); got != 1 {
		t.Fatalf("delivery rows after a repeated snapshot = %d, want 1", got)
	}
}

func TestSnapshotEventForLegacyRunUsesNextTurnFallback(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", false)
	f.refresh(t, f.conflicting())
	if got := f.deliveryRows(t); got != 0 {
		t.Fatalf("legacy run got %d delivery rows, want 0", got)
	}
	if _, err := f.claim(t); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("legacy run claim error = %v, want no rows", err)
	}
	if kinds := f.nextTurnKinds(t); len(kinds) != 1 || kinds[0] != "conflict" {
		t.Fatalf("next-turn fallback kinds = %v, want [conflict]", kinds)
	}
}

func TestSnapshotEventWithNoLiveRunUsesNextTurnFallback(t *testing.T) {
	f := newLiveDeliveryFixture(t, "completed", true)
	f.refresh(t, f.conflicting())
	if got := f.deliveryRows(t); got != 0 {
		t.Fatalf("no live run, got %d delivery rows, want 0", got)
	}
	if kinds := f.nextTurnKinds(t); len(kinds) != 1 || kinds[0] != "conflict" {
		t.Fatalf("next-turn fallback kinds = %v, want [conflict]", kinds)
	}
}

// CHE-2439: a snapshot that observes a new head for a linked PR raises one
// head_changed event, delivered like the conflict and checks-failed ones.

const headChangeNewHead = "che2439-head-b"

// headChange plants the first snapshot of the fixture's head, as a webhook
// synchronize would move the PR row to the new head, then refreshes the new one.
func (f liveDeliveryFixture) headChange(t *testing.T) {
	t.Helper()
	f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: "che2436-head", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
	dbfx.Exec(t, `UPDATE github_pull_request SET head_sha = $2, pr_updated_at = now() WHERE id = $1`, f.prID, headChangeNewHead)
	f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: headChangeNewHead, BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
}

func TestSnapshotHeadChangeReachesLiveRunWithPREventChannel(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	f.headChange(t)
	got, err := f.claim(t)
	if err != nil {
		t.Fatalf("ClaimNextTaskPREvent: %v", err)
	}
	if got.Kind != "head_changed" || got.HeadSha != headChangeNewHead || got.OldHeadSha != "che2436-head" {
		t.Fatalf("claimed %+v, want head_changed che2436-head -> %s", got, headChangeNewHead)
	}
}

func TestSnapshotHeadChangeRepeatRaisesNoSecondEvent(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	f.headChange(t)
	f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: headChangeNewHead, BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
	if got := dbfx.Count(t, `SELECT count(*) FROM issue_pr_event WHERE pull_request_id = $1 AND kind = 'head_changed'`, f.prID); got != 1 {
		t.Fatalf("head_changed events after a repeated snapshot = %d, want 1", got)
	}
	if got := f.deliveryRows(t); got != 1 {
		t.Fatalf("delivery rows = %d, want 1", got)
	}
}

func TestSnapshotHeadChangeWithNoCapableRunUsesNextTurnFallback(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", false)
	f.headChange(t)
	if got := f.deliveryRows(t); got != 0 {
		t.Fatalf("legacy run got %d delivery rows, want 0", got)
	}
	if kinds := f.nextTurnKinds(t); len(kinds) != 1 || kinds[0] != "head_changed" {
		t.Fatalf("next-turn fallback kinds = %v, want [head_changed]", kinds)
	}
}

// Guard over unchanged behavior (b2): the review keeps its own supersede
// trigger, so the head change cancels it once and records one activity.
func TestSnapshotHeadChangeSupersedesLiveReviewOnce(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	dbfx.Exec(t, `UPDATE issue SET status = 'in_review' WHERE id = $1`, f.issueID)
	review := dbfx.Task(t, f.agentID, testutil.Cols{
		"runtime_id": f.runtimeID, "issue_id": f.issueID, "status": "running", "workflow_step": "in_review",
		"pull_request_id": f.prID, "context": testutil.Raw(`'{"head_sha":"che2436-head"}'::jsonb`),
		"dispatched_at": testutil.Raw("now() - interval '5 minutes'"), "started_at": testutil.Raw("now() - interval '4 minutes'"),
	})
	f.headChange(t)
	if got := taskStatus(t, review); got != "cancelled" {
		t.Fatalf("old review status = %q, want cancelled", got)
	}
	if got := failureReason(t, review); got != service.FailureReasonSupersededHead {
		t.Fatalf("old review failure_reason = %q, want %q", got, service.FailureReasonSupersededHead)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'review_superseded'`, f.issueID); got != 1 {
		t.Fatalf("review_superseded activities = %d, want 1", got)
	}
	if got := f.deliveryRows(t); got != 1 {
		t.Fatalf("delivery rows to the capable run = %d, want 1", got)
	}
}

// A snapshot of a head that lands after the PR merged or closed must not raise
// a notice: the lifecycle stop already ran and would not see it. Regression for
// the CHE-2439 review finding.
func TestSnapshotHeadChangeAfterTerminalPRRaisesNoEvent(t *testing.T) {
	for _, state := range []string{"merged", "closed"} {
		t.Run(state, func(t *testing.T) {
			f := newLiveDeliveryFixture(t, "running", false)
			f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: "che2436-head", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
			dbfx.Exec(t, `UPDATE github_pull_request SET state = $2, head_sha = $3 WHERE id = $1`, f.prID, state, headChangeNewHead)
			if err := testHandler.TaskService.ApplyPRLifecycleEvent(context.Background(), service.PRLifecycleEvent{PRID: f.prID, Kind: state}); err != nil {
				t.Fatal(err)
			}
			f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: headChangeNewHead, BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
			if kinds := f.nextTurnKinds(t); len(kinds) != 0 {
				t.Fatalf("%s PR revived next-turn causes after lifecycle stop: %v", state, kinds)
			}
		})
	}
}

// CHE-2529: a snapshot that applies after the PR merged or closed must not raise
// conflict or checks-failed events; the lifecycle stop already ran and would not
// see them.

// terminate moves the fixture's PR to a terminal state the way the webhook does.
func (f liveDeliveryFixture) terminate(t *testing.T, state string) {
	t.Helper()
	f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: "che2436-head", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
	dbfx.Exec(t, `UPDATE github_pull_request SET state = $2 WHERE id = $1`, f.prID, state)
	if err := testHandler.TaskService.ApplyPRLifecycleEvent(context.Background(), service.PRLifecycleEvent{PRID: f.prID, Kind: state}); err != nil {
		t.Fatal(err)
	}
}

func (f liveDeliveryFixture) actionRequiredEvents(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM issue_pr_event WHERE pull_request_id = $1 AND kind IN ('conflict', 'checks_failed', 'head_changed')`, f.prID)
}

func (f liveDeliveryFixture) prEventReceipts(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt r JOIN issue_wakeup w ON w.id = r.wakeup_id WHERE w.issue_id = $1 AND r.event_type = 'pr.event'`, f.issueID)
}

func (f liveDeliveryFixture) taskCount(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, f.issueID)
}

func TestSnapshotCauseAfterTerminalPRIsNotActionable(t *testing.T) {
	causes := map[string]func(liveDeliveryFixture) ghsnapshot.PRSnapshot{
		"conflict":      liveDeliveryFixture.conflicting,
		"checks_failed": liveDeliveryFixture.checksFailed,
	}
	for _, state := range []string{"merged", "closed"} {
		for cause, snapshot := range causes {
			for _, withChannel := range []bool{true, false} {
				name := state + "/" + cause + "/legacy"
				if withChannel {
					name = state + "/" + cause + "/channel"
				}
				t.Run(name, func(t *testing.T) {
					f := newLiveDeliveryFixture(t, "running", withChannel)
					f.terminate(t, state)
					tasks, receipts := f.taskCount(t), f.prEventReceipts(t)
					f.refresh(t, snapshot(f))
					tick(t)
					if got := f.actionRequiredEvents(t); got != 0 {
						t.Fatalf("%s PR stored %d action-required events from a late %s snapshot, want 0", state, got, cause)
					}
					if got := f.deliveryRows(t); got != 0 {
						t.Fatalf("delivery rows = %d, want 0", got)
					}
					if kinds := f.nextTurnKinds(t); len(kinds) != 0 {
						t.Fatalf("next-turn fallback selected %v for a %s PR, want none", kinds, state)
					}
					if got := f.prEventReceipts(t); got != receipts {
						t.Fatalf("pr.event receipts %d -> %d, want unchanged", receipts, got)
					}
					if got := f.taskCount(t); got != tasks {
						t.Fatalf("tasks %d -> %d, want unchanged", tasks, got)
					}
				})
			}
		}
	}
}

// Positive control for the terminal cases: on an open PR the same route, snapshot
// then fallback tick, records a pr.event receipt.
func TestSnapshotCauseOnOpenPRReachesFallbackReceipt(t *testing.T) {
	for cause, snapshot := range map[string]func(liveDeliveryFixture) ghsnapshot.PRSnapshot{
		"conflict":      liveDeliveryFixture.conflicting,
		"checks_failed": liveDeliveryFixture.checksFailed,
	} {
		t.Run(cause, func(t *testing.T) {
			f := newLiveDeliveryFixture(t, "running", false)
			f.refresh(t, snapshot(f))
			tick(t)
			if got := f.prEventReceipts(t); got != 1 {
				t.Fatalf("pr.event receipts after a %s snapshot on an open PR = %d, want 1", cause, got)
			}
		})
	}
}

// Reopen: causes observed after the PR is open again are actionable again.
func TestSnapshotCauseAfterReopenIsActionable(t *testing.T) {
	f := newLiveDeliveryFixture(t, "running", true)
	f.terminate(t, "closed")
	f.refresh(t, f.conflicting())
	if got := f.actionRequiredEvents(t); got != 0 {
		t.Fatalf("closed PR stored %d action-required events, want 0", got)
	}
	dbfx.Exec(t, `UPDATE github_pull_request SET state = 'open' WHERE id = $1`, f.prID)
	f.refresh(t, ghsnapshot.PRSnapshot{HeadSHA: "che2436-head", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
	f.refresh(t, f.conflicting())
	got, err := f.claim(t)
	if err != nil {
		t.Fatalf("ClaimNextTaskPREvent after reopen: %v", err)
	}
	if got.Kind != "conflict" {
		t.Fatalf("claimed %+v, want the conflict raised after reopen", got)
	}
}

// CHE-2600: a typed live notice that the run accepts handles the cause. A legacy
// PR rule receipt, new or already waiting, must not start another run once the
// live run ends; a failed or unacknowledged notice keeps the one fallback wake.
// Every step runs through production entry points: task enqueue, claim and start
// with capability negotiation, the claim and ack handlers, and task completion.

type liveRun struct {
	fx     coalesceFixture
	taskID string
}

// queueRun enqueues the agent's run on the fixture's issue the way an assignment
// does; it stays queued until start.
func queueRun(t *testing.T, fx coalesceFixture) liveRun {
	t.Helper()
	runtimeID := dbfx.Runtime(t, "che2600-claude", testutil.Cols{"provider": "claude"})
	dbfx.Exec(t, `UPDATE agent SET runtime_id=$2 WHERE id=$1`, fx.agentID, runtimeID)
	issue, err := testHandler.Queries.GetIssue(t.Context(), parseUUID(fx.issueID))
	if err != nil {
		t.Fatal(err)
	}
	task, err := testHandler.TaskService.EnqueueTaskForIssue(t.Context(), issue)
	if err != nil {
		t.Fatalf("EnqueueTaskForIssue: %v", err)
	}
	return liveRun{fx: fx, taskID: uuidToString(task.ID)}
}

// start claims the queued run and starts it, negotiating typed PR-event delivery.
func (r liveRun) start(t *testing.T) {
	t.Helper()
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id FROM agent WHERE id=$1`, r.fx.agentID).Scan(&runtimeID)
	claimed, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), parseUUID(runtimeID))
	if err != nil || claimed == nil || uuidToString(claimed.ID) != r.taskID {
		t.Fatalf("ClaimTaskForRuntime = %v, %v; want task %s", claimed, err, r.taskID)
	}
	if _, err := testHandler.TaskService.StartTask(t.Context(), claimed.ID, service.TaskStartCapabilities{PREvent: true}); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM task_pr_event_capability WHERE task_id=$1`, r.taskID); n != 1 {
		t.Fatalf("PR-event capability rows = %d, want 1", n)
	}
}

// ack claims the pending typed notice and acknowledges it through the daemon handlers.
func (r liveRun) ack(t *testing.T, delivered bool) {
	t.Helper()
	var claim map[string]any
	testutil.Call(t, testHandler.ClaimTaskPREvent, withURLParam(newOwnerDaemonRequest(http.MethodPost, "/claim", map[string]any{}), "taskId", r.taskID)).
		Want(http.StatusOK).JSON(&claim)
	eventID, _ := claim["event_id"].(string)
	if eventID == "" {
		t.Fatalf("claim carried no event: %v", claim)
	}
	req := withURLParams(newOwnerDaemonRequest(http.MethodPost, "/ack", map[string]any{"delivered": delivered}), "taskId", r.taskID, "eventId", eventID)
	testutil.Call(t, testHandler.AckTaskPREvent, req).Want(http.StatusOK)
}

func (r liveRun) complete(t *testing.T) {
	t.Helper()
	if _, err := testHandler.TaskService.CompleteTask(t.Context(), parseUUID(r.taskID), []byte(`{}`), "", "", "", false, "", ""); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
}

func TestLiveNoticeLeavesNoRedundantRun(t *testing.T) {
	causes := []struct {
		name string
		snap func(head string) ghsnapshot.PRSnapshot
	}{
		{"conflict", func(h string) ghsnapshot.PRSnapshot { return conflictingSnapshot(h, "base-1") }},
		{"checks_failed", failingSnapshot},
	}
	// legacyFirst: the run is still queued when the snapshot lands, so the legacy
	// rule queues its receipt before any typed notice exists.
	scenarios := []struct {
		name        string
		legacyFirst bool
		finish      func(t *testing.T, run liveRun)
		wantRuns    int
	}{
		{"acked live notice", false, func(t *testing.T, run liveRun) { run.ack(t, true); run.complete(t) }, 0},
		{"acked live notice after a waiting legacy receipt", true, func(t *testing.T, run liveRun) { run.ack(t, true); run.complete(t) }, 0},
		{"delivery failed", false, func(t *testing.T, run liveRun) { run.ack(t, false); run.complete(t) }, 1},
		{"turn ended before ack", false, func(t *testing.T, run liveRun) { run.complete(t) }, 1},
	}
	n := int32(260000)
	for _, cause := range causes {
		for _, sc := range scenarios {
			n++
			t.Run(cause.name+"/"+sc.name, func(t *testing.T) {
				if testHandler == nil {
					t.Skip("database not available")
				}
				head := "che2600-" + cause.name[:4] + "-" + sc.name[:4] + sc.name[len(sc.name)-3:]
				fx := newCoalesceFixture(t, int64(n), n, head)
				run := queueRun(t, fx)
				fx.set(cause.snap(head))
				if sc.legacyFirst {
					fx.refresh()
					run.start(t)
				} else {
					run.start(t)
					fx.refresh()
				}
				if sc.legacyFirst {
					fx.refresh() // the same snapshot again: the live run now holds the channel
				}
				sc.finish(t, run)
				fx.sweep()
				if got := fx.runs(); got != sc.wantRuns {
					t.Fatalf("started %d follow-up runs, want %d", got, sc.wantRuns)
				}
			})
		}
	}
}

// CHE-2540: one PR event wakes an issue once. These tests drive the real
// snapshot pipeline: capture in the snapshot transaction, the legacy PR rule
// from the applied callback, then the pr.event next-turn fallback.

type coalesceFixture struct {
	set     func(snap ghsnapshot.PRSnapshot)
	refresh func()
	sweep   func()
	runs    func() int
	issueID string
	agentID string
}

func newCoalesceFixture(t *testing.T, installationID int64, prNumber int32, head string) coalesceFixture {
	t.Helper()
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-2540 coalesce", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	pr := linkedPRForWakeup(t, fx, installationID, prNumber, head)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM issue_pr_event WHERE pull_request_id=$1`, pr.ID)
	})
	setWorkspacePRWakeSetting(t, "github_enabled", true)

	current := ghsnapshot.PRSnapshot{HeadSHA: head, BaseRef: "main", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"}
	refresh := startSnapshotRefresh(t, installationID, prNumber, func() ghsnapshot.PRSnapshot { return current })
	finish := func() {
		testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed',started_at=COALESCE(started_at,clock_timestamp()),completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, fx.child.ID)
	}
	return coalesceFixture{
		set:     func(snap ghsnapshot.PRSnapshot) { current = snap },
		refresh: refresh,
		// An issue holds one run at a time, so a duplicate cause only shows once
		// the first run has started and ended.
		sweep: func() {
			for range 4 {
				finish()
				if err := (&service.IssueWakeupService{Tasks: testHandler.TaskService}).TickWorkspaces(context.Background(), parseUUID(testWorkspaceID)); err != nil {
					t.Fatal(err)
				}
				finish()
			}
		},
		issueID: fx.child.ID, agentID: agentID,
		runs: func() int {
			return prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention") + prRuleWakeups(t, fx.child.ID, agentID, "pr_checks_failed")
		},
	}
}

func conflictingSnapshot(head, base string) ghsnapshot.PRSnapshot {
	return ghsnapshot.PRSnapshot{HeadSHA: head, BaseRef: "main", BaseSHA: base, Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"}
}

func failingSnapshot(head string) ghsnapshot.PRSnapshot {
	return ghsnapshot.PRSnapshot{HeadSHA: head, BaseRef: "main", BaseSHA: "base-1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", HasChecks: true, RollupState: "FAILURE"}
}

func setPREventCapture(t *testing.T, kind string, on bool) {
	t.Helper()
	var original []byte
	if err := testPool.QueryRow(context.Background(), `SELECT COALESCE(settings, '{}'::jsonb) FROM workspace WHERE id=$1`, testWorkspaceID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings=$2::jsonb WHERE id=$1`, testWorkspaceID, original)
	})
	if _, err := testPool.Exec(context.Background(),
		`UPDATE workspace SET settings=COALESCE(settings, '{}'::jsonb)||jsonb_build_object('pr_event_capture', jsonb_build_object($2::text, $3::boolean)) WHERE id=$1`,
		testWorkspaceID, kind, on); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotConflictWakesOnceThroughLegacyRuleAndFallback(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newCoalesceFixture(t, 254001, 254001, "che2540-conflict")
	fx.set(conflictingSnapshot("che2540-conflict", "base-1"))
	fx.refresh()
	fx.sweep()
	if got := fx.runs(); got != 1 {
		t.Fatalf("one conflict started %d runs, want 1", got)
	}
}

func TestSnapshotChecksFailedWakesOnceThroughLegacyRuleAndFallback(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newCoalesceFixture(t, 254002, 254002, "che2540-checks")
	fx.set(failingSnapshot("che2540-checks"))
	fx.refresh()
	fx.sweep()
	if got := fx.runs(); got != 1 {
		t.Fatalf("one failing head started %d runs, want 1", got)
	}
}

// The conflict clears and returns on a new base commit under the same head: a
// new event, while the legacy pair key (head and base branch) stays silent, so
// only the fallback carries it.
func TestSnapshotConflictOnNewBaseOfSameHeadWakesAgain(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newCoalesceFixture(t, 254003, 254003, "che2540-base")
	fx.set(conflictingSnapshot("che2540-base", "base-1"))
	fx.refresh()
	fx.sweep()
	fx.set(ghsnapshot.PRSnapshot{HeadSHA: "che2540-base", BaseRef: "main", BaseSHA: "base-2", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"})
	fx.refresh()
	fx.set(conflictingSnapshot("che2540-base", "base-3"))
	fx.refresh()
	fx.sweep()
	if got := fx.runs(); got != 2 {
		t.Fatalf("a conflict on a new base started %d runs in total, want 2", got)
	}
}

// Guards, green before the change: with event capture off the legacy rule is
// the only carrier and still wakes once.
func TestSnapshotConflictWithCaptureOffWakesOnceThroughLegacyRule(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	setPREventCapture(t, "conflict", false)
	fx := newCoalesceFixture(t, 254004, 254004, "che2540-off")
	fx.set(conflictingSnapshot("che2540-off", "base-1"))
	fx.refresh()
	fx.sweep()
	if got := fx.runs(); got != 1 {
		t.Fatalf("legacy-only conflict started %d runs, want 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue_pr_event e JOIN github_pull_request pr ON pr.id=e.pull_request_id WHERE pr.pr_number=254004`); got != 0 {
		t.Fatalf("capture off stored %d events, want 0", got)
	}
}

// CHE-4972: merged reports PR state only. The pr_merged rule already wakes the
// issue, so the next-turn fallback must not start a second pr_needs_attention
// run that ends with no change. closed has no rule and stays selected.
func TestLifecycleEventsDoNotQueuePRAttentionWake(t *testing.T) {
	for _, kind := range []ghsnapshot.PREventKind{ghsnapshot.PREventMerged} {
		t.Run(string(kind), func(t *testing.T) {
			f := newLiveDeliveryFixture(t, "running", false)
			tasks, receipts := f.taskCount(t), f.prEventReceipts(t)
			if _, err := ghsnapshot.CapturePREvent(context.Background(), testHandler.Queries, ghsnapshot.PREventInput{
				PRID: f.prID, Kind: kind, HeadSHA: "che2436-head", ObservedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			if got := dbfx.Count(t, `SELECT count(*) FROM issue_pr_event WHERE pull_request_id = $1 AND kind = $2`, f.prID, string(kind)); got != 1 {
				t.Fatalf("stored %d %s events, want 1", got, kind)
			}
			tick(t)
			if kinds := f.nextTurnKinds(t); len(kinds) != 0 {
				t.Fatalf("next-turn fallback selected %v, want none", kinds)
			}
			if got := f.prEventReceipts(t); got != receipts {
				t.Fatalf("pr.event receipts %d -> %d, want unchanged", receipts, got)
			}
			if got := f.taskCount(t); got != tasks {
				t.Fatalf("tasks %d -> %d, want unchanged", tasks, got)
			}
		})
	}
}

// CHE-6991: an ack that lost to the dispatcher's fallback gets no row and is
// logged as late_ack_after_fallback. Nothing else is logged that way.

func TestLateAckAfterFallbackIsLogged(t *testing.T) {
	for name, delivered := range map[string]bool{"delivered": true, "failed": false} {
		t.Run(name, func(t *testing.T) {
			w := newWakeupItemFixture(t, protocol.DaemonCapabilityTaskSupplementPREventV2).seed(t, "fallback", "turn_ended", 1, "5 seconds")
			logs := captureLogs(t)
			w.ack(t, delivered, http.StatusConflict)
			if !strings.Contains(logs.String(), "late_ack_after_fallback") || !strings.Contains(logs.String(), w.eventID) {
				t.Fatalf("log = %q, want late_ack_after_fallback naming the item", logs.String())
			}
		})
	}
}

func TestRefusedAckOfOtherItemsIsNotLoggedAsLate(t *testing.T) {
	for _, status := range []string{"failed", "pending"} {
		t.Run(status, func(t *testing.T) {
			w := newWakeupItemFixture(t, protocol.DaemonCapabilityTaskSupplementPREventV2).seed(t, status, "turn_ended", 0, "5 seconds")
			logs := captureLogs(t)
			w.ack(t, true, http.StatusConflict)
			if strings.Contains(logs.String(), "late_ack_after_fallback") {
				t.Fatalf("refusal logged late_ack_after_fallback: %q", logs.String())
			}
		})
	}
}

func TestAcceptedAckIsNotLoggedAsLate(t *testing.T) {
	w := newWakeupItemFixture(t, protocol.DaemonCapabilityTaskSupplementPREventV2).seed(t, "delivering", "", 1, "5 seconds")
	logs := captureLogs(t)
	w.ack(t, true, http.StatusOK)
	if strings.Contains(logs.String(), "late_ack_after_fallback") {
		t.Fatalf("accepted ack logged: %q", logs.String())
	}
}

// CHE-6992 (plan CHE-6971, step 6): a PR item and a joined condition firing sit
// in the same running run. Each settles through its own item; only the CHE-2600
// step retires the legacy pr_checks_failed receipt, and it never touches the
// condition receipt. Every step runs through production entry points.

func setLiveJoinMode(t *testing.T, mode string) {
	t.Helper()
	var original []byte
	if err := testPool.QueryRow(context.Background(), `SELECT COALESCE(settings, '{}'::jsonb) FROM workspace WHERE id=$1`, testWorkspaceID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings=$2::jsonb WHERE id=$1`, testWorkspaceID, original)
	})
	if _, err := testPool.Exec(context.Background(),
		`UPDATE workspace SET settings=COALESCE(settings, '{}'::jsonb)||jsonb_build_object('wakeup_live_join', jsonb_build_object('mode', $2::text)) WHERE id=$1`,
		testWorkspaceID, mode); err != nil {
		t.Fatal(err)
	}
}

// startV2 is start with the daemon offering v2: typed PR events plus wakeup items.
func (r liveRun) startV2(t *testing.T) {
	t.Helper()
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id FROM agent WHERE id=$1`, r.fx.agentID).Scan(&runtimeID)
	claimed, err := testHandler.TaskService.ClaimTaskForRuntime(t.Context(), parseUUID(runtimeID))
	if err != nil || claimed == nil || uuidToString(claimed.ID) != r.taskID {
		t.Fatalf("ClaimTaskForRuntime = %v, %v; want task %s", claimed, err, r.taskID)
	}
	if _, err := testHandler.TaskService.StartTask(t.Context(), claimed.ID, service.TaskStartCapabilities{PREvent: true, PREventV2: true}); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
}

// claimItem claims the next pending item of the run and returns its id.
func (r liveRun) claimItem(t *testing.T) string {
	t.Helper()
	var claim map[string]any
	testutil.Call(t, testHandler.ClaimTaskPREvent, withURLParam(newOwnerDaemonRequest(http.MethodPost, "/claim", map[string]any{}), "taskId", r.taskID)).
		Want(http.StatusOK).JSON(&claim)
	id, _ := claim["event_id"].(string)
	if id == "" {
		t.Fatalf("claim carried no item: %v", claim)
	}
	return id
}

func (r liveRun) ackItem(t *testing.T, eventID string) {
	t.Helper()
	req := withURLParams(newOwnerDaemonRequest(http.MethodPost, "/ack", map[string]any{"delivered": true}), "taskId", r.taskID, "eventId", eventID)
	testutil.Call(t, testHandler.AckTaskPREvent, req).Want(http.StatusOK)
}

func TestLiveJoinAndChecksFailedItemSettleThroughTheirOwnItems(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const head = "che6992-checks"
	fx := newCoalesceFixture(t, 699201, 699201, head)
	setLiveJoinMode(t, "block")
	testHandler.TaskService.PRSnapshotsEnabled = true
	t.Cleanup(func() { testHandler.TaskService.PRSnapshotsEnabled = false })

	// The head fails while the run is still queued: the legacy rule queues its
	// receipt and the snapshot pipeline captures the typed event. The run then
	// starts offering v2, and the same snapshot lands again.
	run := queueRun(t, fx)
	fx.set(failingSnapshot(head))
	fx.refresh()
	run.startV2(t)
	fx.refresh()
	var source pgtype.UUID
	if err := source.Scan(run.taskID); err != nil {
		t.Fatal(err)
	}
	ruleID := createRule(t, fx.issueID, fx.agentID, source, service.WakeupInput{
		Instruction: "Review the finished checks", Kind: "event", Mode: "continuous",
		Condition: json.RawMessage(`{"type":"pull_request","event":"checks_finished"}`),
	})
	dbfx.Exec(t, `UPDATE issue_wakeup SET next_fire_at = now() WHERE id = $1`, ruleID)
	runWakeupTick(t)

	if got := wakeupRunsOf(t, ruleID); got != 0 {
		t.Fatalf("the joined firing started %d runs of its own, want 0", got)
	}
	kinds := func() map[string]int {
		out := map[string]int{}
		rows, err := testPool.Query(context.Background(), `SELECT item_kind, count(*) FROM task_pr_event_delivery WHERE task_id=$1 GROUP BY 1`, run.taskID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				t.Fatal(err)
			}
			out[k] = n
		}
		return out
	}
	if got := kinds(); got["wakeup"] != 1 || got["pr_event"] != 1 {
		t.Fatalf("items by kind = %v, want one wakeup and one pr_event", got)
	}
	pending := func(where string, args ...any) int {
		return dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt r JOIN issue_wakeup w ON w.id=r.wakeup_id
			WHERE w.issue_id=$1 AND r.processed_at IS NULL AND `+where, append([]any{fx.issueID}, args...)...)
	}
	legacy := func() int { return pending(`w.system_rule='pr_checks_failed'`) }
	condition := func() int { return pending(`w.id=$2`, ruleID) }
	if legacy() != 1 || condition() != 1 {
		t.Fatalf("before any ack: pending legacy=%d condition=%d, want 1 and 1", legacy(), condition())
	}

	// Ack the PR item first: the CHE-2600 step retires the legacy receipt only.
	first, second := run.claimItem(t), run.claimItem(t)
	kindOf := func(id string) string {
		var k string
		dbfx.QueryRow(t, `SELECT item_kind FROM task_pr_event_delivery WHERE event_id=$1`, id).Scan(&k)
		return k
	}
	prItem, wakeItem := first, second
	if kindOf(first) == "wakeup" {
		prItem, wakeItem = second, first
	}
	if kindOf(prItem) != "pr_event" || kindOf(wakeItem) != "wakeup" {
		t.Fatalf("claimed kinds %s and %s, want one pr_event and one wakeup", kindOf(first), kindOf(second))
	}
	run.ackItem(t, prItem)
	if legacy() != 0 {
		t.Fatalf("the acked PR item left %d legacy receipts pending, want 0", legacy())
	}
	if condition() != 1 {
		t.Fatalf("the acked PR item touched the condition receipt: pending = %d, want 1", condition())
	}

	// The wakeup item settles through its own ack and the host's completion.
	run.ackItem(t, wakeItem)
	if condition() != 1 {
		t.Fatalf("a delivered wakeup item consumed its receipt before the host ended: pending = %d, want 1", condition())
	}
	run.complete(t)
	runWakeupTick(t)
	if condition() != 0 {
		t.Fatalf("after the host completed, the condition receipt is still pending (%d)", condition())
	}
	if outcome, task := lastWakeupOutcome(t, fx.issueID); outcome != "joined_live" || task != run.taskID {
		t.Fatalf("wakeup outcome = %q task %q, want joined_live in host %s", outcome, task, run.taskID)
	}
	fx.sweep()
	if got := wakeupRunsOf(t, ruleID); got != 0 || fx.runs() != 0 {
		t.Fatalf("follow-up runs: condition=%d pr rules=%d, want none", got, fx.runs())
	}
}

// CHE-2796: a stacked child PR (base = its parent's head branch) keeps a
// decided CLEAN snapshot when the parent merges, because the merge handler only
// invalidated PRs on the merged PR's own base. GitHub then retargets the child
// to the default branch and it can turn CONFLICTING with no snapshot refresh.
func seedDecidedCleanPR(t *testing.T, workspaceID pgtype.UUID, installationID int64, number int32, baseRef string) pgtype.UUID {
	t.Helper()
	now := time.Now().UTC()
	pr, err := testHandler.Queries.UpsertGitHubPullRequest(context.Background(), db.UpsertGitHubPullRequestParams{
		WorkspaceID: workspaceID, InstallationID: installationID,
		RepoOwner: "acme", RepoName: "widget", PrNumber: number, Title: "stack child", State: "open",
		HtmlUrl:     fmt.Sprintf("https://github.com/acme/widget/pull/%d", number),
		PrCreatedAt: pgtype.Timestamptz{Time: now, Valid: true}, PrUpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
		HeadSha: fmt.Sprintf("che2796-%d", number), ClearMergeableState: pgtype.Bool{Bool: true, Valid: true},
	})
	if err != nil {
		t.Fatalf("UpsertGitHubPullRequest: %v", err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET snapshot_base_ref=$2, snapshot_head_sha=head_sha, snapshot_fetched_at=now(),
		api_mergeable='MERGEABLE', api_merge_state_status='CLEAN', checks_rollup_state='SUCCESS' WHERE id=$1`, pr.ID, baseRef); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
	return pr.ID
}

// enableRefreshWithFailingFetch turns the refresh pipeline on so the merge
// handler's invalidation runs; every fetch fails, leaving the cleared state.
func enableRefreshWithFailingFetch(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	client, err := ghsnapshot.NewClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	refresh := ghsnapshot.NewManagerWithFetcher(client, testHandler.Queries, testPool,
		func(_ context.Context, _ *ghsnapshot.Client, _ int64, _, _ string, number int32) (*ghsnapshot.PRSnapshot, error) {
			return nil, fmt.Errorf("test fetch for #%d", number)
		}, nil)
	previous := testHandler.PRRefresh
	testHandler.PRRefresh = refresh
	ctx, cancel := context.WithCancel(context.Background())
	refresh.Start(ctx)
	t.Cleanup(func() {
		cancel()
		testHandler.PRRefresh = previous
	})
}

func storedMergeState(t *testing.T, id pgtype.UUID) pgtype.Text {
	t.Helper()
	var state pgtype.Text
	if err := testPool.QueryRow(context.Background(), `SELECT api_merge_state_status FROM github_pull_request WHERE id=$1`, id).Scan(&state); err != nil {
		t.Fatalf("read merge state: %v", err)
	}
	return state
}

func TestParentMergeInvalidatesStackChildSnapshot(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2796001
	fx := newPRMergeWebhookFixture(t, installationID)
	enableRefreshWithFailingFetch(t)
	child := seedDecidedCleanPR(t, parseUUID(testWorkspaceID), installationID, 2796301, "fix/ship-it")

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 2796300, "acme", "widget", installationID)
	payload["pull_request"].(map[string]any)["base"] = map[string]any{"ref": "main"}
	postSignedGitHubWebhook(t, fx.secret, payload, "che2796-parent-merge")

	if state := storedMergeState(t, child); state.Valid {
		t.Fatalf("stack child kept merge state %q after its parent merged", state.String)
	}
}

func TestRetargetEditInvalidatesAPIMergeState(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2796002
	fx := newPRMergeWebhookFixture(t, installationID)
	enableRefreshWithFailingFetch(t)
	child := seedDecidedCleanPR(t, parseUUID(testWorkspaceID), installationID, 2796302, "fix/ship-it")

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 2796302, "acme", "widget", installationID)
	payload["action"] = "edited"
	pr := payload["pull_request"].(map[string]any)
	pr["state"], pr["merged"], pr["merged_at"], pr["closed_at"] = "open", false, nil, nil
	pr["updated_at"] = time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	pr["base"] = map[string]any{"ref": "main"}
	payload["changes"] = map[string]any{"base": map[string]any{"ref": map[string]any{"from": "fix/ship-it"}}}
	postSignedGitHubWebhook(t, fx.secret, payload, "che2796-retarget")

	if state := storedMergeState(t, child); state.Valid {
		t.Fatalf("retargeted PR kept merge state %q", state.String)
	}
}

// A GitHub-disabled workspace sharing the installation keeps its stored verdict:
// the refresh pipeline excludes it, so a cleared row could never be repaired.
func TestRetargetEditSkipsGitHubDisabledWorkspace(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 2796003
	disabled := bindSecondWorkspaceForTest(t, "che2796-disabled", "C96", installationID)
	fx := newPRMergeWebhookFixture(t, installationID)
	enableRefreshWithFailingFetch(t)
	if _, err := testPool.Exec(context.Background(), `UPDATE workspace SET settings = '{"github_enabled": false}' WHERE id = $1`, disabled); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM github_pull_request WHERE workspace_id = $1`, disabled)
	})
	enabledPR := seedDecidedCleanPR(t, parseUUID(testWorkspaceID), installationID, 2796303, "fix/ship-it")
	disabledPR := seedDecidedCleanPR(t, disabled, installationID, 2796303, "fix/ship-it")

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 2796303, "acme", "widget", installationID)
	payload["action"] = "edited"
	pr := payload["pull_request"].(map[string]any)
	pr["state"], pr["merged"], pr["merged_at"], pr["closed_at"] = "open", false, nil, nil
	pr["updated_at"] = time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	pr["base"] = map[string]any{"ref": "main"}
	payload["changes"] = map[string]any{"base": map[string]any{"ref": map[string]any{"from": "fix/ship-it"}}}
	postSignedGitHubWebhook(t, fx.secret, payload, "che2796-retarget-disabled")

	if state := storedMergeState(t, enabledPR); state.Valid {
		t.Fatalf("enabled workspace kept merge state %q", state.String)
	}
	if state := storedMergeState(t, disabledPR); state.String != "CLEAN" {
		t.Fatalf("GitHub-disabled workspace merge state = %q, want CLEAN", state.String)
	}
}

// CHE-2599: the legacy pr_checks_failed callback must not wake an issue for a
// merged or closed PR when a late failing snapshot applies. The capture guard
// of CHE-2529 stores no event for that input, so only the callback itself can
// refuse it.

func (f liveDeliveryFixture) legacyChecksFailedReceipts(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt r JOIN issue_wakeup w ON w.id = r.wakeup_id WHERE w.issue_id = $1 AND w.system_rule = 'pr_checks_failed' AND r.event_type = 'pr.checks_failed'`, f.issueID)
}

// legacyChecksFailedTasks counts receipts that started a task, so a receipt for
// an unroutable issue cannot pass for a wake.
func (f liveDeliveryFixture) legacyChecksFailedTasks(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt r JOIN issue_wakeup w ON w.id = r.wakeup_id WHERE w.issue_id = $1 AND w.system_rule = 'pr_checks_failed' AND r.event_type = 'pr.checks_failed' AND r.task_id IS NOT NULL`, f.issueID)
}

// newRoutableFixture makes the issue routable (assigned to the fixture's
// runnable agent) and turns the legacy rule on, so a wake that fires starts a
// task.
func newRoutableFixture(t *testing.T) liveDeliveryFixture {
	t.Helper()
	f := newLiveDeliveryFixture(t, "running", false)
	setIssueAssigneeDirect(t, f.issueID, "agent", f.agentID)
	setWorkspacePRWakeSetting(t, "github_wake_on_ci_failure", true)
	return f
}

// finishTask ends the live run so the scheduler tick below is the only thing
// that could still start work.
func (f liveDeliveryFixture) finishTask(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, f.taskID)
}

func TestLegacyChecksFailedAfterTerminalPRDoesNotWake(t *testing.T) {
	for _, state := range []string{"merged", "closed"} {
		t.Run(state, func(t *testing.T) {
			f := newRoutableFixture(t)
			f.terminate(t, state)
			tasks := f.taskCount(t)
			f.refresh(t, f.checksFailed())
			f.finishTask(t)
			tick(t)
			if got := f.legacyChecksFailedReceipts(t); got != 0 {
				t.Fatalf("late failing snapshot on a %s PR recorded %d legacy receipts, want 0", state, got)
			}
			if got := f.taskCount(t); got != tasks {
				t.Fatalf("tasks %d -> %d after a late failing snapshot on a %s PR, want unchanged", tasks, got, state)
			}
		})
	}
}

// Reopen: a failure observed once the PR is open again wakes as before.
func TestLegacyChecksFailedAfterReopenWakes(t *testing.T) {
	f := newRoutableFixture(t)
	f.terminate(t, "closed")
	f.refresh(t, f.checksFailed())
	if got := f.legacyChecksFailedReceipts(t); got != 0 {
		t.Fatalf("closed PR recorded %d legacy receipts, want 0", got)
	}
	f.finishTask(t)
	dbfx.Exec(t, `UPDATE github_pull_request SET state = 'open' WHERE id = $1`, f.prID)
	f.refresh(t, f.checksFailed())
	tick(t)
	if got := f.legacyChecksFailedTasks(t); got != 1 {
		t.Fatalf("failure after reopen started %d legacy tasks, want 1", got)
	}
}

// Positive control: on an open PR the failure wakes as it does today.
func TestLegacyChecksFailedOnOpenPRWakes(t *testing.T) {
	f := newRoutableFixture(t)
	f.refresh(t, f.checksFailed())
	f.finishTask(t)
	tick(t)
	if got := f.legacyChecksFailedTasks(t); got != 1 {
		t.Fatalf("failure on an open PR started %d legacy tasks, want 1", got)
	}
}

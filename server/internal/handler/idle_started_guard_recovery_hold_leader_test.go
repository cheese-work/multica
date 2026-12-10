package handler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// CHE-12102 (S3): a permitted recovery hold moves the issue to `blocked`, and
// that move starts the blocked step's handler (the Leader) exactly once.

func holdLeaderFixture(t *testing.T) (issueID, leaderID string) {
	t.Helper()
	addWorkflowStatuses(t)
	setWatchdogMode(t, "on")
	authorID := createHandlerTestAgent(t, "s3-author-"+uuid.NewString()[:8], []byte("[]"))
	leaderID = createHandlerTestAgent(t, "s3-leader-"+uuid.NewString()[:8], []byte("[]"))
	wf := createTestWorkflowSteps(t, "S3-Hold-"+workflowTestSuffix(), []map[string]any{
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": leaderID}},
		{"status_key": "done"},
	})
	proj := createWorkflowTestProject(t, "S3 Hold")
	setProjectWorkflow(t, proj, map[string]any{"workflow_id": wf.ID})
	issueID = dbfx.Issue(t, "fix(watchdog): s3 hold", testutil.Cols{"status": "in_progress", "project_id": proj, "assignee_type": "agent", "assignee_id": authorID, "created_at": time.Now().Add(-30 * time.Minute)})
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_handoff_dispatch WHERE issue_id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_step_watchdog_action WHERE issue_id = $1`, issueID)
	})
	return issueID, leaderID
}

func settleS3Hold(t *testing.T, issueID string) recoveryResult {
	t.Helper()
	res, err := testHandler.settleRecoveryTasklessHold(context.Background(), recoveryHoldRequest{
		IssueID:     parseUUID(issueID),
		WorkspaceID: parseUUID(testWorkspaceID),
		Reason:      recoveryReasonMissingAuthor,
		IdleSince:   time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("settle hold: %v", err)
	}
	return res
}

func leaderTasks(t *testing.T, issueID, leaderID string) int {
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, leaderID)
}

// Tests 1 and 2: one hold, one comment without an agent mention, one Leader
// task; replay and five sweeps add nothing.
func TestS3_HoldStartsLeaderOnceAndReplayIsIdempotent(t *testing.T) {
	issueID, leaderID := holdLeaderFixture(t)
	res := settleS3Hold(t, issueID)
	if res.Outcome != recoveryOutcomeHeld {
		t.Fatalf("outcome = %q, want held", res.Outcome)
	}
	if got := leaderTasks(t, issueID, leaderID); got != 1 {
		t.Fatalf("leader tasks = %d, want 1", got)
	}
	var content string
	dbfx.QueryRow(t, `SELECT content FROM comment WHERE id = $1`, util.UUIDToString(res.CommentID)).Scan(&content)
	if strings.Contains(content, "mention://agent") {
		t.Fatalf("hold comment mentions an agent: %q", content)
	}
	for i := 0; i < 5; i++ {
		settleS3Hold(t, issueID)
	}
	if got := leaderTasks(t, issueID, leaderID); got != 1 {
		t.Fatalf("leader tasks after replay = %d, want 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, issueID); got != 1 {
		t.Fatalf("comments = %d, want 1", got)
	}
}

// Test 4: a paused Leader keeps the hold, starts nothing and does not loop.
func TestS3_PausedLeaderKeepsHoldWithoutTasks(t *testing.T) {
	issueID, leaderID := holdLeaderFixture(t)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, leaderID)
	res := settleS3Hold(t, issueID)
	if res.Outcome != recoveryOutcomeHeld {
		t.Fatalf("outcome = %q, want held", res.Outcome)
	}
	for i := 0; i < 5; i++ {
		settleS3Hold(t, issueID)
		_ = testHandler.SweepIdleStartedIssues(context.Background())
	}
	if got := leaderTasks(t, issueID, leaderID); got != 0 {
		t.Fatalf("paused leader tasks = %d, want 0", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue_handoff_dispatch WHERE issue_id = $1 AND state = 'skipped' AND skip_reason IS NOT NULL`, issueID); got != 1 {
		t.Fatalf("skipped intents with reason = %d, want 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue_step_watchdog_action WHERE issue_id = $1 AND outcome = 'held'`, issueID); got != 1 {
		t.Fatalf("held rows = %d, want 1", got)
	}
}

func agentTasks(t *testing.T, issueID, agentID string) int {
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, agentID)
}

// S2 safety control (7) with a REAL Leader handler on the blocked step: the
// issue's author is scheduling-paused and ordinary progress is old. Sweeps may
// hold the issue, which starts the Leader at most once; they never loop and
// never mint a task for the paused author.
func TestS3_PausedAuthorSafetyControlNeverLoopsLeader(t *testing.T) {
	ctx := context.Background()
	leaderID := createHandlerTestAgent(t, "s3-ctl-leader-"+uuid.NewString()[:8], []byte("[]"))
	fx := setupStage2RecoveryFixtureWithLeader(t, true, leaderID)
	fx.addOrdinaryStatusChange(t, "todo", "in_progress", "ui_or_api")
	fx.ageSignals(t, 15*time.Minute)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, fx.authorID)
	authorBefore := agentTasks(t, fx.issueID, fx.authorID)

	counts := make([]int, 0, 6)
	for i := 0; i < 6; i++ {
		_ = testHandler.SweepIdleStartedIssues(ctx)
		counts = append(counts, agentTasks(t, fx.issueID, leaderID))
	}
	rows := fx.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want exactly 1 (sweeps must not be no-ops)", len(rows))
	}
	if got := agentTasks(t, fx.issueID, fx.authorID); got != authorBefore {
		t.Fatalf("sweeps minted paused-author tasks: %d -> %d", authorBefore, got)
	}
	for i, c := range counts {
		if c > 1 {
			t.Fatalf("leader tasks after sweep %d = %d, want <= 1 (%v)", i+1, c, counts)
		}
	}
	if counts[len(counts)-1] != counts[0] {
		t.Fatalf("leader tasks grew across sweeps: %v", counts)
	}
	// The hold must have happened and started the Leader exactly once.
	if rows[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("recover row outcome = %q, want held", rows[0].Outcome)
	}
	if det := decodeRecoveryDetails(t, rows[0].Details); det.Reason == "" {
		t.Fatalf("hold without reason: %+v", det)
	}
	if counts[0] != 1 || counts[len(counts)-1] != 1 {
		t.Fatalf("leader tasks per sweep = %v, want 1 from the first sweep on", counts)
	}
	var st string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, fx.issueID).Scan(&st)
	if st != "blocked" {
		t.Fatalf("issue status = %q, want blocked", st)
	}
	t.Logf("recover rows=%d leader tasks per sweep=%v", len(rows), counts)
}

// Plan checks 1 and 2 over real sweeps: after the hold, five sweeps (the legacy
// act path off, so no other mutator runs) add no Leader task, comment or row.
func TestS3_HoldThenFiveSweepsKeepOneLeaderTask(t *testing.T) {
	issueID, leaderID := holdLeaderFixture(t)
	settleS3Hold(t, issueID)
	idleGuardSetting(t, `{"mode":"off"}`)
	// Force the independent blocked-dispatch dedup guard off, with no
	// run_guards.stall override, and prove the effective mode is off.
	var prevSettings string
	dbfx.QueryRow(t, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&prevSettings)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1::jsonb WHERE id = $2`, prevSettings, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = (settings - 'run_guards') || jsonb_build_object('blocked_dispatch_dedup', '{"mode":"off"}'::jsonb) WHERE id = $1`, testWorkspaceID)
	if got := service.EffectiveBlockedDispatchMode(context.Background(), testHandler.Queries, parseUUID(testWorkspaceID)); got != "off" {
		t.Fatalf("effective blocked dispatch mode = %q, want off", got)
	}
	commentsBefore := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, issueID)
	for i := 0; i < 5; i++ {
		_ = testHandler.SweepIdleStartedIssues(context.Background())
	}
	if got := leaderTasks(t, issueID, leaderID); got != 1 {
		t.Fatalf("leader tasks after 5 sweeps = %d, want 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, issueID); got != commentsBefore {
		t.Fatalf("comments %d -> %d across sweeps", commentsBefore, got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue_step_watchdog_action WHERE issue_id = $1`, issueID); got > 1 {
		t.Fatalf("watchdog rows = %d, want <= 1", got)
	}
}

// Plan check 5 on the real enqueue path: a derived trigger on an issue with an
// open blocker is refused with ErrIssueHasBlockers, typed issue_has_blockers.
func TestS3_DerivedTriggerOnBlockedIssueReturnsTypedReason(t *testing.T) {
	ctx := context.Background()
	agentID := createHandlerTestAgent(t, "s3-derived-"+uuid.NewString()[:8], []byte("[]"))
	issueID := dbfx.Issue(t, "s3 derived trigger", testutil.Cols{"status": "todo", "assignee_type": "agent", "assignee_id": agentID})
	blockerID := dbfx.Issue(t, "s3 open blocker", testutil.Cols{"status": "in_progress"})
	if err := service.AddIssueBlocker(ctx, testHandler.Queries, parseUUID(testWorkspaceID), parseUUID(issueID), parseUUID(blockerID), "member", parseUUID(testUserID)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_blocker WHERE issue_id = $1`, issueID)
	})
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	var commentID string
	if err := testPool.QueryRow(ctx, `INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type) VALUES ($1, $2, 'member', $3, 'derived trigger', 'comment') RETURNING id`, issueID, testWorkspaceID, testUserID).Scan(&commentID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM comment WHERE id = $1`, commentID) })
	_, err = testHandler.TaskService.EnqueueCommentTriggeredTask(ctx, issue, parseUUID(agentID), parseUUID(commentID), true, false, pgtype.UUID{}, "", pgtype.UUID{}, service.OriginDerived)
	if !errors.Is(err, service.ErrIssueHasBlockers) {
		t.Fatalf("derived enqueue err = %v, want ErrIssueHasBlockers", err)
	}
	if got := commentEnqueueFailureReason(err); got != ReasonIssueHasBlockers {
		t.Fatalf("reason = %q, want %q", got, ReasonIssueHasBlockers)
	}
}

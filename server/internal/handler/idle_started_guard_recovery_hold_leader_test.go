package handler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

// Test 3 (S2 safety control 7 on the real path): an in_progress issue whose
// author is scheduling-paused, with old ordinary progress. Sweeps must not
// loop: at most one recover row and at most one Leader task, and the sweeps
// mint no task for the paused author. Replays add nothing.
func TestS3_PausedAuthorSafetyControlNeverLoopsLeader(t *testing.T) {
	ctx := context.Background()
	fx := setupStage2RecoveryFixture(t, true)
	fx.addOrdinaryStatusChange(t, "todo", "in_progress", "ui_or_api")
	fx.ageSignals(t, 15*time.Minute)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, fx.authorID)
	authorTasksBefore := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, fx.issueID, fx.authorID)

	for i := 0; i < 6; i++ {
		_ = testHandler.SweepIdleStartedIssues(ctx)
	}
	if got := len(fx.recoverRows(t)); got > 1 {
		t.Fatalf("recover rows = %d, want <= 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, fx.issueID, fx.authorID); got != authorTasksBefore {
		t.Fatalf("sweeps minted paused-author tasks: %d -> %d", authorTasksBefore, got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND is_leader_task`, fx.issueID); got > 1 {
		t.Fatalf("leader tasks = %d, want <= 1", got)
	}
}

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type stage2RecoveryFixture struct {
	issueID   string
	projectID string
	authorID  string
	reviewer  string
	runtimeID string
}

func setupStage2RecoveryFixture(t *testing.T, withBlocked bool) stage2RecoveryFixture {
	t.Helper()
	return setupStage2RecoveryFixtureWithLeader(t, withBlocked, "")
}

// setupStage2RecoveryFixtureWithLeader is the fixture with a real handler agent
// (the Leader) on the blocked step when leaderID is set (CHE-12102).
func setupStage2RecoveryFixtureWithLeader(t *testing.T, withBlocked bool, leaderID string) stage2RecoveryFixture {
	t.Helper()
	addWorkflowStatuses(t)
	setWatchdogMode(t, "on")
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,after_minutes}', '5') WHERE id = $1`, testWorkspaceID)

	authorID := createHandlerTestAgent(t, "s2-author-"+uuid.NewString()[:8], []byte("[]"))
	reviewerID := createHandlerTestAgent(t, "s2-reviewer-"+uuid.NewString()[:8], []byte("[]"))
	rtAuthor := dbfx.Runtime(t, "s2-rt-gemini-"+workflowTestSuffix(), testutil.Cols{"provider": "gemini", "status": "online"})
	rtReviewer := dbfx.Runtime(t, "s2-rt-claude-"+workflowTestSuffix(), testutil.Cols{"provider": "claude", "status": "online"})
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1, model = 'gemini-3' WHERE id = $2`, rtAuthor, authorID)
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1, model = 'claude-sonnet-5-5' WHERE id = $2`, rtReviewer, reviewerID)
	runtimeID := rtAuthor

	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": reviewerID}},
		{"status_key": "done"},
	}
	if withBlocked {
		blocked := map[string]any{"status_key": "blocked"}
		if leaderID != "" {
			blocked["handler"] = map[string]any{"type": "agent", "id": leaderID}
		}
		steps = append(steps, blocked)
	}
	wf := createTestWorkflowSteps(t, "S2-Rec-"+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Stage 2 Project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID})

	issueID := dbfx.Issue(t, "fix(watchdog): stage2 issue", testutil.Cols{
		"status":        "in_progress",
		"project_id":    projectID,
		"assignee_type": "agent",
		"assignee_id":   authorID,
		"created_at":    time.Now().Add(-30 * time.Minute),
	})
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_handoff_dispatch WHERE issue_id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_step_watchdog_action WHERE issue_id = $1`, issueID)
	})
	taskID := dbfx.Task(t, authorID, testutil.Cols{"issue_id": issueID, "status": "completed", "runtime_id": runtimeID})
	dbfx.Exec(t, `UPDATE agent_task_queue SET applied_model = 'gemini-3', created_at = now() - interval '15 minutes', completed_at = now() - interval '15 minutes' WHERE id = $1`, taskID)

	return stage2RecoveryFixture{
		issueID:   issueID,
		projectID: projectID,
		authorID:  authorID,
		reviewer:  reviewerID,
		runtimeID: runtimeID,
	}
}

func (f stage2RecoveryFixture) reload(t *testing.T) db.Issue {
	t.Helper()
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(f.issueID))
	if err != nil {
		t.Fatal(err)
	}
	return issue
}

func (f stage2RecoveryFixture) ageSignals(t *testing.T, age time.Duration) {
	t.Helper()
	secs := age.Seconds()
	dbfx.Exec(t, `UPDATE issue SET created_at = now() - make_interval(secs => $1) WHERE id = $2`, secs, f.issueID)
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - make_interval(secs => $1) WHERE issue_id = $2`, secs, f.issueID)
	dbfx.Exec(t, `UPDATE activity_log SET created_at = now() - make_interval(secs => $1) WHERE issue_id = $2`, secs, f.issueID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - make_interval(secs => $1), completed_at = now() - make_interval(secs => $1) WHERE issue_id = $2`, secs, f.issueID)
}

func (f stage2RecoveryFixture) addPR(t *testing.T, state, headSHA, rollup string, prNum int) string {
	t.Helper()
	pr := dbfx.Insert(t, "github_pull_request", testutil.Cols{
		"workspace_id":        testWorkspaceID,
		"installation_id":     1,
		"repo_owner":          "org",
		"repo_name":           "repo",
		"pr_number":           prNum,
		"title":               "test pr",
		"state":               state,
		"html_url":            "https://example.test/pr",
		"head_sha":            headSHA,
		"snapshot_head_sha":   headSHA,
		"snapshot_fetched_at": testutil.Raw("now()"),
		"pr_created_at":       testutil.Raw("now()"),
		"pr_updated_at":       testutil.Raw("now()"),
		"checks_rollup_state": rollup,
	})
	dbfx.InsertNoID(t, "issue_pull_request", testutil.Cols{"issue_id": f.issueID, "pull_request_id": pr}, "issue_id = $1 AND pull_request_id = $2", f.issueID, pr)
	return pr
}

func (f stage2RecoveryFixture) addOrdinaryStatusChange(t *testing.T, from, to, causeKind string) string {
	t.Helper()
	details, _ := json.Marshal(map[string]any{
		"from": from,
		"to":   to,
		"trigger": map[string]any{
			"v": 1,
			"cause": map[string]any{
				"kind": causeKind,
				"by":   map[string]any{"type": "member", "id": testUserID},
			},
			"channel": "web",
		},
	})
	actID := dbfx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"issue_id":     f.issueID,
		"actor_type":   "member",
		"actor_id":     testUserID,
		"action":       "status_changed",
		"details":      string(details),
		"created_at":   testutil.Raw("now() - interval '15 minutes'"),
	})
	dbfx.Exec(t, `UPDATE issue SET status = $1 WHERE id = $2`, to, f.issueID)
	return actID
}

func (f stage2RecoveryFixture) recoverRows(t *testing.T) []db.IssueStepWatchdogAction {
	t.Helper()
	rows, err := testHandler.Queries.ListIssueStepWatchdogActionsForIssue(context.Background(), parseUUID(f.issueID))
	if err != nil {
		t.Fatal(err)
	}
	var out []db.IssueStepWatchdogAction
	for _, r := range rows {
		if r.Action == "recover" {
			out = append(out, r)
		}
	}
	return out
}

func decodeRecoveryDetails(t *testing.T, raw []byte) recoveryLedgerDetails {
	t.Helper()
	var d recoveryLedgerDetails
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("unmarshal recovery details: %v (raw=%s)", err, string(raw))
	}
	return d
}

func TestStage2_SchemaAndUniqueIndexPreserved(t *testing.T) {
	ctx := context.Background()
	f := setupStage2RecoveryFixture(t, true)

	// Preserves historical actions alongside canonical 'recover'.
	for _, action := range []string{"would_act", "block_budget", "redispatch", "notify_only", "notify", "recover"} {
		_, err := testPool.Exec(ctx, `
			INSERT INTO issue_step_watchdog_action (id, workspace_id, issue_id, occurrence_key, action, outcome, details)
			VALUES ($1, $2, $3, $4, $5, 'recorded', '{"protocol":"idle_guard_recovery_v1"}'::jsonb)
		`, uuid.NewString(), testWorkspaceID, f.issueID, "created:"+f.issueID, action)
		if err != nil {
			t.Fatalf("insert action %q failed: %v", action, err)
		}
	}

	// Unique index (issue_id, occurrence_key, action) rejects duplicate 'recover' insert.
	_, dupErr := testHandler.Queries.ClaimStepWatchdogRecovery(ctx, db.ClaimStepWatchdogRecoveryParams{
		ID:            parseUUID(uuid.NewString()),
		WorkspaceID:   parseUUID(testWorkspaceID),
		IssueID:       parseUUID(f.issueID),
		OccurrenceKey: "created:" + f.issueID,
		Outcome:       recoveryOutcomeClaimed,
		Details:       []byte(`{"protocol":"idle_guard_recovery_v1"}`),
	})
	if !errors.Is(dupErr, pgx.ErrNoRows) {
		t.Fatalf("ClaimStepWatchdogRecovery on conflict = %v, want pgx.ErrNoRows", dupErr)
	}

	// Down migration 99zzzz23 must remain non-destructive.
	downSQL, err := os.ReadFile("../../migrations/99zzzz23_issue_step_watchdog_action_recover.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToUpper(string(downSQL)), "DELETE ") || strings.Contains(strings.ToUpper(string(downSQL)), "DROP ") {
		t.Fatalf("down migration must be non-destructive, got:\n%s", string(downSQL))
	}

	// Cause mapping distinguishes recovery and hold transitions.
	if got := edgeMoveCause(edgeSourceIdleGuardRecovery); got != "idle_guard_recovery" {
		t.Fatalf("edgeMoveCause(recovery) = %q, want idle_guard_recovery", got)
	}
	if got := edgeMoveCause(edgeSourceIdleGuardRecoveryHold); got != "idle_guard_recovery_hold" {
		t.Fatalf("edgeMoveCause(hold) = %q, want idle_guard_recovery_hold", got)
	}
}

func TestStage2_CanonicalClaimOccurrenceIdentityAndNonRearm(t *testing.T) {
	ctx := context.Background()
	f := setupStage2RecoveryFixture(t, true)
	f.addPR(t, "open", "sha-open-1", "SUCCESS", 81001)

	// 1. Initial occurrence with no status_changed uses created:<issue-id>.
	res, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: f.authorID},
		Reason:    "stale-no-continuation",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("executeStepWatchdogRecovery: %v", err)
	}
	if res.Outcome != recoveryOutcomeMonitoringTask || !res.IntentID.Valid || !res.TaskID.Valid || !res.CommentID.Valid {
		t.Fatalf("result = %+v, want monitoring_task with intent, task, and claim comment", res)
	}
	rows := f.recoverRows(t)
	if len(rows) != 1 || rows[0].OccurrenceKey != "created:"+f.issueID || rows[0].Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("recover rows = %+v, want 1 row keyed created:%s", rows, f.issueID)
	}
	det := decodeRecoveryDetails(t, rows[0].Details)
	if det.Protocol != idleGuardRecoveryProtocol || det.IntentID == "" || det.TaskID == "" || det.ClaimCommentID == "" || det.SourceTerminalTaskID == "" {
		t.Fatalf("incomplete details: %+v", det)
	}
	if len(det.HeadVector) != 1 || det.HeadVector[0].HeadSHA != "sha-open-1" {
		t.Fatalf("head_vector = %+v, want 1 entry with sha-open-1", det.HeadVector)
	}
	if len(det.AuthorUnion) == 0 {
		t.Fatal("author_union must record issue authors")
	}

	// Complete the recovered task so the issue is idle again on the SAME occurrence.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '15 minutes' WHERE id = $1`, util.UUIDToString(res.TaskID))

	// Same-status comments, mode toggles (on -> off -> on), and no-op status changes MUST NOT re-arm!
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'member', $3, 'status_changed', '{"from":"in_progress","to":"in_progress","trigger":{"v":1,"cause":{"kind":"ui_or_api","by":{"type":"member"}}}}'::jsonb)`,
		testWorkspaceID, f.issueID, testUserID)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'system', NULL, 'status_changed', '{"from":"todo","to":"in_progress","trigger":{"v":1,"cause":{"kind":"idle_guard_recovery","by":{"type":"system"}}}}'::jsonb)`,
		testWorkspaceID, f.issueID)
	f.ageSignals(t, 15*time.Minute)

	// Re-running on same occurrence settles to consumed hold with zero second task.
	res2, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: f.authorID},
		Reason:    "stale-no-continuation",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if res2.Outcome != recoveryOutcomeHeld || res2.Reason != recoveryReasonFencedConsumedOccurrence {
		t.Fatalf("second run = %+v, want held (%s)", res2, recoveryReasonFencedConsumedOccurrence)
	}
	if n := taskCount(t, f.issueID); n != 3 { // initial seed task + 1 recovery task + 1 blocked handler task (CHE-12102)
		t.Fatalf("taskCount = %d, want 3 (zero second recovery task)", n)
	}

	// The hold started the blocked handler (CHE-12102); it finishes before the
	// issue moves on, so no live run shields the next occurrence.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '15 minutes' WHERE issue_id = $1 AND status IN ('queued','dispatched','running')`, f.issueID)

	// Now advance with a new ordinary status_changed + NEW PR head -> qualifies once with predecessor_occurrence linked!
	ordID := f.addOrdinaryStatusChange(t, "blocked", "agent_review", "ui_or_api")
	dbfx.Exec(t, `UPDATE github_pull_request SET head_sha = 'sha-open-2', snapshot_head_sha = 'sha-open-2' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID)
	f.ageSignals(t, 15*time.Minute)

	res3, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: f.reviewer},
		Reason:    "reviewer-replacement",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("new occurrence + new head failed: %v", err)
	}
	if res3.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("res3 = %+v, want monitoring_task on new head", res3)
	}
	rows = f.recoverRows(t)
	if len(rows) != 2 || rows[1].OccurrenceKey != ordID {
		t.Fatalf("recover rows = %+v, want 2 rows with second key %s", rows, ordID)
	}
	det2 := decodeRecoveryDetails(t, rows[1].Details)
	if det2.PredecessorOccurrence != "created:"+f.issueID {
		t.Fatalf("predecessor_occurrence = %q, want created:%s", det2.PredecessorOccurrence, f.issueID)
	}
}

func TestStage2_HeadVectorFenceAndEmptyVectorSemantics(t *testing.T) {
	ctx := context.Background()

	// Part A: CHE-11545 unchanged-head fence across new ordinary status transition.
	f := setupStage2RecoveryFixture(t, true)
	f.addPR(t, "draft", "sha-red-1", "FAILURE", 81002)

	res1, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: f.authorID},
		Reason:    "red-checks",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || res1.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("first run = (%+v, %v), want monitoring_task", res1, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '15 minutes' WHERE id = $1`, util.UUIDToString(res1.TaskID))

	// New ordinary status_changed to agent_review, same PR head sha-red-1.
	ordID := f.addOrdinaryStatusChange(t, "in_progress", "agent_review", "ui_or_api")
	f.ageSignals(t, 15*time.Minute)

	res2, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: f.authorID},
		Reason:    "red-checks",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("unchanged-head refusal returned error: %v", err)
	}
	if res2.Outcome != recoveryOutcomeHeld || res2.Reason != recoveryReasonFencedUnchangedHead || res2.IntentID.Valid || res2.TaskID.Valid {
		t.Fatalf("unchanged-head outcome = %+v, want taskless held with reason %s", res2, recoveryReasonFencedUnchangedHead)
	}
	if got := f.reload(t).Status; got != "blocked" {
		t.Fatalf("status = %q, want blocked", got)
	}
	rows := f.recoverRows(t)
	if len(rows) != 2 || rows[1].OccurrenceKey != ordID || rows[1].Outcome != recoveryOutcomeHeld {
		t.Fatalf("recover rows = %+v, want current occurrence %s in held outcome", rows, ordID)
	}
	det := decodeRecoveryDetails(t, rows[1].Details)
	if det.Protocol != idleGuardRecoveryProtocol || det.IntentID != "" || det.TaskID != "" || det.TerminalCommentID == "" || det.Reason != recoveryReasonFencedUnchangedHead {
		t.Fatalf("unchanged-head receipt details = %+v", det)
	}
	if n := taskCount(t, f.issueID); n != 3 { // seed + 1 recovery + 1 blocked handler task from the hold (CHE-12102)
		t.Fatalf("taskCount = %d, want 3 (no second recovery or second blocked handler task)", n)
	}

	// Part B: Empty head_vector (no open/draft PRs, only merged/closed PRs) NEVER acts as a global head fence.
	fNoPR := setupStage2RecoveryFixture(t, true)
	fNoPR.addPR(t, "merged", "sha-merged-1", "SUCCESS", 81003)

	rA, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fNoPR.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fNoPR.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || rA.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("no-PR first run = (%+v, %v), want monitoring_task", rA, err)
	}
	detA := decodeRecoveryDetails(t, fNoPR.recoverRows(t)[0].Details)
	if detA.HeadVector == nil || len(detA.HeadVector) != 0 {
		t.Fatalf("no-PR head_vector = %+v, want empty slice []", detA.HeadVector)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '15 minutes' WHERE id = $1`, util.UUIDToString(rA.TaskID))

	// A genuine independent ordinary status transition on a no-PR issue qualifies once again!
	fNoPR.addOrdinaryStatusChange(t, "in_progress", "agent_review", "ui_or_api")
	fNoPR.ageSignals(t, 15*time.Minute)
	rB, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fNoPR.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: fNoPR.reviewer},
		Reason:    "stale",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || rB.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("no-PR new ordinary occurrence = (%+v, %v), want monitoring_task (empty vector must not globally fence)", rB, err)
	}
}

func TestStage2_HistoricalSuppressionAndUniqueConflictAdoption(t *testing.T) {
	ctx := context.Background()

	// Part A: historical 'would_act' NEVER suppresses recovery or replays notices.
	fShadow := setupStage2RecoveryFixture(t, true)
	dbfx.Insert(t, "issue_step_watchdog_action", testutil.Cols{
		"id":             uuid.NewString(),
		"workspace_id":   testWorkspaceID,
		"issue_id":       fShadow.issueID,
		"occurrence_key": "created:" + fShadow.issueID,
		"action":         "would_act",
		"outcome":        "shadow",
	})
	resShadow, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fShadow.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fShadow.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || resShadow.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("would_act falsely suppressed recovery: res=%+v err=%v", resShadow, err)
	}

	// Part B: historical 'redispatch' suppresses dispatch and acquires current terminal-only 'recover' receipt without modifying historical row.
	fHist := setupStage2RecoveryFixture(t, true)
	histID := uuid.NewString()
	dbfx.Insert(t, "issue_step_watchdog_action", testutil.Cols{
		"id":             histID,
		"workspace_id":   testWorkspaceID,
		"issue_id":       fHist.issueID,
		"occurrence_key": "created:" + fHist.issueID,
		"action":         "redispatch",
		"outcome":        "dispatched",
	})
	resHist, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fHist.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fHist.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || resHist.Outcome != recoveryOutcomeHeld || resHist.Reason != recoveryReasonFencedConsumedOccurrence {
		t.Fatalf("historical suppression res = (%+v, %v), want held (%s)", resHist, err, recoveryReasonFencedConsumedOccurrence)
	}
	var histAction, histOutcome string
	dbfx.QueryRow(t, `SELECT action, outcome FROM issue_step_watchdog_action WHERE id = $1`, histID).Scan(&histAction, &histOutcome)
	if histAction != "redispatch" || histOutcome != "dispatched" {
		t.Fatalf("historical row mutated: (%s, %s)", histAction, histOutcome)
	}

	// Part C: Unique conflict with an already-held row retains original comment, owner, specific reason, and non-sliding deadline!
	firstDeadline := time.Now().Add(5 * time.Minute).UTC()
	_, err = testHandler.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:               parseUUID(fHist.issueID),
		WorkspaceID:           parseUUID(testWorkspaceID),
		Reason:                recoveryReasonMissingAuthor,
		PreferredOwner:        &recoveryTarget{Type: "agent", ID: fHist.authorID},
		IdleSince:             time.Now().Add(-15 * time.Minute),
		EligibilityDeadlineAt: firstDeadline,
	})
	if err != nil {
		t.Fatalf("repeat hold failed: %v", err)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system'`, fHist.issueID); n != 1 {
		t.Fatalf("system comment count = %d, want 1 (no duplicate terminal comment)", n)
	}
	rowsHist := fHist.recoverRows(t)
	detHist := decodeRecoveryDetails(t, rowsHist[0].Details)
	if detHist.Reason != recoveryReasonFencedConsumedOccurrence {
		t.Fatalf("existing held reason overwritten: %q", detHist.Reason)
	}

	// Part D: Unique conflict with a live pending intent / active task adopts the winner.
	fLive := setupStage2RecoveryFixture(t, true)
	liveIntent := dbfx.Insert(t, "issue_handoff_dispatch", testutil.Cols{
		"id":            uuid.NewString(),
		"workspace_id":  testWorkspaceID,
		"issue_id":      fLive.issueID,
		"target_type":   "agent",
		"target_id":     fLive.authorID,
		"actor_type":    "system",
		"handoff_write": recoveryHandoffWrite,
	})
	liveDetails, _ := json.Marshal(recoveryLedgerDetails{
		Protocol:           idleGuardRecoveryProtocol,
		State:              recoveryOutcomeClaimed,
		OccurrenceKey:      "created:" + fLive.issueID,
		OriginalOccurrence: "created:" + fLive.issueID,
		SourceOccurrence:   "created:" + fLive.issueID,
		CurrentOccurrence:  "created:" + fLive.issueID,
		Provenance:         "issue_created",
		HeadVector:         []recoveryHeadEntry{},
		IntentID:           liveIntent,
		NewTarget:          &recoveryTarget{Type: "agent", ID: fLive.authorID},
		Owner:              &recoveryTarget{Type: "agent", ID: fLive.authorID},
	})
	dbfx.Insert(t, "issue_step_watchdog_action", testutil.Cols{
		"id":             uuid.NewString(),
		"workspace_id":   testWorkspaceID,
		"issue_id":       fLive.issueID,
		"occurrence_key": "created:" + fLive.issueID,
		"action":         "recover",
		"outcome":        recoveryOutcomeClaimed,
		"details":        string(liveDetails),
	})
	resAdopt, err := testHandler.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:        parseUUID(fLive.issueID),
		WorkspaceID:    parseUUID(testWorkspaceID),
		Reason:         recoveryReasonFencedConsumedOccurrence,
		PreferredOwner: &recoveryTarget{Type: "agent", ID: fLive.authorID},
		IdleSince:      time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("adopt live winner failed: %v", err)
	}
	if resAdopt.Outcome != recoveryOutcomeClaimed || util.UUIDToString(resAdopt.IntentID) != liveIntent {
		t.Fatalf("adopt result = %+v, want claimed with adopted live intent %s", resAdopt, liveIntent)
	}
	if got := fLive.reload(t).Status; got != "in_progress" {
		t.Fatalf("status = %q, live winner adoption must not block issue", got)
	}
}

func TestStage2_ConcurrencyCrashRollbackAndProtectedRaces(t *testing.T) {
	ctx := context.Background()

	// 1. Parallel recovery workers -> at most 1 claim, 1 intent, 1 task, 0 deadlocks.
	fConc := setupStage2RecoveryFixture(t, true)
	var wg sync.WaitGroup
	results := make([]recoveryResult, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fConc.reload(t), recoveryDispatchPlan{
				ToStatus:  "in_progress",
				Target:    recoveryTarget{Type: "agent", ID: fConc.authorID},
				Reason:    "concurrent-tick",
				IdleSince: time.Now().Add(-15 * time.Minute),
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d err = %v", i, err)
		}
	}
	if n := len(fConc.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows = %d, want 1", n)
	}
	if n := len(handoffIntents(t, fConc.issueID)); n != 1 {
		t.Fatalf("handoff intents = %d, want 1", n)
	}
	if n := taskCount(t, fConc.issueID); n != 2 { // seed completed task + 1 recovery task
		t.Fatalf("taskCount = %d, want 2", n)
	}

	// 2. Crash before commit rolls back everything (claim, status, comment, intent, compatibility projection).
	fCrash := setupStage2RecoveryFixture(t, true)
	_, errCrash := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fCrash.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: fCrash.reviewer},
		Reason:    "crash-test",
		IdleSince: time.Now().Add(-15 * time.Minute),
		AfterWriteHook: func(context.Context, *db.Queries, db.Issue) error {
			return errors.New("injected pre-commit crash")
		},
	})
	if errCrash == nil {
		t.Fatal("expected injected crash error")
	}
	if got := fCrash.reload(t).Status; got != "in_progress" {
		t.Fatalf("status after pre-commit crash = %q, want in_progress", got)
	}
	if len(fCrash.recoverRows(t)) != 0 || len(handoffIntents(t, fCrash.issueID)) != 0 || dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fCrash.issueID) != 0 || dbfx.Count(t, `SELECT count(*) FROM issue_idle_guard WHERE issue_id = $1`, fCrash.issueID) != 0 {
		t.Fatal("pre-commit crash leaked partial recovery state")
	}

	// 3. Forced interleaving with normal EnqueueIssueRunInTx: ErrDuplicatePendingTask adoption vs budget refusal hold.
	fDup := setupStage2RecoveryFixture(t, true)
	issueSnap := fDup.reload(t)
	var (
		racedRes recoveryResult
		racedErr error
	)
	raceUntilBlocked(t, func(tx pgx.Tx) {
		q := testHandler.Queries.WithTx(tx)
		if _, err := q.LockIssueRunBudget(ctx, issueSnap.ID); err != nil {
			t.Fatal(err)
		}
		locked, err := q.GetIssue(ctx, issueSnap.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := testHandler.TaskService.TxScoped(q).EnqueueIssueRunInTx(ctx, q, locked, pgtype.UUID{}, pgtype.UUID{}, nil); err != nil {
			t.Fatal(err)
		}
	}, func() {
		racedRes, racedErr = testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, issueSnap, recoveryDispatchPlan{
			ToStatus:  "in_progress",
			Target:    recoveryTarget{Type: "agent", ID: fDup.authorID},
			Reason:    "forced-interleaving",
			IdleSince: time.Now().Add(-15 * time.Minute),
		})
	})
	if racedErr != nil {
		t.Fatalf("forced interleaving err = %v", racedErr)
	}
	if racedRes.Outcome != "" || len(fDup.recoverRows(t)) != 0 || taskCount(t, fDup.issueID) != 2 {
		t.Fatalf("forced interleaving mutated state: res=%+v recoverRows=%d tasks=%d", racedRes, len(fDup.recoverRows(t)), taskCount(t, fDup.issueID))
	}
	// Direct duplicate-pending-run between commit and dispatchHandoffIntent -> adoption:
	fAdoptDup := setupStage2RecoveryFixture(t, true)
	testHandler.handoffDispatchHook = func(point string) error {
		if point == "before_dispatch" {
			return errors.New("pause before dispatch")
		}
		return nil
	}
	_, errPaused := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fAdoptDup.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fAdoptDup.authorID},
		Reason:    "dup-adopt",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	testHandler.handoffDispatchHook = nil
	if errPaused == nil {
		t.Fatal("expected pause error before dispatch")
	}
	// Sibling assignment-level queued task lands before sweep retries dispatchHandoffIntent.
	siblingTask := dbfx.Task(t, fAdoptDup.authorID, testutil.Cols{"issue_id": fAdoptDup.issueID, "status": "queued", "runtime_id": fAdoptDup.runtimeID, "workflow_step": "in_progress"})
	intentRow := wantOneIntent(t, fAdoptDup.issueID)
	settled, err := testHandler.dispatchHandoffIntent(ctx, parseUUID(intentRow.ID))
	if err != nil || settled.State != handoffDispatched || util.UUIDToString(settled.TaskID) != siblingTask {
		t.Fatalf("settled = (%+v, %v), want dispatched adopting sibling task %s", settled, err, siblingTask)
	}

	// 4. Admission refusal (archived/paused target at delivery) settles atomically to taskless hold.
	fRefuse := setupStage2RecoveryFixture(t, true)
	fRefuse.addOrdinaryStatusChange(t, "todo", "agent_review", "ui_or_api")
	dbfx.Exec(t, `UPDATE issue SET assignee_id = $1 WHERE id = $2`, fRefuse.reviewer, fRefuse.issueID)
	fRefuse.ageSignals(t, 15*time.Minute)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, fRefuse.reviewer)
	resRefuse, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fRefuse.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: fRefuse.reviewer},
		Reason:    "reviewer-paused-at-delivery",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("paused target refusal failed: %v", err)
	}
	if resRefuse.Outcome != recoveryOutcomeHeld || fRefuse.reload(t).Status != "blocked" {
		t.Fatalf("refusal = (%+v, status=%s), want held in blocked", resRefuse, fRefuse.reload(t).Status)
	}

	// 5. Protected-fact race (PENDING checks, stop metadata, mode off) ALWAYS wins under lock.
	for name, inject := range map[string]func(stage2RecoveryFixture){
		"pending checks": func(fx stage2RecoveryFixture) {
			fx.addPR(t, "open", "sha-pending-race", "PENDING", 81091)
		},
		"delivery stop": func(fx stage2RecoveryFixture) {
			dbfx.Exec(t, `UPDATE issue SET metadata = metadata || '{"delivery_stop":"stopped"}'::jsonb, revision = revision + 1 WHERE id = $1`, fx.issueID)
		},
		"mode off": func(fx stage2RecoveryFixture) {
			dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,mode}', '"off"') WHERE id = $1`, testWorkspaceID)
		},
	} {
		t.Run("protected_race/"+name, func(t *testing.T) {
			fx := setupStage2RecoveryFixture(t, true)
			snap := fx.reload(t)
			recoveryBeforeMoveHook = func() {
				inject(fx)
			}
			t.Cleanup(func() { recoveryBeforeMoveHook = func() {} })
			resRace, errRace := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, snap, recoveryDispatchPlan{
				ToStatus:  "in_progress",
				Target:    recoveryTarget{Type: "agent", ID: fx.authorID},
				Reason:    "race",
				IdleSince: time.Now().Add(-15 * time.Minute),
			})
			recoveryBeforeMoveHook = func() {}
			if errRace != nil && !errors.Is(errRace, errRecoveryProtectedSkip) && !isStaleMove(errRace) {
				t.Fatalf("protected race %s unexpected err: %v", name, errRace)
			}
			if resRace.Outcome != "" || len(fx.recoverRows(t)) != 0 || fx.reload(t).Status != "in_progress" {
				t.Fatalf("protected race %s mutated state: res=%+v rows=%d status=%s", name, resRace, len(fx.recoverRows(t)), fx.reload(t).Status)
			}
		})
	}
}

func TestStage2_HoldExitForbiddenVsPermittedAndRollbackParity(t *testing.T) {
	ctx := context.Background()

	// 1. Permitted hold on workflow WITH blocked handler configured starts the blocked handler exactly once (CHE-12102).
	addWorkflowStatuses(t)
	setWatchdogMode(t, "on")
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,after_minutes}', '5') WHERE id = $1`, testWorkspaceID)
	authorID := createHandlerTestAgent(t, "s2-perm-author-"+uuid.NewString()[:8], []byte("[]"))
	blockedAgent := createHandlerTestAgent(t, "s2-blocked-handler-"+uuid.NewString()[:8], []byte("[]"))
	wfPerm := createTestWorkflowSteps(t, "S2-PermHold-"+workflowTestSuffix(), []map[string]any{
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": blockedAgent}},
		{"status_key": "done"},
	})
	projPerm := createWorkflowTestProject(t, "S2 Perm Hold")
	setProjectWorkflow(t, projPerm, map[string]any{"workflow_id": wfPerm.ID})
	issPerm := dbfx.Issue(t, "fix(watchdog): perm hold", testutil.Cols{"status": "in_progress", "project_id": projPerm, "assignee_type": "agent", "assignee_id": authorID, "created_at": time.Now().Add(-30 * time.Minute)})
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issPerm)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_step_watchdog_action WHERE issue_id = $1`, issPerm)
	})

	holdPerm, err := testHandler.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:        parseUUID(issPerm),
		WorkspaceID:    parseUUID(testWorkspaceID),
		Reason:         recoveryReasonMissingAuthor,
		PreferredOwner: &recoveryTarget{Type: "agent", ID: authorID},
		IdleSince:      time.Now().Add(-15 * time.Minute),
	})
	if err != nil || holdPerm.Outcome != recoveryOutcomeHeld {
		t.Fatalf("permitted hold = (%+v, %v)", holdPerm, err)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issPerm, blockedAgent); got != 1 {
		t.Fatalf("blocked handler started %d tasks, want exactly 1 (CHE-12102)", got)
	}
	var sysCommentContent string
	dbfx.QueryRow(t, `SELECT content FROM comment WHERE id = $1`, util.UUIDToString(holdPerm.CommentID)).Scan(&sysCommentContent)
	if strings.Contains(sysCommentContent, "mention://agent") {
		t.Fatalf("terminal explanation must not contain mention://agent: %q", sysCommentContent)
	}

	// 2. Forbidden hold exit (workflow without blocked) retains current status with durable receipt + comment + old-reader projection!
	fForbid := setupStage2RecoveryFixture(t, false)
	holdForbid, err := testHandler.settleRecoveryTasklessHold(ctx, recoveryHoldRequest{
		IssueID:        parseUUID(fForbid.issueID),
		WorkspaceID:    parseUUID(testWorkspaceID),
		Reason:         recoveryReasonFencedUnchangedHead,
		PreferredOwner: &recoveryTarget{Type: "agent", ID: fForbid.authorID},
		IdleSince:      time.Now().Add(-15 * time.Minute),
	})
	if err != nil || holdForbid.Outcome != recoveryOutcomeHeld || holdForbid.Status != "in_progress" {
		t.Fatalf("forbidden hold = (%+v, %v), want held in status in_progress", holdForbid, err)
	}
	if fForbid.reload(t).Status != "in_progress" {
		t.Fatalf("status = %q, forbidden exit must preserve status", fForbid.reload(t).Status)
	}

	// 2b. Claim path (monitoring_task with nonempty head) -> completed task + aged idle -> writes legacy rollback projection!
	fClaimRoll := setupStage2RecoveryFixture(t, true)
	fClaimRoll.addPR(t, "open", "sha-claim-rollback", "SUCCESS", 81099)
	resClaimRoll, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fClaimRoll.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fClaimRoll.authorID},
		Reason:    "claim-rollback-parity",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || resClaimRoll.Outcome != recoveryOutcomeMonitoringTask || !resClaimRoll.TaskID.Valid {
		t.Fatalf("claim-rollback recovery = (%+v, %v), want monitoring_task with valid task", resClaimRoll, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '15 minutes' WHERE id = $1`, util.UUIDToString(resClaimRoll.TaskID))
	fClaimRoll.ageSignals(t, 15*time.Minute)

	// 3. Old-reader & external-reader rollback parity checks:
	// Mode toggled to 'off' + legacy idle_started_guard = 'act': legacy scanner & episode sweeper & external signal MUST leave all three issues alone!
	setWatchdogMode(t, "off")
	idleGuardSetting(t, `{"mode":"act","after_hours":1}`)
	for _, checkID := range []string{issPerm, fForbid.issueID, fClaimRoll.issueID} {
		var state, toStatus string
		var alertValid, movedValid bool
		var notifiedTo string
		dbfx.QueryRow(t, `
			SELECT g.state, g.to_status, g.alert_id IS NOT NULL, g.moved_at IS NOT NULL, COALESCE(i.metadata->>'idle_guard_notified_to', '')
			FROM issue i JOIN issue_idle_guard g ON g.issue_id = i.id WHERE i.id = $1
		`, checkID).Scan(&state, &toStatus, &alertValid, &movedValid, &notifiedTo)
		var expectedStatus string
		dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, checkID).Scan(&expectedStatus)
		if state != "resumed" || !movedValid || alertValid || toStatus != expectedStatus || notifiedTo != expectedStatus {
			t.Fatalf("issue %s rollback projection = (state=%q, to=%q, alert=%v, moved=%v, notified_to=%q), want (resumed, %q, false, true, %q)",
				checkID, state, toStatus, alertValid, movedValid, notifiedTo, expectedStatus, expectedStatus)
		}
	}

	legacyCandidates, err := testHandler.Queries.ListIdleStartedGuardIssues(ctx, db.ListIdleStartedGuardIssuesParams{
		WorkspaceID: parseUUID(testWorkspaceID), Statuses: idleGuardDefaultStatuses, AfterSeconds: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range legacyCandidates {
		if id := util.UUIDToString(c.ID); id == issPerm || id == fForbid.issueID || id == fClaimRoll.issueID {
			t.Fatalf("pinned ListIdleStartedGuardIssues leaked settled issue %s", id)
		}
	}
	episodes, err := testHandler.Queries.ListIdleStartedGuardEpisodes(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range episodes {
		if id := util.UUIDToString(ep.ID); id == issPerm || id == fForbid.issueID || id == fClaimRoll.issueID {
			t.Fatalf("pinned ListIdleStartedGuardEpisodes selected settled recovery issue %s", id)
		}
	}
	commentsBefore := map[string]int{
		fForbid.issueID:    dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fForbid.issueID),
		fClaimRoll.issueID: dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fClaimRoll.issueID),
	}
	_ = testHandler.SweepIdleStartedIssues(ctx)
	for _, checkID := range []string{fForbid.issueID, fClaimRoll.issueID} {
		if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, checkID); got != commentsBefore[checkID] {
			t.Fatalf("SweepIdleStartedIssues in mode=off/act added comments to %s (%d -> %d)", checkID, commentsBefore[checkID], got)
		}
		if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND is_leader_task`, checkID); got != 0 {
			t.Fatalf("SweepIdleStartedIssues minted leader alert tasks on %s (%d)", checkID, got)
		}
	}

	// 4. Existing legacy settled hold ('notified') MUST NOT be overwritten by compatibility projection.
	fLegacyHold := setupStage2RecoveryFixture(t, true)
	dbfx.Exec(t, `UPDATE issue SET status = 'blocked' WHERE id = $1`, fLegacyHold.issueID)
	legacyAlertID := dbfx.Task(t, fLegacyHold.authorID, testutil.Cols{"issue_id": fLegacyHold.issueID, "status": "completed", "runtime_id": fLegacyHold.runtimeID})
	dbfx.Exec(t, `
		INSERT INTO issue_idle_guard (issue_id, workspace_id, state, kind, from_status, to_status, moved_at, alert_id)
		VALUES ($1, $2, 'notified', 'no_continuation', 'in_progress', 'blocked', now(), $3)
	`, fLegacyHold.issueID, testWorkspaceID, legacyAlertID)
	if err := writeRecoveryIdleGuardProjection(ctx, testHandler.Queries, fLegacyHold.reload(t), "in_progress", time.Now(), pgtype.UUID{}, pgtype.UUID{}); err != nil {
		t.Fatalf("writeRecoveryIdleGuardProjection failed: %v", err)
	}
	var legState string
	var legAlertValid bool
	dbfx.QueryRow(t, `SELECT state, alert_id IS NOT NULL FROM issue_idle_guard WHERE issue_id = $1`, fLegacyHold.issueID).Scan(&legState, &legAlertValid)
	if legState != "notified" || !legAlertValid {
		t.Fatalf("legacy settled notified hold overwritten: state=%q alertValid=%v", legState, legAlertValid)
	}
}

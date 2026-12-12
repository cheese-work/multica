package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func seedPendingRecoveryClaim(t *testing.T, f stage2RecoveryFixture, intentAge time.Duration, headSHA string) (recoveryID, intentID string) {
	t.Helper()
	ctx := context.Background()
	if headSHA != "" {
		f.addPR(t, "open", headSHA, "SUCCESS", int(time.Now().UnixNano()%900000)+100000)
	}
	testHandler.handoffDispatchHook = func(point string) error {
		if point == "before_dispatch" {
			return errors.New("injected transport pause")
		}
		return nil
	}
	res, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: f.authorID},
		Reason:    "stale-no-continuation",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	testHandler.handoffDispatchHook = nil
	if err == nil {
		t.Fatalf("expected paused dispatch error, got res=%+v", res)
	}
	intent := wantOneIntent(t, f.issueID)
	rows := f.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1", len(rows))
	}
	if intentAge > 0 {
		secs := intentAge.Seconds()
		dbfx.Exec(t, `UPDATE issue_handoff_dispatch SET created_at = now() - make_interval(secs => $1), next_attempt_at = now() - make_interval(secs => $1) WHERE id = $2`, secs, intent.ID)
		dbfx.Exec(t, `UPDATE issue_step_watchdog_action SET created_at = now() - make_interval(secs => $1) WHERE id = $2`, secs, util.UUIDToString(rows[0].ID))
	}
	return util.UUIDToString(rows[0].ID), intent.ID
}

func TestStage3_PendingIntentDeadlineStopModeOffAndAdmissionRefusal(t *testing.T) {
	ctx := context.Background()

	// 1. Expired pending recovery intent (past 2m transport deadline) with transient failure
	//    or unusable agent MUST settle to taskless held without sliding deadline or 5 retries.
	fExp := setupStage2RecoveryFixture(t, true)
	recExp, intentExp := seedPendingRecoveryClaim(t, fExp, 3*time.Minute, "")
	testHandler.handoffDispatchHook = func(point string) error {
		return errors.New("persistent dispatch failure")
	}
	t.Cleanup(func() { testHandler.handoffDispatchHook = nil })

	sweepHandoffs()
	testHandler.handoffDispatchHook = nil

	var intentState, skipReason string
	dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE id = $1`, intentExp).Scan(&intentState, &skipReason)
	if intentState == "pending" {
		t.Fatalf("expired recovery intent stayed pending (skip_reason=%q), want settled", skipReason)
	}
	rowExp, err := testHandler.Queries.GetStepWatchdogRecoveryByIntentID(ctx, db.GetStepWatchdogRecoveryByIntentIDParams{
		IssueID:  parseUUID(fExp.issueID),
		IntentID: intentExp,
	})
	if err != nil {
		t.Fatalf("GetStepWatchdogRecoveryByIntentID(%s): %v", recExp, err)
	}
	if rowExp.Outcome != recoveryOutcomeHeld {
		t.Fatalf("expired recovery outcome = %q, want held", rowExp.Outcome)
	}
	if got := fExp.reload(t).Status; got != "blocked" {
		t.Fatalf("expired recovery status = %q, want blocked", got)
	}
	if n := taskCount(t, fExp.issueID); n != 1 { // only initial seed task
		t.Fatalf("taskCount = %d, want 1 (zero new recovery task)", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system'`, fExp.issueID); n != 2 { // 1 claim + 1 terminal hold
		t.Fatalf("system comments = %d, want 2 (1 claim + 1 terminal hold)", n)
	}

	// 2. Stop arriving between claim and delivery cancels intent with ZERO comment move or task.
	fStop := setupStage2RecoveryFixture(t, true)
	_, intentStop := seedPendingRecoveryClaim(t, fStop, 45*time.Second, "")
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || '{"delivery_stop":"stopped"}'::jsonb, revision = revision + 1 WHERE id = $1`, fStop.issueID)
	commentsBeforeStop := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fStop.issueID)

	sweepHandoffs()

	dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE id = $1`, intentStop).Scan(&intentState, &skipReason)
	if intentState != "skipped" {
		t.Fatalf("stopped intent state = %q (%q), want skipped", intentState, skipReason)
	}
	if got := fStop.reload(t).Status; got != "in_progress" {
		t.Fatalf("stopped issue moved to %q, want in_progress untouched", got)
	}
	if n := taskCount(t, fStop.issueID); n != 1 {
		t.Fatalf("stopped issue taskCount = %d, want 1", n)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fStop.issueID); got != commentsBeforeStop {
		t.Fatalf("stopped delivery wrote extra comment: %d -> %d", commentsBeforeStop, got)
	}

	// 3. Mode toggled off between claim and delivery loses permission (skipped, zero task, zero hold move).
	fOff := setupStage2RecoveryFixture(t, true)
	_, intentOff := seedPendingRecoveryClaim(t, fOff, 45*time.Second, "")
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,mode}', '"off"') WHERE id = $1`, testWorkspaceID)

	sweepHandoffs()

	dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE id = $1`, intentOff).Scan(&intentState, &skipReason)
	if intentState != "skipped" {
		t.Fatalf("mode-off intent state = %q (%q), want skipped", intentState, skipReason)
	}
	if got := fOff.reload(t).Status; got != "in_progress" {
		t.Fatalf("mode-off issue moved to %q, want in_progress", got)
	}
	if n := taskCount(t, fOff.issueID); n != 1 {
		t.Fatalf("mode-off taskCount = %d, want 1", n)
	}
}

func TestStage3_UnknownPRProofBoundedRefreshAndHold(t *testing.T) {
	ctx := context.Background()

	// Part A: Unknown PR snapshot (null fetched_at) gets at most 1 bounded refresh;
	// if still unknown, settles continuation-proof-unavailable hold.
	fUnknown := setupStage2RecoveryFixture(t, true)
	prID := fUnknown.addPR(t, "open", "sha-unknown-1", "SUCCESS", 83001)
	_, intentID := seedPendingRecoveryClaim(t, fUnknown, 45*time.Second, "")
	// Corrupt snapshot_fetched_at to NULL after claim so proof is unknown at delivery.
	dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = NULL WHERE id = $1`, prID)

	refreshCalls := 0
	testHandler.recoveryPRRefreshHook = func(ctx context.Context, pr db.ListEdgePullRequestsRow) error {
		refreshCalls++
		return nil // still unknown after bounded refresh
	}
	t.Cleanup(func() { testHandler.recoveryPRRefreshHook = nil })

	sweepHandoffs()

	if refreshCalls != 1 {
		t.Fatalf("bounded refresh calls = %d, want 1", refreshCalls)
	}
	rows := fUnknown.recoverRows(t)
	det := decodeRecoveryDetails(t, rows[0].Details)
	if rows[0].Outcome != recoveryOutcomeHeld || det.Reason != recoveryReasonProofUnavailable {
		t.Fatalf("unknown proof outcome=(%s, %q), want (held, %s)", rows[0].Outcome, det.Reason, recoveryReasonProofUnavailable)
	}
	var intentState string
	dbfx.QueryRow(t, `SELECT state FROM issue_handoff_dispatch WHERE id = $1`, intentID).Scan(&intentState)
	if intentState != "skipped" {
		t.Fatalf("intent state = %q, want skipped", intentState)
	}
	if n := taskCount(t, fUnknown.issueID); n != 2 { // seed + the blocked handler the hold starts (CHE-12102); no recovery task
		t.Fatalf("unknown proof minted task: %d", n)
	}

	// Part B: If bounded refresh brings back fresh PENDING checks, protect without holding or dispatching!
	fPending := setupStage2RecoveryFixture(t, true)
	prPend := fPending.addPR(t, "open", "sha-pend-refresh", "SUCCESS", 83002)
	seedPendingRecoveryClaim(t, fPending, 45*time.Second, "")
	dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = NULL WHERE id = $1`, prPend)

	testHandler.recoveryPRRefreshHook = func(ctx context.Context, pr db.ListEdgePullRequestsRow) error {
		dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = now(), checks_rollup_state = 'PENDING' WHERE id = $1`, prPend)
		return nil
	}

	sweepHandoffs()

	if got := fPending.reload(t).Status; got != "in_progress" {
		t.Fatalf("refreshed PENDING PR moved issue to %q, want in_progress", got)
	}
	if n := taskCount(t, fPending.issueID); n != 1 {
		t.Fatalf("refreshed PENDING PR minted task: %d", n)
	}
	_ = ctx
}

func TestStage3_AllTerminalTaskMonitoringAndSecondProseHandoff(t *testing.T) {
	ctx := context.Background()

	for _, termStatus := range []string{"completed", "failed", "cancelled"} {
		t.Run("terminal/"+termStatus, func(t *testing.T) {
			f := setupStage2RecoveryFixture(t, true)
			f.addPR(t, "open", "sha-term-"+termStatus, "SUCCESS", int(time.Now().UnixNano()%900000)+200000)
			res, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, f.reload(t), recoveryDispatchPlan{
				ToStatus:  "in_progress",
				Target:    recoveryTarget{Type: "agent", ID: f.authorID},
				Reason:    "stale-no-continuation",
				IdleSince: time.Now().Add(-30 * time.Minute),
			})
			if err != nil || res.Outcome != recoveryOutcomeMonitoringTask {
				t.Fatalf("initial recovery = (%+v, %v), want monitoring_task", res, err)
			}

			// Long-running task (started 20m ago, ended 30s ago -> initial 2m delivery window long expired,
			// but post-terminal 2m window is open!).
			recTaskID := util.UUIDToString(res.TaskID)
			dbfx.Exec(t, `
				UPDATE agent_task_queue
				SET status = $2,
				    started_at = now() - interval '20 minutes',
				    completed_at = now() - interval '30 seconds'
				WHERE id = $1
			`, recTaskID, termStatus)

			// Recovery task exits 0 and posts a SECOND prose handoff comment (source_task_id = recTaskID)
			// plus an automatic fallback output comment — neither counts as genuine continuation!
			dbfx.Comment(t, f.issueID, "Handing off to `ops-worker` in prose only", testutil.Cols{
				"author_type":    "agent",
				"author_id":      f.authorID,
				"source_task_id": recTaskID,
			})

			sweepHandoffs()

			rows := f.recoverRows(t)
			if len(rows) != 1 || rows[0].Outcome != recoveryOutcomeHeld {
				t.Fatalf("after terminal %s sweep: rows=%+v, want outcome=held", termStatus, rows)
			}
			det := decodeRecoveryDetails(t, rows[0].Details)
			if det.Reason != recoveryReasonNoContinuation || det.TerminalCommentID == "" || det.TaskID != recTaskID {
				t.Fatalf("terminal details = %+v, want reason=%s with terminal comment and task %s", det, recoveryReasonNoContinuation, recTaskID)
			}
			if det.TerminalHoldDueAt == "" || det.SettledAt == "" {
				t.Fatalf("missing terminal_hold_due_at / settled_at: %+v", det)
			}
			if got := f.reload(t).Status; got != "blocked" {
				t.Fatalf("status after terminal hold = %q, want blocked", got)
			}
			if n := taskCount(t, f.issueID); n != 3 { // initial seed task + 1 recovery task + 1 blocked handler task (CHE-12102), ZERO second of either
				t.Fatalf("taskCount = %d, want 3", n)
			}

			// Second sweep must be a complete no-op (no duplicate terminal comments!).
			commentsBefore := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, f.issueID)
			sweepHandoffs()
			if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, f.issueID); got != commentsBefore {
				t.Fatalf("repeat sweep added comment: %d -> %d", commentsBefore, got)
			}
		})
	}

	// Missing terminal timestamp on a completed task -> explicit continuation-proof-unavailable hold within 2m.
	fNoTime := setupStage2RecoveryFixture(t, true)
	resNoTime, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fNoTime.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fNoTime.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resNoTime.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup missing time = (%+v, %v)", resNoTime, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = NULL WHERE id = $1`, util.UUIDToString(resNoTime.TaskID))

	sweepHandoffs()

	rowsNoTime := fNoTime.recoverRows(t)
	detNoTime := decodeRecoveryDetails(t, rowsNoTime[0].Details)
	if rowsNoTime[0].Outcome != recoveryOutcomeHeld || detNoTime.Reason != recoveryReasonProofUnavailable {
		t.Fatalf("missing terminal time = (%s, %q), want (held, %s)", rowsNoTime[0].Outcome, detNoTime.Reason, recoveryReasonProofUnavailable)
	}

	// Nonterminal / deferred task remains protected!
	fDef := setupStage2RecoveryFixture(t, true)
	resDef, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fDef.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fDef.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resDef.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup deferred = (%+v, %v)", resDef, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'deferred' WHERE id = $1`, util.UUIDToString(resDef.TaskID))

	sweepHandoffs()

	if rowsDef := fDef.recoverRows(t); rowsDef[0].Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("deferred task outcome = %q, want monitoring_task (protected)", rowsDef[0].Outcome)
	}
}

func TestStage3_GenuineProgressWaitAnchorsAndOrdinarySupersession(t *testing.T) {
	ctx := context.Background()

	// 1. Genuine ordinary progress after recovery task completes protects the monitor
	//    until ordinary_progress + after_minutes, without minting a second claim/task;
	//    after threshold passes, settles the SAME monitoring row once!
	fProg := setupStage2RecoveryFixture(t, true)
	resProg, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fProg.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fProg.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resProg.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup prog = (%+v, %v)", resProg, err)
	}
	recTaskProg := util.UUIDToString(resProg.TaskID)
	dbfx.Exec(t, `UPDATE issue_step_watchdog_action SET created_at = now() - interval '11 minutes' WHERE id = $1`, util.UUIDToString(resProg.RecoveryID))
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '11 minutes', status = 'completed', started_at = now() - interval '10 minutes', completed_at = now() - interval '3 minutes' WHERE id = $1`, recTaskProg)

	// Genuine member comment lands 1 minute ago (< 5m threshold).
	progComment := dbfx.Comment(t, fProg.issueID, "Working on a follow-up manually", testutil.Cols{"author_type": "member", "author_id": testUserID})
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '1 minute' WHERE id = $1`, progComment)

	sweepHandoffs()

	rowsProg := fProg.recoverRows(t)
	if rowsProg[0].Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("fresh ordinary progress prematurely held: %+v", rowsProg[0])
	}
	detProg1 := decodeRecoveryDetails(t, rowsProg[0].Details)
	if detProg1.QuiescenceAnchorAt == "" {
		t.Fatalf("expected durable quiescence_anchor_at persisted once: %+v", detProg1)
	}

	// Polling again must NOT move quiescence_anchor_at!
	sweepHandoffs()
	detProg2 := decodeRecoveryDetails(t, fProg.recoverRows(t)[0].Details)
	if detProg2.QuiescenceAnchorAt != detProg1.QuiescenceAnchorAt {
		t.Fatalf("polling moved quiescence anchor: %q -> %q", detProg1.QuiescenceAnchorAt, detProg2.QuiescenceAnchorAt)
	}

	// Age the member comment + anchor past 5m threshold -> settles once with zero second task!
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '7 minutes' WHERE id = $1`, progComment)
	dbfx.Exec(t, `UPDATE issue_step_watchdog_action SET details = jsonb_set(details, '{quiescence_anchor_at}', to_jsonb((now() - interval '7 minutes')::text)) WHERE id = $1`, util.UUIDToString(rowsProg[0].ID))
	sweepHandoffs()

	rowsProgAfter := fProg.recoverRows(t)
	if rowsProgAfter[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("after threshold outcome = %q, want held", rowsProgAfter[0].Outcome)
	}
	if n := taskCount(t, fProg.issueID); n != 3 { // seed + claim + blocked handler the hold starts (CHE-12102)
		t.Fatalf("taskCount = %d, want 3 (no second claim)", n)
	}

	// 2. Real ordinary status transition supersedes the monitor once, records activity ID,
	//    emits zero new notice, and leaves an unchanged PR head fenced for the new occurrence!
	fSup := setupStage2RecoveryFixture(t, true)
	fSup.addPR(t, "open", "sha-sup-1", "SUCCESS", 83010)
	resSup, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fSup.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fSup.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resSup.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup sup = (%+v, %v)", resSup, err)
	}
	commentsBeforeSup := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fSup.issueID)
	supActID := fSup.addOrdinaryStatusChange(t, "in_progress", "agent_review", "ui_or_api")

	sweepHandoffs()

	rowsSup := fSup.recoverRows(t)
	if len(rowsSup) != 1 || rowsSup[0].Outcome != "superseded" {
		t.Fatalf("superseded monitor = %+v, want outcome=superseded", rowsSup)
	}
	detSup := decodeRecoveryDetails(t, rowsSup[0].Details)
	if detSup.SupersedingActivityID != supActID {
		t.Fatalf("superseding_activity_id = %q, want %s", detSup.SupersedingActivityID, supActID)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fSup.issueID); got != commentsBeforeSup {
		t.Fatalf("supersession wrote extra comment: %d -> %d", commentsBeforeSup, got)
	}
	// Mark the old recovery task completed & age signals; new ordinary occurrence with unchanged PR head sha-sup-1 is still fenced -> taskless hold!
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '20 minutes' WHERE id = $1`, util.UUIDToString(resSup.TaskID))
	fSup.ageSignals(t, 15*time.Minute)
	resFenced, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fSup.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: fSup.reviewer},
		Reason:    "stale",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || resFenced.Outcome != recoveryOutcomeHeld || resFenced.Reason != recoveryReasonFencedUnchangedHead {
		t.Fatalf("post-supersession unchanged head = (%+v, %v), want held (%s)", resFenced, err, recoveryReasonFencedUnchangedHead)
	}
}

func TestStage3_ConcurrencyFairnessExplainAndNoHistoricalReplay(t *testing.T) {
	ctx := context.Background()

	// 1. Seed 120 historical rows across actions (including missing markers) + 60 active running
	//    monitoring_task rows so batching (>50) and partial index usage are both exercised!
	fSeed := setupStage2RecoveryFixture(t, true)
	for i := 0; i < 120; i++ {
		action := []string{"would_act", "block_budget", "redispatch", "notify_only", "notify"}[i%5]
		dbfx.Insert(t, "issue_step_watchdog_action", testutil.Cols{
			"id":             uuid.NewString(),
			"workspace_id":   testWorkspaceID,
			"issue_id":       fSeed.issueID,
			"occurrence_key": "hist:" + uuid.NewString(),
			"action":         action,
			"outcome":        "legacy",
		})
	}
	// Verify EXPLAIN uses issue_step_watchdog_action_recovery_monitor_idx (or Bitmap Index Scan on it)
	// rather than a full table scan when seqscan is off.
	var planLines []string
	txExp, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer txExp.Rollback(ctx)
	if _, err := txExp.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	expRows, err := txExp.Query(ctx, `
		EXPLAIN (FORMAT TEXT)
		SELECT * FROM issue_step_watchdog_action
		WHERE action = 'recover'
		  AND details->>'protocol' = 'idle_guard_recovery_v1'
		  AND outcome IN ('claimed', 'monitoring_task')
		ORDER BY created_at ASC, id ASC
		LIMIT 50
	`)
	if err != nil {
		t.Fatal(err)
	}
	for expRows.Next() {
		var line string
		if err := expRows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, line)
	}
	expRows.Close()
	_ = txExp.Rollback(ctx)
	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "issue_step_watchdog_action_recovery_monitor_idx") {
		t.Fatalf("EXPLAIN did not use partial index issue_step_watchdog_action_recovery_monitor_idx:\n%s", planText)
	}

	// 2. Concurrent multi-server sweeps on a newly completed monitoring_task -> 1 terminal comment, 0 second tasks!
	fConc := setupStage2RecoveryFixture(t, true)
	resConc, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fConc.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fConc.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resConc.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup conc = (%+v, %v)", resConc, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '30 seconds' WHERE id = $1`, util.UUIDToString(resConc.TaskID))

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sweepHandoffs()
		}()
	}
	wg.Wait()

	if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system'`, fConc.issueID); n != 2 { // 1 claim + 1 terminal hold
		t.Fatalf("concurrent sweeps produced %d system comments, want 2", n)
	}
	if n := taskCount(t, fConc.issueID); n != 3 { // seed + claim + one blocked handler (CHE-12102), however many sweeps race
		t.Fatalf("concurrent sweeps taskCount = %d, want 3", n)
	}
	// Historical rows on fSeed must have zero comments, intents, or mutations.
	if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fSeed.issueID); n != 0 {
		t.Fatalf("historical ledger seeded issue leaked %d comments", n)
	}
}

func TestStage3_CrashAfterCommitMissingTaskForbiddenHoldAndRollbackParity(t *testing.T) {
	ctx := context.Background()

	// 1. Crash right after dispatchHandoffIntent committed (intent='dispatched', det.TaskID='') ->
	//    sweep adopts task into monitoring_task, and when task completes settles to held with 0 second tasks.
	fCrash := setupStage2RecoveryFixture(t, true)
	recCrash, intentCrash := seedPendingRecoveryClaim(t, fCrash, 10*time.Second, "")
	settledCrash, err := testHandler.dispatchHandoffIntent(ctx, parseUUID(intentCrash))
	if err != nil || settledCrash.State != handoffDispatched || !settledCrash.TaskID.Valid {
		t.Fatalf("direct dispatch = (%+v, %v)", settledCrash, err)
	}
	// Simulate crash before linkRecoveryMonitoringTask ran: ledger row stays outcome='claimed' with det.TaskID=''.
	crashRowsBefore := fCrash.recoverRows(t)
	if crashRowsBefore[0].Outcome != recoveryOutcomeClaimed {
		t.Fatalf("expected pre-link outcome=claimed, got %q", crashRowsBefore[0].Outcome)
	}

	sweepHandoffs()
	crashRowsAdopted := fCrash.recoverRows(t)
	if crashRowsAdopted[0].Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("crash recovery failed to adopt dispatched task: %+v", crashRowsAdopted[0])
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '30 seconds' WHERE id = $1`, util.UUIDToString(settledCrash.TaskID))

	sweepHandoffs()
	crashRowsHeld := fCrash.recoverRows(t)
	if crashRowsHeld[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("adopted crash task after completion = %q, want held", crashRowsHeld[0].Outcome)
	}
	if n := taskCount(t, fCrash.issueID); n != 3 {
		t.Fatalf("crash recovery taskCount = %d, want 3 (seed + recovery + blocked handler, CHE-12102)", n)
	}
	_ = recCrash

	// 2. Missing task proof (task deleted while monitoring) -> continuation-proof-unavailable hold.
	fMiss := setupStage2RecoveryFixture(t, true)
	resMiss, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fMiss.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fMiss.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resMiss.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup missing task = (%+v, %v)", resMiss, err)
	}
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE id = $1`, util.UUIDToString(resMiss.TaskID))
	sweepHandoffs()
	rowsMiss := fMiss.recoverRows(t)
	detMiss := decodeRecoveryDetails(t, rowsMiss[0].Details)
	if rowsMiss[0].Outcome != recoveryOutcomeHeld || detMiss.Reason != recoveryReasonProofUnavailable || detMiss.FirstObservedMissingAt == "" {
		t.Fatalf("missing task outcome=(%s, %q, firstObs=%q), want (held, %s, non-empty)",
			rowsMiss[0].Outcome, detMiss.Reason, detMiss.FirstObservedMissingAt, recoveryReasonProofUnavailable)
	}

	// 3. Target agent paused between claim and SweepHandoffIntents -> missing-structural-handler hold, 0 second task.
	fPause := setupStage2RecoveryFixture(t, true)
	_, intentPause := seedPendingRecoveryClaim(t, fPause, 15*time.Second, "")
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, fPause.authorID)
	sweepHandoffs()
	var pauseState, pauseSkip string
	dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE id = $1`, intentPause).Scan(&pauseState, &pauseSkip)
	if pauseState != "skipped" {
		t.Fatalf("paused target intent = (%q, %q), want skipped", pauseState, pauseSkip)
	}
	rowsPause := fPause.recoverRows(t)
	detPause := decodeRecoveryDetails(t, rowsPause[0].Details)
	if rowsPause[0].Outcome != recoveryOutcomeHeld || detPause.Reason != recoveryReasonMissingHandler {
		t.Fatalf("paused target recovery = (%s, %q), want (held, %s)", rowsPause[0].Outcome, detPause.Reason, recoveryReasonMissingHandler)
	}
	if n := taskCount(t, fPause.issueID); n != 1 {
		t.Fatalf("paused target minted task: %d", n)
	}

	// 4. Forbidden blocked exit on Stage 3 monitoring_task completion + rollback parity under mode=off & act.
	fForbid := setupStage2RecoveryFixture(t, false)
	resForbid, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fForbid.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fForbid.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resForbid.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup forbidden exit = (%+v, %v)", resForbid, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '15 minutes' WHERE id = $1`, util.UUIDToString(resForbid.TaskID))
	dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '20 minutes' WHERE id = $1`, fForbid.issueID)
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '20 minutes' WHERE issue_id = $1`, fForbid.issueID)
	dbfx.Exec(t, `UPDATE activity_log SET created_at = now() - interval '20 minutes' WHERE issue_id = $1`, fForbid.issueID)

	sweepHandoffs()
	rowsForbid := fForbid.recoverRows(t)
	if rowsForbid[0].Outcome != recoveryOutcomeHeld || fForbid.reload(t).Status != "in_progress" {
		t.Fatalf("forbidden Stage 3 hold = (outcome=%s, status=%s), want (held, in_progress)", rowsForbid[0].Outcome, fForbid.reload(t).Status)
	}

	setWatchdogMode(t, "off")
	idleGuardSetting(t, `{"mode":"act","after_hours":1}`)
	commentsBefore := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fForbid.issueID)
	_ = testHandler.SweepIdleStartedIssues(ctx)
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, fForbid.issueID); got != commentsBefore {
		t.Fatalf("rollback SweepIdleStartedIssues leaked comment on Stage 3 held issue (%d -> %d)", commentsBefore, got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND is_leader_task`, fForbid.issueID); got != 0 {
		t.Fatalf("rollback SweepIdleStartedIssues leaked leader task: %d", got)
	}
}

func TestStage3_SaturationFairnessAndWaitReleaseQuiescence(t *testing.T) {
	ctx := context.Background()

	// 1. Saturation (>50 running monitoring_task rows ahead in page order + >50 normal pending intents)
	//    MUST NOT starve an overdue completed monitor OR an overdue pending watchdog:recover intent!
	var satFixtures []stage2RecoveryFixture
	for i := 0; i < 55; i++ {
		fx := setupStage2RecoveryFixture(t, true)
		res, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fx.reload(t), recoveryDispatchPlan{
			ToStatus:  "in_progress",
			Target:    recoveryTarget{Type: "agent", ID: fx.authorID},
			Reason:    "sat-running",
			IdleSince: time.Now().Add(-20 * time.Minute),
		})
		if err != nil || res.Outcome != recoveryOutcomeMonitoringTask {
			t.Fatalf("saturation seed %d = (%+v, %v)", i, res, err)
		}
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', started_at = now() - interval '1 minute' WHERE id = $1`, util.UUIDToString(res.TaskID))
		// Backdate ledger row slightly so these 55 active rows sit in page 1 ahead of newly added overdue items.
		dbfx.Exec(t, `UPDATE issue_step_watchdog_action SET created_at = now() - interval '10 minutes' WHERE id = $1`, util.UUIDToString(res.RecoveryID))
		satFixtures = append(satFixtures, fx)

		// Also insert a future non-recovery pending handoff intent to saturate normal claim batching.
		dbfx.Exec(t, `
			INSERT INTO issue_handoff_dispatch (id, workspace_id, issue_id, target_type, target_id, actor_type, handoff_write, state, next_attempt_at, created_at)
			VALUES ($1, $2, $3, 'agent', $4, 'system', 'status', 'pending', now() + interval '10 minutes', now() - interval '10 minutes')
		`, uuid.NewString(), testWorkspaceID, fx.issueID, fx.authorID)
	}
	_ = satFixtures

	// Overdue completed monitoring_task (created after the 55 running rows, so in page 2!).
	fDueTask := setupStage2RecoveryFixture(t, true)
	resDueTask, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fDueTask.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fDueTask.authorID},
		Reason:    "sat-due-task",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resDueTask.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("due task seed = (%+v, %v)", resDueTask, err)
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', started_at = now() - interval '5 minutes', completed_at = now() - interval '3 minutes' WHERE id = $1`, util.UUIDToString(resDueTask.TaskID))

	// Overdue pending recovery intent (past 2m deadline, next_attempt_at slightly in future to test deadline bypass!).
	fDueIntent := setupStage2RecoveryFixture(t, true)
	recDueIntent, intentDue := seedPendingRecoveryClaim(t, fDueIntent, 3*time.Minute, "")
	dbfx.Exec(t, `UPDATE issue_handoff_dispatch SET next_attempt_at = now() + interval '30 seconds' WHERE id = $1`, intentDue)
	testHandler.handoffDispatchHook = func(point string) error { return errors.New("saturated refusal") }
	t.Cleanup(func() { testHandler.handoffDispatchHook = nil })

	// First confirm normal ClaimDueHandoffDispatches never steals watchdog:recover intents!
	dueNormal, err := testHandler.Queries.ClaimDueHandoffDispatches(ctx, db.ClaimDueHandoffDispatchesParams{
		CreatedBefore: pgtype.Timestamptz{Time: time.Now().Add(time.Minute), Valid: true},
		Now:           pgtype.Timestamptz{Time: time.Now().Add(20 * time.Minute), Valid: true},
		BatchSize:     100,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range dueNormal {
		if n.HandoffWrite == "watchdog:recover" || util.UUIDToString(n.ID) == intentDue {
			t.Fatalf("ClaimDueHandoffDispatches stole recovery intent %s", util.UUIDToString(n.ID))
		}
	}

	sweepHandoffs()
	testHandler.handoffDispatchHook = nil

	if rows := fDueTask.recoverRows(t); len(rows) != 1 || rows[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("overdue completed monitor starved under >50 saturation: %+v", rows)
	}
	if rows := fDueIntent.recoverRows(t); len(rows) != 1 || rows[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("overdue pending recovery intent (%s) starved under >50 saturation: %+v", recDueIntent, rows)
	}

	// 2. Human mention wait + unlinked recovery output exclusion + descendant task exclusion + PENDING PR release quiescence!
	fWait := setupStage2RecoveryFixture(t, true)
	resWait, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fWait.reload(t), recoveryDispatchPlan{
		ToStatus:  "in_progress",
		Target:    recoveryTarget{Type: "agent", ID: fWait.authorID},
		Reason:    "stale",
		IdleSince: time.Now().Add(-20 * time.Minute),
	})
	if err != nil || resWait.Outcome != recoveryOutcomeMonitoringTask {
		t.Fatalf("setup wait = (%+v, %v)", resWait, err)
	}
	prWait := fWait.addPR(t, "open", "sha-wait-1", "PENDING", 83088)
	recWaitTask := util.UUIDToString(resWait.TaskID)
	dbfx.Exec(t, `UPDATE issue_step_watchdog_action SET created_at = now() - interval '11 minutes' WHERE id = $1`, util.UUIDToString(resWait.RecoveryID))
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '11 minutes', status = 'completed', started_at = now() - interval '10 minutes', completed_at = now() - interval '3 minutes' WHERE id = $1`, recWaitTask)
	// Also write an unlinked prose output comment by the recovery agent INSIDE [started_at, completed_at] + transport descendant completed task:
	// neither may inflate last_ordinary_progress_at!
	unlinkedC := dbfx.Comment(t, fWait.issueID, "Prose fallback output without source_task_id", testutil.Cols{"author_type": "agent", "author_id": fWait.authorID})
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '4 minutes' WHERE id = $1`, unlinkedC)
	descTask := dbfx.Task(t, fWait.authorID, testutil.Cols{"issue_id": fWait.issueID, "status": "completed", "runtime_id": fWait.runtimeID})
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '4 minutes', completed_at = now() - interval '4 minutes' WHERE id = $1`, descTask)
	dbfx.Exec(t, `
		INSERT INTO issue_handoff_dispatch (id, workspace_id, issue_id, target_type, target_id, actor_type, source_task_id, task_id, handoff_write, state)
		VALUES ($1, $2, $3, 'agent', $4, 'agent', $5, $6, 'status', 'dispatched')
	`, uuid.NewString(), testWorkspaceID, fWait.issueID, fWait.authorID, recWaitTask, descTask)
	// Human wait comment (`mention://member/...`) protects the issue!
	waitC := dbfx.Comment(t, fWait.issueID, "Need human decision [@requester](mention://member/"+testUserID+")", testutil.Cols{
		"author_type":    "agent",
		"author_id":      fWait.authorID,
		"source_task_id": recWaitTask,
	})

	sweepHandoffs()
	detWait1 := decodeRecoveryDetails(t, fWait.recoverRows(t)[0].Details)
	if fWait.recoverRows(t)[0].Outcome != recoveryOutcomeMonitoringTask || !detWait1.ActiveContinuationObserved || detWait1.QuiescenceAnchorAt != "" {
		t.Fatalf("human wait + PENDING PR must protect monitor without setting quiescence: outcome=%s det=%+v",
			fWait.recoverRows(t)[0].Outcome, detWait1)
	}

	// Clear human wait (newest non-system comment is now human reply strictly newer than the wait, aged past threshold) & resolve PENDING PR ->
	// recovery settles immediately WITHOUT being inflated by the -4m unlinked recovery comment or -4m descendant task!
	replyC := dbfx.Comment(t, fWait.issueID, "Proceed without me", testutil.Cols{"author_type": "member", "author_id": testUserID})
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '10 minutes' WHERE id = $1`, waitC)
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '9 minutes' WHERE id = $1`, replyC)
	dbfx.Exec(t, `UPDATE github_pull_request SET checks_rollup_state = 'SUCCESS' WHERE id = $1`, prWait)

	sweepHandoffs()
	rowsWaitDone := fWait.recoverRows(t)
	if rowsWaitDone[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("after wait release outcome = %s, want held (descendant/unlinked comment should not delay!)", rowsWaitDone[0].Outcome)
	}
	if n := taskCount(t, fWait.issueID); n != 4 { // seed + recWaitTask + synthetic descTask + blocked handler from the hold (CHE-12102); zero extra recovery tasks
		t.Fatalf("wait release minted extra task: %d", n)
	}
}

// TestStage3_F1PreDeliveryExemptionAndModeOffFence verifies assessRecoveryLedger:
// an unstarted claim superseded with reason="stopped" (or "protected_continuation") does not
// fence a subsequent genuine ordinary status change on the same nonempty PR head, whereas
// a claim superseded with reason="mode_off" still fences that unchanged head.
func TestStage3_F1PreDeliveryExemptionAndModeOffFence(t *testing.T) {
	ctx := context.Background()

	// 1. Superseded "stopped" with no task -> later genuine ordinary status change on same head IS admitted.
	fStop := setupStage2RecoveryFixture(t, true)
	_, intentStop := seedPendingRecoveryClaim(t, fStop, 20*time.Second, "sha-f1-stopped")
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || '{"delivery_stop":"stopped"}'::jsonb, revision = revision + 1 WHERE id = $1`, fStop.issueID)
	sweepHandoffs()

	var stopOutcome string
	var stopState, stopSkip string
	dbfx.QueryRow(t, `SELECT outcome FROM issue_step_watchdog_action WHERE issue_id = $1 AND action = 'recover'`, fStop.issueID).Scan(&stopOutcome)
	dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE id = $1`, intentStop).Scan(&stopState, &stopSkip)
	if stopOutcome != recoveryOutcomeSuperseded || stopState != "skipped" || stopSkip != "stopped" {
		t.Fatalf("stopped supersede = (outcome=%s, intent=%s/%s), want (superseded, skipped/stopped)", stopOutcome, stopState, stopSkip)
	}
	if detStop := decodeRecoveryDetails(t, fStop.recoverRows(t)[0].Details); detStop.TaskID != "" || detStop.Reason != "stopped" {
		t.Fatalf("stopped details = %+v, want empty task_id and reason=stopped", detStop)
	}

	// Lift stop, record a new genuine ordinary status change, assign reviewer, keep SAME nonempty head sha-f1-stopped.
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata - 'delivery_stop', assignee_id = $2, revision = revision + 1 WHERE id = $1`, fStop.issueID, fStop.reviewer)
	fStop.addOrdinaryStatusChange(t, "in_progress", "agent_review", "ui_or_api")
	fStop.ageSignals(t, 15*time.Minute)

	resAdmit, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fStop.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: fStop.reviewer},
		Reason:    "re-eligible-after-stop",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || resAdmit.Outcome != recoveryOutcomeMonitoringTask || !resAdmit.TaskID.Valid {
		t.Fatalf("post-stopped ordinary change with same head = (%+v, %v), want admitted monitoring_task", resAdmit, err)
	}

	// 2. Superseded "mode_off" with no task -> STILL fences unchanged nonempty head after mode returns "on".
	fOff := setupStage2RecoveryFixture(t, true)
	_, intentOff := seedPendingRecoveryClaim(t, fOff, 20*time.Second, "sha-f1-modeoff")
	setWatchdogMode(t, "off")
	sweepHandoffs()

	var offOutcome, offState, offSkip string
	dbfx.QueryRow(t, `SELECT outcome FROM issue_step_watchdog_action WHERE issue_id = $1 AND action = 'recover'`, fOff.issueID).Scan(&offOutcome)
	dbfx.QueryRow(t, `SELECT state, COALESCE(skip_reason, '') FROM issue_handoff_dispatch WHERE id = $1`, intentOff).Scan(&offState, &offSkip)
	if offOutcome != recoveryOutcomeSuperseded || offState != "skipped" || offSkip != "mode_off" {
		t.Fatalf("mode_off supersede = (outcome=%s, intent=%s/%s), want (superseded, skipped/mode_off)", offOutcome, offState, offSkip)
	}

	setWatchdogMode(t, "on")
	dbfx.Exec(t, `UPDATE issue SET assignee_id = $2, revision = revision + 1 WHERE id = $1`, fOff.issueID, fOff.reviewer)
	fOff.addOrdinaryStatusChange(t, "in_progress", "agent_review", "ui_or_api")
	fOff.ageSignals(t, 15*time.Minute)

	resFenced, err := testHandler.executeStepWatchdogRecovery(ctx, recoveryTriggerElapsed, fOff.reload(t), recoveryDispatchPlan{
		ToStatus:  "agent_review",
		Target:    recoveryTarget{Type: "agent", ID: fOff.reviewer},
		Reason:    "must-fence-modeoff",
		IdleSince: time.Now().Add(-15 * time.Minute),
	})
	if err != nil || resFenced.Outcome != recoveryOutcomeHeld || resFenced.Reason != recoveryReasonFencedUnchangedHead {
		t.Fatalf("post-mode_off unchanged head = (%+v, %v), want held (%s)", resFenced, err, recoveryReasonFencedUnchangedHead)
	}
}

// TestStage3_F2CorrectedCandidatesResumedReceiptRetirement verifies ListCorrectedIdleStartedGuardIssues:
// a resumed issue_idle_guard receipt with moved_at and matching status hides the issue;
// an automatic/recovery status_changed entry after moved_at keeps it hidden;
// a genuine ordinary status_changed entry after moved_at exposes the issue again.
func TestStage3_F2CorrectedCandidatesResumedReceiptRetirement(t *testing.T) {
	ctx := context.Background()
	f := setupStage2RecoveryFixture(t, true)
	f.ageSignals(t, 20*time.Minute)

	hasIssue := func() bool {
		rows, err := testHandler.Queries.ListCorrectedIdleStartedGuardIssues(ctx, db.ListCorrectedIdleStartedGuardIssuesParams{
			WorkspaceID:  parseUUID(testWorkspaceID),
			IssueID:      parseUUID(f.issueID),
			Statuses:     idleGuardDefaultStatuses,
			AfterSeconds: 300,
			StopPrefix:   cheeseStopPrefix + "%",
		})
		if err != nil {
			t.Fatalf("ListCorrectedIdleStartedGuardIssues: %v", err)
		}
		return len(rows) > 0
	}

	if !hasIssue() {
		t.Fatal("baseline idle issue not returned by ListCorrectedIdleStartedGuardIssues")
	}

	// Seed settled resumed projection matching current status -> hides the issue.
	dbfx.Exec(t, `
		INSERT INTO issue_idle_guard (issue_id, workspace_id, state, kind, from_status, to_status, idle_since, moved_at)
		VALUES ($1, $2, 'resumed', 'no_continuation', 'in_progress', 'in_progress', now() - interval '20 minutes', now() - interval '15 minutes')
	`, f.issueID, testWorkspaceID)
	if hasIssue() {
		t.Fatal("resumed receipt with moved_at and unchanged status still exposed issue")
	}

	// Automatic/recovery status_changed after moved_at (cause=idle_guard_recovery, then watchdog) -> MUST stay hidden!
	dbfx.Exec(t, `
		INSERT INTO activity_log (id, workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
		VALUES
			($1, $2, $3, 'system', NULL, 'status_changed', '{"from":"todo","to":"in_progress","trigger":{"v":1,"cause":{"kind":"idle_guard_recovery"}}}'::jsonb, now() - interval '12 minutes'),
			($4, $2, $3, 'system', NULL, 'status_changed', '{"from":"todo","to":"in_progress","trigger":{"v":1,"cause":{"kind":"watchdog"}}}'::jsonb, now() - interval '11 minutes')
	`, uuid.NewString(), testWorkspaceID, f.issueID, uuid.NewString())
	if hasIssue() {
		t.Fatal("automatic recovery/watchdog status_changed un-hid resumed receipt")
	}

	// Genuine ordinary status_changed after moved_at (same status via human transition, then new status) -> exposes issue again!
	f.addOrdinaryStatusChange(t, "todo", "in_progress", "ui_or_api")
	dbfx.Exec(t, `UPDATE activity_log SET created_at = now() - interval '10 minutes' WHERE issue_id = $1 AND details->'trigger'->'cause'->>'kind' = 'ui_or_api'`, f.issueID)
	if !hasIssue() {
		t.Fatal("genuine ordinary status_changed after moved_at kept resumed issue hidden")
	}

	// Changing issue status to another tracked status ('agent_review') via ordinary transition also exposes it.
	dbfx.Exec(t, `UPDATE activity_log SET details = details || '{"from":"in_progress","to":"agent_review"}'::jsonb WHERE issue_id = $1 AND details->'trigger'->'cause'->>'kind' = 'ui_or_api'`, f.issueID)
	dbfx.Exec(t, `UPDATE issue SET status = 'agent_review' WHERE id = $1`, f.issueID)
	if !hasIssue() {
		t.Fatal("ordinary status change away from resumed g.to_status kept issue hidden")
	}
}

package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestTaskServiceLoadSmoothingWithoutMetrics(t *testing.T) {
	t.Parallel()

	svc := NewTaskService(nil, nil, nil, nil)
	if svc.Metrics != nil {
		t.Fatal("expected nil Metrics")
	}

	// Capture usage without Metrics or Queries: tracker must still record and evaluate.
	svc.CaptureTaskUsageWithCacheWrite1h(context.Background(), db.AgentTaskQueue{}, "anthropic", "claude-sonnet-4-6", 2_500_000, 0, 10_000_000, 0, nil, 0)
	decision, deficit, total, nonCache := svc.loadSmoothingTracker().Evaluate("anthropic", "deferrable", time.Now())
	if decision != "would_defer" || deficit != 0 || total != 12_500_000 || nonCache != 2_500_000 {
		t.Fatalf("anthropic Evaluate() = (%s, %d, %d, %d), want (would_defer, 0, 12500000, 2500000)", decision, deficit, total, nonCache)
	}

	// Zero-literal TaskService also evaluates per-lab decisions cleanly without Metrics.
	var zeroSvc TaskService
	zeroSvc.CaptureTaskUsageWithCacheWrite1h(context.Background(), db.AgentTaskQueue{}, "openai", "gpt-5", 1_000_000, 0, 69_000_000, 0, nil, 0)
	zeroSvc.recordClaimDecision(pgtype.UUID{}, pgtype.UUID{}, claimOutcomeClaimed, claimScope{claimPath: claimPathRuntime}, claimDecisionDetail{
		shadowProvider: "openai",
		shadowClass:    "deferrable",
	})
	decision, deficit, total, nonCache = zeroSvc.loadSmoothingTracker().Evaluate("openai", "deferrable", time.Now())
	if decision != "in_band" || deficit != 0 || total != 70_000_000 || nonCache != 1_000_000 {
		t.Fatalf("openai Evaluate() = (%s, %d, %d, %d), want (in_band, 0, 70000000, 1000000)", decision, deficit, total, nonCache)
	}
}

func TestTaskServiceLoadSmoothingRollupPersistence(t *testing.T) {
	pool := sharedTestPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	ownerID := bootstrap.User(t,
		fmt.Sprintf("ls-rollup-owner-%d", suffix),
		fmt.Sprintf("ls-rollup-owner-%d@example.com", suffix),
	)
	workspaceID := bootstrap.Workspace(t,
		fmt.Sprintf("ls-rollup-%d", suffix),
		fmt.Sprintf("ls-rollup-%d", suffix),
	)
	fx := testutil.New(pool, workspaceID, ownerID)
	fx.Cleanup(t, `DELETE FROM load_smoothing_hourly_rollup WHERE workspace_id = $1`, workspaceID)
	fx.Member(t, workspaceID, ownerID, "owner")
	runtimeID := fx.Runtime(t, "ls-rollup-runtime", testutil.Cols{
		"visibility": "public",
		"owner_id":   ownerID,
	})
	googleAgentID := fx.Agent(t, "google-agent", runtimeID, testutil.Cols{
		"owner_id":             ownerID,
		"model":                "gemini-2.5-pro",
		"max_concurrent_tasks": 5,
	})
	openaiAgentID := fx.Agent(t, "openai-agent", runtimeID, testutil.Cols{
		"owner_id":             ownerID,
		"model":                "gpt-5",
		"max_concurrent_tasks": 5,
	})
	issueID := fx.Issue(t, "ls rollup issue")

	// Disable ceiling enforcement to verify CHE-11903 shadow rollups remain active when toggled off.
	fx.Exec(t, `UPDATE workspace SET settings = '{"load_smoothing_ceiling_enabled":false}'::jsonb WHERE id = $1`, workspaceID)

	// Intentionally leave Metrics == nil to mirror C00 with METRICS_ADDR="".
	queries := db.New(pool)
	svc := NewTaskService(queries, pool, nil, events.New())
	if svc.Metrics != nil {
		t.Fatal("expected nil Metrics")
	}

	ctx := context.Background()

	// 1. Record Google usage hitting non_cache ceiling (18M+) while total < 260M,
	// then claim a deferrable task on the real claim path -> would_defer = 1.
	googleTaskID := fx.Task(t, googleAgentID, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              issueID,
		"status":                "queued",
		"trigger_evidence_kind": "autopilot_run",
	})
	googleTask, err := queries.GetAgentTask(ctx, util.MustParseUUID(googleTaskID))
	if err != nil {
		t.Fatalf("GetAgentTask: %v", err)
	}
	svc.CaptureTaskUsageWithCacheWrite1h(ctx, googleTask, "google", "gemini-2.5-pro", 18_500_000, 500_000, 10_000_000, 0, nil, 0)

	claimed, outcome, err := svc.claimTaskOutcome(ctx, util.MustParseUUID(googleAgentID), util.MustParseUUID(runtimeID), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil || outcome != claimOutcomeClaimed || claimed == nil {
		t.Fatalf("claimTaskOutcome(google) = (%v, %s, %v)", claimed, outcome, err)
	}

	// 2. Record OpenAI usage in band, then claim a protected (human chat) task -> protected_bypass = 1.
	openaiTaskID := fx.Task(t, openaiAgentID, testutil.Cols{
		"runtime_id":        runtimeID,
		"status":            "queued",
		"originator_source": "direct_human",
	})
	openaiTask, err := queries.GetAgentTask(ctx, util.MustParseUUID(openaiTaskID))
	if err != nil {
		t.Fatalf("GetAgentTask(openai): %v", err)
	}
	svc.CaptureTaskUsageWithCacheWrite1h(ctx, openaiTask, "openai", "gpt-5", 4_000_000, 1_000_000, 70_000_000, 0, nil, 0)

	claimed, outcome, err = svc.claimTaskOutcome(ctx, util.MustParseUUID(openaiAgentID), util.MustParseUUID(runtimeID), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil || outcome != claimOutcomeClaimed || claimed == nil {
		t.Fatalf("claimTaskOutcome(openai) = (%v, %s, %v)", claimed, outcome, err)
	}

	// 3. Empty polls must NEVER create or increment rollup rows.
	svc.recordClaimDecision(pgtype.UUID{}, util.MustParseUUID(runtimeID), claimOutcomeEmptyCacheHit, claimScope{claimPath: claimPathBatch}, claimDecisionDetail{workspaceID: util.MustParseUUID(workspaceID), shadowProvider: "anthropic", shadowClass: "deferrable"})
	svc.recordClaimDecision(pgtype.UUID{}, util.MustParseUUID(runtimeID), claimOutcomeEmptyDB, claimScope{claimPath: claimPathBatch}, claimDecisionDetail{workspaceID: util.MustParseUUID(workspaceID), shadowProvider: "anthropic", shadowClass: "deferrable"})

	rows, err := queries.ListLoadSmoothingRollups(ctx, db.ListLoadSmoothingRollupsParams{
		WorkspaceID: util.MustParseUUID(workspaceID),
		Since:       pgtype.Timestamptz{Time: time.Now().UTC().Add(-2 * time.Hour), Valid: true},
	})
	if err != nil {
		t.Fatalf("ListLoadSmoothingRollups: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rollup rows, want 2 (google + openai, no anthropic empty-poll row): %+v", len(rows), rows)
	}

	byLab := map[string]db.LoadSmoothingHourlyRollup{}
	for _, row := range rows {
		byLab[row.Lab] = row
	}
	g := byLab["google"]
	if g.TotalTokens != 29_000_000 || g.NonCacheTokens != 19_000_000 || g.MaxTrailing60mTotal != 29_000_000 || g.MaxTrailing60mNonCache != 19_000_000 || g.WouldDefer != 1 || g.Deferred != 0 {
		t.Fatalf("unexpected google rollup: %+v", g)
	}
	o := byLab["openai"]
	if o.TotalTokens != 75_000_000 || o.NonCacheTokens != 5_000_000 || o.MaxTrailing60mTotal != 75_000_000 || o.MaxTrailing60mNonCache != 5_000_000 || o.ProtectedBypass != 1 {
		t.Fatalf("unexpected openai rollup: %+v", o)
	}
}

func TestTaskServiceLoadSmoothingCeilingDeferralAndOneShotWake(t *testing.T) {
	pool := sharedTestPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	ownerID := bootstrap.User(t,
		fmt.Sprintf("ls-ceil-owner-%d", suffix),
		fmt.Sprintf("ls-ceil-owner-%d@example.com", suffix),
	)
	workspaceID := bootstrap.Workspace(t,
		fmt.Sprintf("ls-ceil-%d", suffix),
		fmt.Sprintf("ls-ceil-%d", suffix),
	)
	fx := testutil.New(pool, workspaceID, ownerID)
	fx.Cleanup(t, `DELETE FROM load_smoothing_hourly_rollup WHERE workspace_id = $1`, workspaceID)
	fx.Member(t, workspaceID, ownerID, "owner")
	runtimeID := fx.Runtime(t, "ls-ceil-runtime", testutil.Cols{
		"visibility": "public",
		"owner_id":   ownerID,
	})
	googleAgentID := fx.Agent(t, "google-ceil-agent", runtimeID, testutil.Cols{
		"owner_id":             ownerID,
		"model":                "gemini-2.5-pro",
		"max_concurrent_tasks": 5,
	})
	issueID := fx.Issue(t, "ls ceil issue")

	queries := db.New(pool)
	metrics := obsmetrics.NewBusinessMetrics()
	wakeup := &stubWakeup{}
	svc := NewTaskService(queries, pool, nil, events.New(), wakeup)
	svc.Metrics = metrics

	var mu sync.Mutex
	type scheduledTimer struct {
		delay time.Duration
		fn    func()
	}
	var timers []scheduledTimer
	svc.loadSmoothingAfterFunc = func(d time.Duration, f func()) *time.Timer {
		mu.Lock()
		defer mu.Unlock()
		timers = append(timers, scheduledTimer{delay: d, fn: f})
		return time.NewTimer(time.Hour)
	}

	ctx := context.Background()

	// Seed Google lab at 260M total ceiling (6m delay = 10% excess over 90% exit).
	svc.loadSmoothingTracker().Add("google", time.Now(), 0, 0, 260_000_000, 0)

	autoTaskID := fx.Task(t, googleAgentID, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              issueID,
		"status":                "queued",
		"priority":              2,
		"trigger_evidence_kind": "autopilot_run",
	})
	delegationTaskID := fx.Task(t, googleAgentID, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "ls ceil delegation issue"),
		"status":                "queued",
		"priority":              2,
		"originator_source":     "delegation",
		"trigger_evidence_kind": "issue_assignment",
	})

	// Claim attempt defers both deferrable tasks with bounded eligible_at (1m..15m) and keeps status='queued'.
	claimed, outcome, err := svc.claimTaskOutcome(ctx, util.MustParseUUID(googleAgentID), util.MustParseUUID(runtimeID), claimScope{claimPath: claimPathRuntime, candidates: 2})
	if err != nil || claimed != nil || outcome != claimOutcomeCeilingDeferred {
		t.Fatalf("claimTaskOutcome() = (%v, %s, %v), want (nil, ceiling_deferred, nil)", claimed, outcome, err)
	}

	for _, tid := range []string{autoTaskID, delegationTaskID} {
		row, err := queries.GetAgentTask(ctx, util.MustParseUUID(tid))
		if err != nil {
			t.Fatalf("GetAgentTask(%s): %v", tid, err)
		}
		if row.Status != "queued" || !row.EligibleAt.Valid {
			t.Fatalf("task %s = (status=%s, eligible_at=%v), want (queued, valid)", tid, row.Status, row.EligibleAt)
		}
		untilEligible := time.Until(row.EligibleAt.Time)
		if untilEligible < 50*time.Second || untilEligible > 15*time.Minute+5*time.Second {
			t.Fatalf("task %s eligible_at delta = %v, want within [1m, 15m]", tid, untilEligible)
		}
	}

	// Candidate list queries omit ceiling-deferred tasks; NextDeferredTaskFireAtForRuntimes sees them.
	candidates, err := queries.ListQueuedClaimCandidatesByRuntime(ctx, db.ListQueuedClaimCandidatesByRuntimeParams{
		RuntimeID:     util.MustParseUUID(runtimeID),
		AgingStepSecs: queueAgingStep.Seconds(),
	})
	if err != nil || len(candidates) != 0 {
		t.Fatalf("ListQueuedClaimCandidatesByRuntime() = (%d, %v), want (0, nil)", len(candidates), err)
	}
	nextAt, err := queries.NextDeferredTaskFireAtForRuntimes(ctx, db.NextDeferredTaskFireAtForRuntimesParams{
		RuntimeIds:       []pgtype.UUID{util.MustParseUUID(runtimeID)},
		RuntimeStaleSecs: RuntimeClaimFreshnessSeconds,
	})
	if err != nil || !nextAt.Valid {
		t.Fatalf("NextDeferredTaskFireAtForRuntimes() = (%v, %v), want valid timestamp", nextAt, err)
	}

	// Verify deferred counts in load_smoothing_hourly_rollup.
	rows, err := queries.ListLoadSmoothingRollups(ctx, db.ListLoadSmoothingRollupsParams{
		WorkspaceID: util.MustParseUUID(workspaceID),
		Since:       pgtype.Timestamptz{Time: time.Now().UTC().Add(-2 * time.Hour), Valid: true},
	})
	if err != nil || len(rows) != 1 || rows[0].Deferred != 2 {
		t.Fatalf("rollups = (%+v, %v), want 1 row with deferred=2", rows, err)
	}

	// One-shot wake triggers were scheduled for both deferred tasks and fire Wakeup.NotifyTaskAvailable.
	mu.Lock()
	gotTimers := append([]scheduledTimer(nil), timers...)
	mu.Unlock()
	if len(gotTimers) != 2 {
		t.Fatalf("scheduled one-shot timers = %d, want 2", len(gotTimers))
	}
	for _, tm := range gotTimers {
		if tm.delay < time.Minute || tm.delay > 15*time.Minute {
			t.Fatalf("timer delay = %v, want within [1m, 15m]", tm.delay)
		}
		tm.fn()
	}
	if len(wakeup.calls) != 2 {
		t.Fatalf("wakeup.calls = %d, want 2 after one-shot timers fire", len(wakeup.calls))
	}

	// Once eligible_at arrives while the lab is STILL above its ceiling, the task
	// must claim without re-deferring and without incrementing deferred again (one-shot).
	fx.Exec(t, `UPDATE agent_task_queue SET eligible_at = now() - interval '1 second' WHERE id = $1`, autoTaskID)
	claimed, outcome, err = svc.claimTaskOutcome(ctx, util.MustParseUUID(googleAgentID), util.MustParseUUID(runtimeID), claimScope{claimPath: claimPathRuntime, candidates: 2})
	if err != nil || outcome != claimOutcomeClaimed || claimed == nil || util.UUIDToString(claimed.ID) != autoTaskID {
		t.Fatalf("post-expiry above-ceiling claim = (%v, %s, %v), want task %s claimed", claimed, outcome, err, autoTaskID)
	}
	rows, err = queries.ListLoadSmoothingRollups(ctx, db.ListLoadSmoothingRollupsParams{
		WorkspaceID: util.MustParseUUID(workspaceID),
		Since:       pgtype.Timestamptz{Time: time.Now().UTC().Add(-2 * time.Hour), Valid: true},
	})
	if err != nil || len(rows) != 1 || rows[0].Deferred != 2 {
		t.Fatalf("post-expiry rollups = (%+v, %v), want 1 row with deferred=2", rows, err)
	}
}

func TestTaskServiceLoadSmoothingProtectedFastLane(t *testing.T) {
	pool := sharedTestPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	ownerID := bootstrap.User(t,
		fmt.Sprintf("ls-fast-owner-%d", suffix),
		fmt.Sprintf("ls-fast-owner-%d@example.com", suffix),
	)
	workspaceID := bootstrap.Workspace(t,
		fmt.Sprintf("ls-fast-%d", suffix),
		fmt.Sprintf("ls-fast-%d", suffix),
	)
	fx := testutil.New(pool, workspaceID, ownerID)
	fx.Cleanup(t, `DELETE FROM load_smoothing_hourly_rollup WHERE workspace_id = $1`, workspaceID)
	fx.Member(t, workspaceID, ownerID, "owner")
	runtimeID := fx.Runtime(t, "ls-fast-runtime", testutil.Cols{
		"visibility": "public",
		"owner_id":   ownerID,
	})
	googleAgentA := fx.Agent(t, "google-fast-a", runtimeID, testutil.Cols{
		"owner_id":             ownerID,
		"model":                "gemini-2.5-pro",
		"max_concurrent_tasks": 10,
	})
	googleAgentB := fx.Agent(t, "google-fast-b", runtimeID, testutil.Cols{
		"owner_id":             ownerID,
		"model":                "gemini-2.5-pro",
		"max_concurrent_tasks": 10,
	})

	queries := db.New(pool)
	svc := NewTaskService(queries, pool, nil, events.New())
	svc.loadSmoothingAfterFunc = func(d time.Duration, f func()) *time.Timer {
		return time.NewTimer(time.Hour)
	}
	ctx := context.Background()

	// Put Google lab above ceiling.
	svc.loadSmoothingTracker().Add("google", time.Now(), 19_000_000, 0, 0, 0)

	// Older deferrable task on Agent A sits ahead in FIFO order, plus Agent B deferrable between.
	olderDeferrable := fx.Task(t, googleAgentA, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "deferrable-1"),
		"status":                "queued",
		"priority":              2,
		"trigger_evidence_kind": "autopilot_run",
		"created_at":            time.Now().Add(-10 * time.Minute),
	})
	otherAgentDeferrable := fx.Task(t, googleAgentB, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "deferrable-2"),
		"status":                "queued",
		"priority":              2,
		"originator_source":     "delegation",
		"trigger_evidence_kind": "issue_assignment",
		"created_at":            time.Now().Add(-9 * time.Minute),
	})

	// All 5 protected classes, created AFTER the deferrable tasks at priority 1..2 (except urgent=4):
	chatSessionID := fx.ChatSession(t, googleAgentA)
	chatDM := fx.Task(t, googleAgentA, testutil.Cols{
		"runtime_id":        runtimeID,
		"chat_session_id":   chatSessionID,
		"status":            "queued",
		"priority":          2,
		"originator_source": "direct_human",
		"created_at":        time.Now().Add(-5 * time.Minute),
	})
	directHuman := fx.Task(t, googleAgentA, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "direct-human"),
		"status":                "queued",
		"priority":              1,
		"originator_source":     "direct_human",
		"trigger_evidence_kind": "comment",
		"created_at":            time.Now().Add(-4 * time.Minute),
	})
	agentReview := fx.Task(t, googleAgentA, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "rgs-review"),
		"status":                "queued",
		"priority":              1,
		"workflow_step":         "agent_review",
		"originator_source":     "delegation",
		"trigger_evidence_kind": "issue_assignment",
		"created_at":            time.Now().Add(-3 * time.Minute),
	})
	needDecision := fx.Task(t, googleAgentA, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "need-decision"),
		"status":                "queued",
		"priority":              1,
		"workflow_step":         "need_decision",
		"originator_source":     "delegation",
		"trigger_evidence_kind": "issue_assignment",
		"created_at":            time.Now().Add(-2 * time.Minute),
	})
	urgentTask := fx.Task(t, googleAgentA, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "urgent-incident"),
		"status":                "queued",
		"priority":              4,
		"originator_source":     "delegation",
		"trigger_evidence_kind": "autopilot_run",
		"created_at":            time.Now().Add(-1 * time.Minute),
	})

	// ClaimTasksForRuntimes claims at most 1 task per agent per poll; over 6 polls it must
	// claim all 5 protected tasks via fast lane while deferring olderDeferrable and otherAgentDeferrable.
	claimedIDs := map[string]bool{}
	for poll := 0; poll < 6; poll++ {
		batch, _, err := svc.ClaimTasksForRuntimes(ctx, []pgtype.UUID{util.MustParseUUID(runtimeID)}, 10)
		if err != nil {
			t.Fatalf("ClaimTasksForRuntimes poll %d: %v", poll, err)
		}
		for _, c := range batch {
			claimedIDs[util.UUIDToString(c.ID)] = true
		}
	}
	for _, wantID := range []string{chatDM, directHuman, agentReview, needDecision, urgentTask} {
		if !claimedIDs[wantID] {
			t.Fatalf("protected task %s was not claimed on fast lane; claimed=%v", wantID, claimedIDs)
		}
	}
	if claimedIDs[olderDeferrable] || claimedIDs[otherAgentDeferrable] {
		t.Fatalf("deferrable task claimed above ceiling: claimed=%v", claimedIDs)
	}

	for _, defID := range []string{olderDeferrable, otherAgentDeferrable} {
		row, err := queries.GetAgentTask(ctx, util.MustParseUUID(defID))
		if err != nil {
			t.Fatalf("GetAgentTask(%s): %v", defID, err)
		}
		if row.Status != "queued" || !row.EligibleAt.Valid {
			t.Fatalf("deferrable task %s = (status=%s, eligible_at=%v), want queued + eligible_at", defID, row.Status, row.EligibleAt)
		}
	}

	rows, err := queries.ListLoadSmoothingRollups(ctx, db.ListLoadSmoothingRollupsParams{
		WorkspaceID: util.MustParseUUID(workspaceID),
		Since:       pgtype.Timestamptz{Time: time.Now().UTC().Add(-2 * time.Hour), Valid: true},
	})
	if err != nil || len(rows) != 1 || rows[0].ProtectedBypass != 5 || rows[0].Deferred != 2 {
		t.Fatalf("rollups = (%+v, %v), want protected_bypass=5, deferred=2", rows, err)
	}
}

func TestTaskServiceLoadSmoothingCeilingToggleRollback(t *testing.T) {
	pool := sharedTestPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	ownerID := bootstrap.User(t,
		fmt.Sprintf("ls-tog-owner-%d", suffix),
		fmt.Sprintf("ls-tog-owner-%d@example.com", suffix),
	)
	workspaceID := bootstrap.Workspace(t,
		fmt.Sprintf("ls-tog-%d", suffix),
		fmt.Sprintf("ls-tog-%d", suffix),
	)
	fx := testutil.New(pool, workspaceID, ownerID)
	fx.Cleanup(t, `DELETE FROM load_smoothing_hourly_rollup WHERE workspace_id = $1`, workspaceID)
	fx.Member(t, workspaceID, ownerID, "owner")
	runtimeID := fx.Runtime(t, "ls-tog-runtime", testutil.Cols{
		"visibility": "public",
		"owner_id":   ownerID,
	})
	openaiAgentID := fx.Agent(t, "openai-tog-agent", runtimeID, testutil.Cols{
		"owner_id":             ownerID,
		"model":                "gpt-5",
		"max_concurrent_tasks": 5,
	})

	queries := db.New(pool)
	svc := NewTaskService(queries, pool, nil, events.New())
	svc.loadSmoothingAfterFunc = func(d time.Duration, f func()) *time.Timer {
		return time.NewTimer(time.Hour)
	}
	ctx := context.Background()

	// Trip OpenAI ceiling (150M total).
	svc.loadSmoothingTracker().Add("openai", time.Now(), 0, 0, 150_000_000, 0)

	// Task 1 defers while toggle is default-enabled.
	t1 := fx.Task(t, openaiAgentID, testutil.Cols{
		"runtime_id":            runtimeID,
		"issue_id":              fx.Issue(t, "toggle-1"),
		"status":                "queued",
		"priority":              2,
		"trigger_evidence_kind": "autopilot_run",
	})
	claimed, outcome, err := svc.claimTaskOutcome(ctx, util.MustParseUUID(openaiAgentID), util.MustParseUUID(runtimeID), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil || claimed != nil || outcome != claimOutcomeCeilingDeferred {
		t.Fatalf("enabled claim = (%v, %s, %v), want (nil, ceiling_deferred, nil)", claimed, outcome, err)
	}

	// Flip load_smoothing_ceiling_enabled = false -> even already-deferred task claims immediately AND durable rollups record would_defer.
	fx.Exec(t, `UPDATE workspace SET settings = '{"load_smoothing_ceiling_enabled":false}'::jsonb WHERE id = $1`, workspaceID)
	claimed, outcome, err = svc.claimTaskOutcome(ctx, util.MustParseUUID(openaiAgentID), util.MustParseUUID(runtimeID), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil || outcome != claimOutcomeClaimed || claimed == nil || util.UUIDToString(claimed.ID) != t1 {
		t.Fatalf("disabled claim = (%v, %s, %v), want task %s claimed", claimed, outcome, err, t1)
	}

	rows, err := queries.ListLoadSmoothingRollups(ctx, db.ListLoadSmoothingRollupsParams{
		WorkspaceID: util.MustParseUUID(workspaceID),
		Since:       pgtype.Timestamptz{Time: time.Now().UTC().Add(-2 * time.Hour), Valid: true},
	})
	if err != nil || len(rows) != 1 || rows[0].Deferred != 1 || rows[0].WouldDefer != 1 {
		t.Fatalf("rollups = (%+v, %v), want deferred=1, would_defer=1", rows, err)
	}
}

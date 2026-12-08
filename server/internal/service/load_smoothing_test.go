package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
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

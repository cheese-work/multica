package handler

import (
	"context"
	"math"
	"net/http"
	"testing"

	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestReportTaskUsagePersistsEstimatedTicksAndGuardsFinality(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	var agentID, runtimeID string
	dbfx.QueryRow(t, `
		SELECT id, runtime_id FROM agent
		WHERE workspace_id = $1 AND runtime_id IS NOT NULL
		LIMIT 1
	`, testWorkspaceID).Scan(&agentID, &runtimeID)

	issueID := dbfx.Issue(t, "estimated cost persistence and finality guard")
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"issue_id":     issueID,
		"runtime_id":   runtimeID,
		"status":       "completed",
		"started_at":   testutil.Raw("now() - interval '2 minutes'"),
		"completed_at": testutil.Raw("now() - interval '1 minute'"),
	})

	metricsCollector := obsmetrics.NewBusinessMetrics()
	h := *testHandler
	h.TaskService = service.NewTaskService(h.Queries, testPool, h.Hub, h.Bus)
	h.TaskService.Metrics = metricsCollector

	postUsage := func(body map[string]any, wantStatus int) {
		t.Helper()
		req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/usage", body), "taskId", taskID)
		testutil.Call(t, h.ReportTaskUsage, req).Want(wantStatus)
	}

	// 1. Mid-run snapshot records lower-bound est ticks + cost_basis=incomplete + usage_final=false.
	postUsage(map[string]any{
		"snapshot": true,
		"usage": []map[string]any{{
			"provider":           "claude",
			"model":              "claude-opus-5-5",
			"input_tokens":       50_000,
			"output_tokens":      10_000,
			"cache_read_tokens":  0,
			"cache_write_tokens": 200_000,
		}},
	}, http.StatusOK)

	rows, err := h.Queries.GetTaskUsage(ctx, parseUUID(taskID))
	if err != nil || len(rows) != 1 {
		t.Fatalf("GetTaskUsage after snapshot: len=%d err=%v", len(rows), err)
	}
	if rows[0].UsageFinal || rows[0].CostBasis.String != "incomplete" || rows[0].CostUsdTicks.Valid || !rows[0].CostUsdEstTicks.Valid {
		t.Fatalf("snapshot row = %+v; want usage_final=false, cost_basis=incomplete, est_ticks valid, cost_usd_ticks NULL", rows[0])
	}

	// 2. Final terminal report overwrites snapshot with 1h cache-write split ($6.50),
	//    sets usage_final=true and cost_basis=estimated, keeping cost_usd_ticks NULL.
	postUsage(map[string]any{
		"snapshot": false,
		"usage": []map[string]any{
			{
				"provider":              "claude",
				"model":                 "claude-opus-5-5",
				"input_tokens":          0,
				"output_tokens":         0,
				"cache_read_tokens":     0,
				"cache_write_tokens":    1_000_000,
				"cache_write_1h_tokens": 500_000,
			},
			{
				"provider":       "grok",
				"model":          "grok-4.5",
				"input_tokens":   100_000,
				"output_tokens":  20_000,
				"cost_usd_ticks": 3_500_000_000, // $0.35 authoritative
			},
			{
				"provider":     "antigravity",
				"model":        "gemini-4-carbon-high",
				"input_tokens": 500_000, // cumulative >200K without tier -> must stay $4/M ($2.00) incomplete!
			},
			{
				"provider":      "custom",
				"model":         "unmapped-model-xyz",
				"input_tokens":  100_000,
				"output_tokens": 20_000,
			},
		},
	}, http.StatusOK)

	// 3. Out-of-order late snapshot MUST NOT overwrite usage_final=true row.
	postUsage(map[string]any{
		"snapshot": true,
		"usage": []map[string]any{{
			"provider":           "claude",
			"model":              "claude-opus-5-5",
			"cache_write_tokens": 100_000,
		}},
	}, http.StatusOK)

	// 4. Duplicate terminal replay is idempotent on DB AND Prometheus counters.
	postUsage(map[string]any{
		"snapshot": false,
		"usage": []map[string]any{{
			"provider":              "claude",
			"model":                 "claude-opus-5-5",
			"cache_write_tokens":    1_000_000,
			"cache_write_1h_tokens": 500_000,
		}},
	}, http.StatusOK)

	rows, err = h.Queries.GetTaskUsage(ctx, parseUUID(taskID))
	if err != nil || len(rows) != 4 {
		t.Fatalf("GetTaskUsage after terminal + late snapshot + replay: len=%d err=%v", len(rows), err)
	}
	byModel := map[string]int{}
	for i, r := range rows {
		byModel[r.Model] = i
	}

	opus := rows[byModel["claude-opus-5-5"]]
	if !opus.UsageFinal || opus.CacheWriteTokens != 1_000_000 || opus.CostBasis.String != "estimated" || opus.CostUsdTicks.Valid || opus.CostUsdEstTicks.Int64 != 65_000_000_000 {
		t.Fatalf("opus row = %+v; want final 1M cache_write, estimated, 65B est ticks, NULL cost_usd_ticks", opus)
	}

	grok := rows[byModel["grok-4.5"]]
	if !grok.UsageFinal || grok.CostBasis.String != "reconciled" || !grok.CostUsdTicks.Valid || grok.CostUsdTicks.Int64 != 3_500_000_000 || grok.CostUsdEstTicks.Valid {
		t.Fatalf("grok row = %+v; want reconciled 3.5B cost_usd_ticks and NULL est ticks", grok)
	}

	carbon := rows[byModel["gemini-4-carbon-high"]]
	if !carbon.UsageFinal || carbon.CostBasis.String != "incomplete" || carbon.CostUsdEstTicks.Int64 != 20_000_000_000 {
		t.Fatalf("carbon row = %+v; want incomplete $2.00 (20B ticks) lower bound without tier inference", carbon)
	}

	unmapped := rows[byModel["unmapped-model-xyz"]]
	if !unmapped.UsageFinal || unmapped.CostBasis.String != "incomplete" || unmapped.CostUsdTicks.Valid || unmapped.CostUsdEstTicks.Valid {
		t.Fatalf("unmapped row = %+v; want incomplete with NULL ticks (never 0)", unmapped)
	}

	// Verify Prometheus counter did NOT double-count opus on duplicate replay:
	// opus ($6.50) + grok ($0.35) + carbon ($2.00) = $8.85.
	fam := obsmetrics.GatherForTest(t, metricsCollector)["multica_llm_cost_usd_total"]
	if fam == nil {
		t.Fatal("multica_llm_cost_usd_total missing")
	}
	var metricUSD float64
	for _, sample := range fam.GetMetric() {
		if sample.GetCounter() != nil {
			metricUSD += sample.GetCounter().GetValue()
		}
	}
	if math.Abs(metricUSD-8.85) > 1e-6 {
		t.Fatalf("multica_llm_cost_usd_total = %v, want 8.85 (no duplicate replay double-count)", metricUSD)
	}
}

func TestGetIssueUsageAndRuntimeUsageConsistencyAndNoZeroConflation(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	var agentID, runtimeID string
	dbfx.QueryRow(t, `
		SELECT id, runtime_id FROM agent
		WHERE workspace_id = $1 AND runtime_id IS NOT NULL
		LIMIT 1
	`, testWorkspaceID).Scan(&agentID, &runtimeID)

	// Case 1: Issue with an unreported terminal run and 0 usage rows MUST return
	// cost_basis=incomplete and nil total_usd (NEVER $0!).
	unreportedIssueID := dbfx.Issue(t, "unreported run never zero usd")
	dbfx.Task(t, agentID, testutil.Cols{
		"issue_id":     unreportedIssueID,
		"runtime_id":   runtimeID,
		"status":       "completed",
		"started_at":   testutil.Raw("now() - interval '2 minutes'"),
		"completed_at": testutil.Raw("now() - interval '1 minute'"),
	})

	reqUnrep := newRequest(http.MethodGet, "/api/issues/"+unreportedIssueID+"/usage", nil)
	reqUnrep = withURLParam(reqUnrep, "id", unreportedIssueID)
	var gotUnrep struct {
		CostBasis       string   `json:"cost_basis"`
		TotalUSD        *float64 `json:"total_usd"`
		CostUSDEstTicks *int64   `json:"cost_usd_est_ticks"`
	}
	testutil.Call(t, testHandler.GetIssueUsage, reqUnrep).Want(http.StatusOK).JSON(&gotUnrep)
	if gotUnrep.CostBasis != "incomplete" || gotUnrep.TotalUSD != nil || gotUnrep.CostUSDEstTicks != nil {
		t.Fatalf("unreported issue usage = %+v; want incomplete with nil total_usd", gotUnrep)
	}

	// Case 2: Dedicated runtime + issue with gpt-6.1-terra ($0.55) + claude-opus-5-5 1h split ($5.20) = $5.75.
	dedicatedRuntimeID := dbfx.Insert(t, "agent_runtime", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"owner_id":     testUserID,
		"name":         "est-cost-runtime",
		"runtime_mode": "local",
		"provider":     "codex",
		"status":       "online",
		"device_info":  "test",
		"visibility":   "public",
	})
	dedicatedAgentID := createHandlerTestAgent(t, "EstCostConsistencyAgent", []byte("[]"))
	_, err := testPool.Exec(ctx, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, dedicatedRuntimeID, dedicatedAgentID)
	if err != nil {
		t.Fatalf("bind dedicated runtime: %v", err)
	}

	pricedIssueID := dbfx.Issue(t, "priced issue and runtime consistency")
	t1 := dbfx.Task(t, dedicatedAgentID, testutil.Cols{
		"issue_id":     pricedIssueID,
		"runtime_id":   dedicatedRuntimeID,
		"status":       "completed",
		"started_at":   testutil.Raw("now() - interval '2 minutes'"),
		"completed_at": testutil.Raw("now() - interval '1 minute'"),
	})
	t2 := dbfx.Task(t, dedicatedAgentID, testutil.Cols{
		"issue_id":     pricedIssueID,
		"runtime_id":   dedicatedRuntimeID,
		"status":       "completed",
		"started_at":   testutil.Raw("now() - interval '2 minutes'"),
		"completed_at": testutil.Raw("now() - interval '1 minute'"),
	})

	for _, call := range []struct {
		taskID string
		usage  map[string]any
	}{
		{
			taskID: t1,
			usage: map[string]any{
				"provider":           "codex",
				"model":              "gpt-6.1-terra",
				"input_tokens":       200_000,
				"output_tokens":      40_000,
				"cache_read_tokens":  1_000_000,
				"cache_write_tokens": 80_000,
			},
		},
		{
			taskID: t2,
			usage: map[string]any{
				"provider":              "claude",
				"model":                 "claude-opus-5-5",
				"input_tokens":          100_000,
				"output_tokens":         50_000,
				"cache_read_tokens":     2_000_000,
				"cache_write_tokens":    500_000,
				"cache_write_1h_tokens": 300_000,
			},
		},
	} {
		req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+call.taskID+"/usage", map[string]any{
			"snapshot": false,
			"usage":    []map[string]any{call.usage},
		}), "taskId", call.taskID)
		testutil.Call(t, testHandler.ReportTaskUsage, req).Want(http.StatusOK)
	}

	if _, err := testPool.Exec(ctx, `SELECT rollup_task_usage_hourly_window(now() - interval '2 hours', now() + interval '1 hour')`); err != nil {
		t.Fatalf("rollup_task_usage_hourly_window: %v", err)
	}

	reqIssue := newRequest(http.MethodGet, "/api/issues/"+pricedIssueID+"/usage", nil)
	reqIssue = withURLParam(reqIssue, "id", pricedIssueID)
	var issueResp struct {
		CostBasis       string                     `json:"cost_basis"`
		TotalUSD        *float64                   `json:"total_usd"`
		CostUSDEstTicks *int64                     `json:"cost_usd_est_ticks"`
		Models          []IssueUsageModelBreakdown `json:"models"`
	}
	testutil.Call(t, testHandler.GetIssueUsage, reqIssue).Want(http.StatusOK).JSON(&issueResp)
	if issueResp.CostBasis != "estimated" || issueResp.TotalUSD == nil || math.Abs(*issueResp.TotalUSD-5.75) > 1e-9 || len(issueResp.Models) != 2 {
		t.Fatalf("issue usage = %+v; want estimated $5.75 across 2 models", issueResp)
	}

	reqRT := newRequest(http.MethodGet, "/api/runtimes/"+dedicatedRuntimeID+"/usage?days=7&tz=UTC", nil)
	reqRT = withURLParam(reqRT, "runtimeId", dedicatedRuntimeID)
	var rtResp []RuntimeUsageResponse
	testutil.Call(t, testHandler.GetRuntimeUsage, reqRT).Want(http.StatusOK).JSON(&rtResp)
	if len(rtResp) != 2 {
		t.Fatalf("runtime usage rows = %d, want 2: %+v", len(rtResp), rtResp)
	}
	var rtSum float64
	for _, r := range rtResp {
		if r.CostBasis != "estimated" || r.TotalUSD == nil {
			t.Fatalf("runtime usage row = %+v; want estimated non-nil TotalUSD", r)
		}
		rtSum += *r.TotalUSD
	}
	if math.Abs(rtSum-*issueResp.TotalUSD) > 1e-9 {
		t.Fatalf("runtime total USD %.10f != issue total USD %.10f", rtSum, *issueResp.TotalUSD)
	}
}

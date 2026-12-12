package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestIssueResumeDecision(t *testing.T) {
	t.Parallel()

	warm := issueResumeInput{
		HasPriorSession: true,
		SameRuntime:     true,
		TaintInherited:  true,
	}

	cases := []struct {
		name       string
		in         issueResumeInput
		wantResume bool
		wantReason string
	}{
		{
			name:       "resumed warm session",
			in:         warm,
			wantResume: true,
			wantReason: issueResumeReasonResumed,
		},
		{
			name:       "force_fresh takes precedence over prior session",
			in:         issueResumeInput{ForceFresh: true, HasPriorSession: true, SameRuntime: true, TaintInherited: true},
			wantResume: false,
			wantReason: issueResumeReasonForceFresh,
		},
		{
			name:       "no_prior_session",
			in:         issueResumeInput{HasPriorSession: false},
			wantResume: false,
			wantReason: issueResumeReasonNoPriorSession,
		},
		{
			name:       "runtime_mismatch",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: false, TaintInherited: true},
			wantResume: false,
			wantReason: issueResumeReasonRuntimeMismatch,
		},
		{
			name:       "claude_cache_ttl",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: true, ClaudeCacheStale: true, TaintInherited: true},
			wantResume: false,
			wantReason: issueResumeReasonClaudeCacheTTL,
		},
		{
			name:       "model_cache_ttl",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: true, ModelCacheStale: true, TaintInherited: true},
			wantResume: false,
			wantReason: issueResumeReasonModelCacheTTL,
		},
		{
			name:       "runtime_mismatch takes precedence over model_cache_ttl",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: false, ModelCacheStale: true, LeaderTooLarge: true, TaintInherited: false},
			wantResume: false,
			wantReason: issueResumeReasonRuntimeMismatch,
		},
		{
			name:       "model_cache_ttl takes precedence over leader_too_large and taint",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: true, ModelCacheStale: true, LeaderTooLarge: true, TaintInherited: false},
			wantResume: false,
			wantReason: issueResumeReasonModelCacheTTL,
		},
		{
			name:       "leader_too_large",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: true, LeaderTooLarge: true, TaintInherited: true},
			wantResume: false,
			wantReason: issueResumeReasonLeaderTooLarge,
		},
		{
			name:       "taint_refused",
			in:         issueResumeInput{HasPriorSession: true, SameRuntime: true, TaintInherited: false},
			wantResume: false,
			wantReason: issueResumeReasonTaintRefused,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotResume, gotReason := issueResumeDecision(tc.in)
			if gotResume != tc.wantResume || gotReason != tc.wantReason {
				t.Fatalf("issueResumeDecision(%+v) = (%v, %q), want (%v, %q)", tc.in, gotResume, gotReason, tc.wantResume, tc.wantReason)
			}
		})
	}
}

func TestIssueStepChanged(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		prior pgtype.Text
		cur   string
		want  bool
	}{
		{name: "step changed across workflow steps", prior: pgtype.Text{String: "todo", Valid: true}, cur: "in_progress", want: true},
		{name: "same step", prior: pgtype.Text{String: "in_progress", Valid: true}, cur: "in_progress", want: false},
		{name: "null prior step", prior: pgtype.Text{}, cur: "in_progress", want: false},
		{name: "empty prior step", prior: pgtype.Text{String: "", Valid: true}, cur: "in_progress", want: false},
		{name: "empty current step", prior: pgtype.Text{String: "todo", Valid: true}, cur: "", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := issueStepChanged(tc.prior, tc.cur); got != tc.want {
				t.Fatalf("issueStepChanged(%+v, %q) = %v, want %v", tc.prior, tc.cur, got, tc.want)
			}
		})
	}
}

func issueClaimResumeCounterValue(t *testing.T, m *obsmetrics.BusinessMetrics, reason, stepChanged string) float64 {
	t.Helper()
	fam := obsmetrics.GatherForTest(t, m)["multica_issue_claim_resume_total"]
	if fam == nil {
		t.Fatal("multica_issue_claim_resume_total metric family missing")
	}
	for _, metric := range fam.Metric {
		if labelValue(metric, "reason") == reason && labelValue(metric, "step_changed") == stepChanged {
			return metric.GetCounter().GetValue()
		}
	}
	t.Fatalf("series reason=%q step_changed=%q not found", reason, stepChanged)
	return 0
}

func labelValue(metric *dto.Metric, name string) string {
	for _, l := range metric.Label {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func claimIssueTaskWithMetrics(t *testing.T, m *obsmetrics.BusinessMetrics, runtimeID string) claimCommentTaskResp {
	t.Helper()
	h := *testHandler
	h.Metrics = m
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil)
	req = withURLParam(req, "runtimeId", runtimeID)
	w := testutil.Call(t, h.ClaimTaskByRuntime, req).Want(http.StatusOK)
	var resp claimCommentTaskResp
	w.JSON(&resp)
	if resp.Task == nil {
		t.Fatalf("expected a claimed task, got nil: %s", w.Body.String())
	}
	return resp
}

func assertStoredResumeDecision(t *testing.T, taskID, wantReason string, wantStepChanged bool) {
	t.Helper()
	var reason *string
	var stepChanged *bool
	if err := testPool.QueryRow(context.Background(),
		`SELECT session_resume_reason, session_resume_step_changed FROM agent_task_queue WHERE id = $1`, taskID,
	).Scan(&reason, &stepChanged); err != nil {
		t.Fatalf("read stored resume decision: %v", err)
	}
	if reason == nil || *reason != wantReason || stepChanged == nil || *stepChanged != wantStepChanged {
		t.Errorf("stored resume decision = %v/%v, want %q/%v", reason, stepChanged, wantReason, wantStepChanged)
	}
}

func TestClaimTaskByRuntime_IssueResumeAcrossWorkflowSteps(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	t.Run("step changed, same agent, warm resumes and records step_changed=true", func(t *testing.T) {
		ctx := context.Background()
		runtimeID := createClaimReclaimRuntime(t, ctx, "Resume step change runtime")
		agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Resume step change agent")

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "todo",
			"session_id":    "ses-warm-step-1",
			"work_dir":      "/tmp/resume-step-workdir",
			"started_at":    testutil.Raw("now() - interval '15 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '10 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtimeID)
		if resp.Task.PriorSessionID != "ses-warm-step-1" {
			t.Fatalf("prior_session_id = %q, want ses-warm-step-1", resp.Task.PriorSessionID)
		}
		if resp.Task.PriorWorkDir != "/tmp/resume-step-workdir" {
			t.Errorf("prior_work_dir = %q, want /tmp/resume-step-workdir", resp.Task.PriorWorkDir)
		}
		if got := issueClaimResumeCounterValue(t, m, "resumed", "true"); got != 1 {
			t.Errorf("resumed step_changed=true = %v, want 1", got)
		}
		assertStoredResumeDecision(t, resp.Task.ID, "resumed", true)
	})

	t.Run("different agent on next step stays isolated and records no_prior_session", func(t *testing.T) {
		ctx := context.Background()
		runtimeID := createClaimReclaimRuntime(t, ctx, "Resume agent switch runtime")
		agentA, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Resume agent A")
		agentB, _ := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Resume agent B")

		dbfx.Task(t, agentA, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-agent-a",
			"work_dir":      "/tmp/agent-a-workdir",
			"started_at":    testutil.Raw("now() - interval '10 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '5 minutes'"),
		})
		dbfx.Task(t, agentB, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "agent_review",
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtimeID)
		if resp.Task.PriorSessionID != "" {
			t.Fatalf("prior_session_id = %q, want empty for different agent", resp.Task.PriorSessionID)
		}
		if got := issueClaimResumeCounterValue(t, m, "no_prior_session", "false"); got != 1 {
			t.Errorf("no_prior_session step_changed=false = %v, want 1", got)
		}
	})

	t.Run("step changed, claude idle past TTL starts fresh and records claude_cache_ttl", func(t *testing.T) {
		ctx := context.Background()
		runtimeID := createClaimReclaimRuntime(t, ctx, "Resume stale claude runtime")
		agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Resume stale claude agent")
		if _, err := testPool.Exec(ctx, `UPDATE agent_runtime SET provider = 'claude' WHERE id = $1`, runtimeID); err != nil {
			t.Fatalf("set provider: %v", err)
		}

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-stale-claude",
			"work_dir":      "/tmp/stale-claude-workdir",
			"started_at":    testutil.Raw("now() - interval '61 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '56 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "todo",
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtimeID)
		if resp.Task.PriorSessionID != "" {
			t.Fatalf("prior_session_id = %q, want empty for stale claude session", resp.Task.PriorSessionID)
		}
		if resp.Task.PriorWorkDir != "/tmp/stale-claude-workdir" {
			t.Errorf("prior_work_dir = %q, want /tmp/stale-claude-workdir", resp.Task.PriorWorkDir)
		}
		if got := issueClaimResumeCounterValue(t, m, "claude_cache_ttl", "true"); got != 1 {
			t.Errorf("claude_cache_ttl step_changed=true = %v, want 1", got)
		}
		assertStoredResumeDecision(t, resp.Task.ID, "claude_cache_ttl", true)
	})

	t.Run("force_fresh_session starts fresh and records force_fresh", func(t *testing.T) {
		ctx := context.Background()
		runtimeID := createClaimReclaimRuntime(t, ctx, "Resume force fresh runtime")
		agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Resume force fresh agent")

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-before-fresh",
			"work_dir":      "/tmp/fresh-workdir",
			"started_at":    testutil.Raw("now() - interval '10 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '5 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":          runtimeID,
			"issue_id":            issueID,
			"status":              "queued",
			"workflow_step":       "in_progress",
			"force_fresh_session": true,
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtimeID)
		if resp.Task.PriorSessionID != "" {
			t.Fatalf("prior_session_id = %q, want empty when force_fresh_session=true", resp.Task.PriorSessionID)
		}
		if got := issueClaimResumeCounterValue(t, m, "force_fresh", "false"); got != 1 {
			t.Errorf("force_fresh step_changed=false = %v, want 1", got)
		}
	})

	t.Run("runtime mismatch starts fresh and records runtime_mismatch", func(t *testing.T) {
		ctx := context.Background()
		runtime1 := createClaimReclaimRuntime(t, ctx, "Resume runtime 1")
		runtime2 := createClaimReclaimRuntime(t, ctx, "Resume runtime 2")
		agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtime2, "Resume runtime mismatch agent")

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtime1,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "todo",
			"session_id":    "ses-other-runtime",
			"work_dir":      "/tmp/other-runtime-workdir",
			"started_at":    testutil.Raw("now() - interval '10 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '5 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtime2,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtime2)
		if resp.Task.PriorSessionID != "" {
			t.Fatalf("prior_session_id = %q, want empty on runtime mismatch", resp.Task.PriorSessionID)
		}
		if resp.Task.PriorWorkDir != "/tmp/other-runtime-workdir" {
			t.Errorf("prior_work_dir = %q, want /tmp/other-runtime-workdir", resp.Task.PriorWorkDir)
		}
		if got := issueClaimResumeCounterValue(t, m, "runtime_mismatch", "true"); got != 1 {
			t.Errorf("runtime_mismatch step_changed=true = %v, want 1", got)
		}
	})
}

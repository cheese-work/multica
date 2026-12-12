package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestStaleSessionForClaim(t *testing.T) {
	now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: now.Add(-d), Valid: true}
	}

	const (
		x99CodexRT = "bc0835c7-a25d-4a16-a3bc-e2921d092ed9"
		x99AgyRT   = "ad21b263-a072-4a93-a336-60b789180a0e"
		e5CodexRT  = "776f640b-8822-48d8-9122-df3e8d3548ad"
	)

	canaryMap, err := json.Marshal(map[string]int64{
		x99AgyRT + "/antigravity/gemini-4-neon-high":   55,
		x99AgyRT + "/antigravity/gemini-4-carbon-high": 55,
		x99CodexRT + "/codex/gpt-6-luna":               55,
		x99CodexRT + "/codex/gpt-6-disabled":           0,
		x99AgyRT + "/claude/claude-opus-5-5":           5,
	})
	if err != nil {
		t.Fatalf("marshal canary map: %v", err)
	}

	t.Run("claude defaults and overrides ignore model map", func(t *testing.T) {
		t.Setenv(staleSessionModelTTLMapEnv, string(canaryMap))

		if claudeStale, modelStale := staleSessionForClaim(x99AgyRT, "claude", "claude-opus-5-5", ts(54*time.Minute), ts(60*time.Minute), now); claudeStale || modelStale {
			t.Fatalf("54m claude got (%v, %v), want (false, false)", claudeStale, modelStale)
		}
		if claudeStale, modelStale := staleSessionForClaim(x99AgyRT, "claude", "claude-opus-5-5", ts(55*time.Minute), ts(60*time.Minute), now); !claudeStale || modelStale {
			t.Fatalf("55m claude boundary got (%v, %v), want (true, false)", claudeStale, modelStale)
		}

		t.Setenv(staleSessionMinutesEnv, "10")
		if claudeStale, modelStale := staleSessionForClaim(x99AgyRT, "claude", "claude-opus-5-5", ts(10*time.Minute), ts(20*time.Minute), now); !claudeStale || modelStale {
			t.Fatalf("10m claude override got (%v, %v), want (true, false)", claudeStale, modelStale)
		}
	})

	t.Run("non-claude disabled by default even with global env set", func(t *testing.T) {
		t.Setenv(staleSessionMinutesEnv, "1")
		t.Setenv(staleSessionModelTTLMapEnv, "")

		for _, tc := range []struct {
			rt, provider, model string
		}{
			{x99CodexRT, "codex", "gpt-6-luna"},
			{x99CodexRT, "codex", "gpt-6.1-sol"},
			{x99AgyRT, "antigravity", "gemini-4-neon-high"},
			{x99AgyRT, "antigravity", "gemini-4-hydrogen-high"},
		} {
			if claudeStale, modelStale := staleSessionForClaim(tc.rt, tc.provider, tc.model, ts(3*time.Hour), ts(4*time.Hour), now); claudeStale || modelStale {
				t.Fatalf("%s/%s/%s got (%v, %v), want (false, false)", tc.rt, tc.provider, tc.model, claudeStale, modelStale)
			}
		}
	})

	t.Run("exact tuple match, exact boundary, fallback timestamp, and untouched models/runtimes", func(t *testing.T) {
		t.Setenv(staleSessionModelTTLMapEnv, string(canaryMap))

		// Just under 55m stays warm.
		if claudeStale, modelStale := staleSessionForClaim(x99CodexRT, "codex", "gpt-6-luna", ts(55*time.Minute-time.Second), ts(65*time.Minute), now); claudeStale || modelStale {
			t.Fatalf("54m59s luna got (%v, %v), want (false, false)", claudeStale, modelStale)
		}
		// Exact 55m boundary expires.
		if claudeStale, modelStale := staleSessionForClaim(x99CodexRT, "codex", "gpt-6-luna", ts(55*time.Minute), ts(65*time.Minute), now); claudeStale || !modelStale {
			t.Fatalf("55m0s luna boundary got (%v, %v), want (false, true)", claudeStale, modelStale)
		}
		// Missing completed_at falls back to started_at.
		if claudeStale, modelStale := staleSessionForClaim(x99AgyRT, "antigravity", "gemini-4-neon-high", pgtype.Timestamptz{}, ts(55*time.Minute), now); claudeStale || !modelStale {
			t.Fatalf("started_at fallback got (%v, %v), want (false, true)", claudeStale, modelStale)
		}
		// Missing both timestamps never expires.
		if claudeStale, modelStale := staleSessionForClaim(x99AgyRT, "antigravity", "gemini-4-neon-high", pgtype.Timestamptz{}, pgtype.Timestamptz{}, now); claudeStale || modelStale {
			t.Fatalf("invalid timestamps got (%v, %v), want (false, false)", claudeStale, modelStale)
		}
		// Explicit 0, Sol, Hydrogen, E5 runtime, and suffix variations stay off.
		for _, tc := range []struct {
			rt, provider, model string
		}{
			{x99CodexRT, "codex", "gpt-6-disabled"},
			{x99CodexRT, "codex", "gpt-6.1-sol"},
			{x99CodexRT, "codex", "gpt-6-luna-fast"},
			{x99AgyRT, "antigravity", "gemini-4-hydrogen-high"},
			{e5CodexRT, "codex", "gpt-6-luna"},
		} {
			if claudeStale, modelStale := staleSessionForClaim(tc.rt, tc.provider, tc.model, ts(3*time.Hour), ts(4*time.Hour), now); claudeStale || modelStale {
				t.Fatalf("untouched tuple %s/%s/%s got (%v, %v), want (false, false)", tc.rt, tc.provider, tc.model, claudeStale, modelStale)
			}
		}
	})

	t.Run("negative and malformed maps disable non-claude activation with diagnostic", func(t *testing.T) {
		badPayloads := []struct {
			name string
			raw  string
		}{
			{name: "malformed json", raw: "{not-json"},
			{name: "negative entry disables whole map", raw: `{"` + x99CodexRT + `/codex/gpt-6-luna":55,"` + x99AgyRT + `/antigravity/gemini-4-neon-high":-5}`},
			{name: "string minutes", raw: `{"` + x99CodexRT + `/codex/gpt-6-luna":"55"}`},
			{name: "float minutes", raw: `{"` + x99CodexRT + `/codex/gpt-6-luna":55.5}`},
			{name: "null minutes", raw: `{"` + x99CodexRT + `/codex/gpt-6-luna":null}`},
			{name: "wildcard key", raw: `{"` + x99CodexRT + `/codex/*":55}`},
			{name: "missing model segment", raw: `{"` + x99CodexRT + `/codex":55}`},
			{name: "empty model segment", raw: `{"` + x99CodexRT + `/codex/":55}`},
		}

		for _, tc := range badPayloads {
			t.Run(tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
				defer slog.SetDefault(prev)

				t.Setenv(staleSessionModelTTLMapEnv, tc.raw)
				claudeStale, modelStale := staleSessionForClaim(x99CodexRT, "codex", "gpt-6-luna", ts(3*time.Hour), ts(4*time.Hour), now)
				if claudeStale || modelStale {
					t.Fatalf("%s got (%v, %v), want (false, false)", tc.name, claudeStale, modelStale)
				}
				if !strings.Contains(buf.String(), staleSessionModelTTLMapEnv) {
					t.Fatalf("expected diagnostic log naming %s, got %q", staleSessionModelTTLMapEnv, buf.String())
				}
			})
		}
	})
}

type failingTaintTxStarter struct{ err error }

func (f failingTaintTxStarter) Begin(context.Context) (pgx.Tx, error) {
	return nil, f.err
}

func TestClaimTaskByRuntime_ModelStaleSessionTTL(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	t.Run("resolved preset model overrides agent row model and survives snapshot failure", func(t *testing.T) {
		agentID, _, runtimeID, daemonID := presetAgent(t, "codex", "gpt-6.1-sol", "high")
		issueID := dbfx.Issue(t, "Stale model map issue", testutil.Cols{
			"assignee_type": "agent",
			"assignee_id":   agentID,
			"status":        "in_progress",
		})
		addPreset(t, agentID, "luna", presetSpec{model: sp("gpt-6-luna"), isDefault: true})

		t.Setenv(staleSessionModelTTLMapEnv, `{"`+runtimeID+`/codex/gpt-6-luna":55}`)

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "todo",
			"session_id":    "ses-luna-stale",
			"work_dir":      "/tmp/luna-stale-workdir",
			"started_at":    testutil.Raw("now() - interval '61 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '56 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		// Fail snapshot write so resp.ClaimedModel stays nil while in-memory preset.Settings.Model still drives TTL.
		m := obsmetrics.NewBusinessMetrics()
		claimed := claimWithFailingSnapshotAndMetrics(t, m, runtimeID, daemonID)
		if claimed.ClaimedModel != nil {
			t.Fatalf("claimed_model = %v, want nil on snapshot failure", *claimed.ClaimedModel)
		}
		if claimed.PriorSessionID != "" {
			t.Fatalf("prior_session_id = %q, want empty when resolved preset model expired TTL", claimed.PriorSessionID)
		}
		if claimed.PriorWorkDir != "/tmp/luna-stale-workdir" {
			t.Errorf("prior_work_dir = %q, want /tmp/luna-stale-workdir", claimed.PriorWorkDir)
		}
		if got := issueClaimResumeCounterValue(t, m, "model_cache_ttl", "true"); got != 1 {
			t.Errorf("model_cache_ttl step_changed=true = %v, want 1", got)
		}
	})

	t.Run("agent row model in map stays warm when resolved preset model is not in map", func(t *testing.T) {
		agentID, _, runtimeID, _ := presetAgent(t, "codex", "gpt-6-luna", "high")
		issueID := dbfx.Issue(t, "Sol preset keeps session warm", testutil.Cols{
			"assignee_type": "agent",
			"assignee_id":   agentID,
			"status":        "in_progress",
		})
		addPreset(t, agentID, "sol", presetSpec{model: sp("gpt-6.1-sol"), isDefault: true})

		t.Setenv(staleSessionModelTTLMapEnv, `{"`+runtimeID+`/codex/gpt-6-luna":55}`)

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-sol-warm",
			"work_dir":      "/tmp/sol-warm-workdir",
			"started_at":    testutil.Raw("now() - interval '90 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '80 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtimeID)
		if resp.Task.PriorSessionID != "ses-sol-warm" {
			t.Fatalf("prior_session_id = %q, want ses-sol-warm", resp.Task.PriorSessionID)
		}
		if got := issueClaimResumeCounterValue(t, m, "resumed", "false"); got != 1 {
			t.Errorf("resumed step_changed=false = %v, want 1", got)
		}
	})

	t.Run("other runtime untouched even for configured model", func(t *testing.T) {
		ctx := context.Background()
		agentID, _, runtimeID, _ := presetAgent(t, "codex", "gpt-6-luna", "high")
		otherRT := createClaimReclaimRuntime(t, ctx, "Other runtime")
		issueID := dbfx.Issue(t, "Other runtime untouched", testutil.Cols{
			"assignee_type": "agent",
			"assignee_id":   agentID,
			"status":        "in_progress",
		})

		t.Setenv(staleSessionModelTTLMapEnv, `{"`+otherRT+`/codex/gpt-6-luna":55}`)

		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-other-rt-warm",
			"work_dir":      "/tmp/other-rt-workdir",
			"started_at":    testutil.Raw("now() - interval '2 hours'"),
			"completed_at":  testutil.Raw("now() - interval '90 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		m := obsmetrics.NewBusinessMetrics()
		resp := claimIssueTaskWithMetrics(t, m, runtimeID)
		if resp.Task.PriorSessionID != "ses-other-rt-warm" {
			t.Fatalf("prior_session_id = %q, want ses-other-rt-warm", resp.Task.PriorSessionID)
		}
	})

	t.Run("manual rerun and chat stay untouched when model tuple is configured", func(t *testing.T) {
		ctx := context.Background()
		agentID, chatSessionID, runtimeID, daemonID := presetAgent(t, "codex", "gpt-6-luna", "high")
		t.Setenv(staleSessionModelTTLMapEnv, `{"`+runtimeID+`/codex/gpt-6-luna":1}`)

		// 1. Manual rerun keeps PriorSessionID even past 1m TTL.
		issueID := dbfx.Issue(t, "Manual rerun untouched", testutil.Cols{
			"assignee_type": "agent",
			"assignee_id":   agentID,
			"status":        "in_progress",
		})
		srcTaskID := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-manual-rerun",
			"work_dir":      "/tmp/manual-rerun-workdir",
			"started_at":    testutil.Raw("now() - interval '30 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '20 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":       runtimeID,
			"issue_id":         issueID,
			"status":           "queued",
			"workflow_step":    "in_progress",
			"rerun_of_task_id": srcTaskID,
		})
		rerunResp := claimIssueTaskWithMetrics(t, obsmetrics.NewBusinessMetrics(), runtimeID)
		if rerunResp.Task.PriorSessionID != "ses-manual-rerun" {
			t.Fatalf("manual rerun prior_session_id = %q, want ses-manual-rerun", rerunResp.Task.PriorSessionID)
		}

		// 2. Chat session keeps PriorSessionID even past 1m TTL.
		dbfx.Exec(t, `UPDATE chat_session SET runtime_id = $1, session_id = 'ses-chat-warm', work_dir = '/tmp/chat-warm' WHERE id = $2`, runtimeID, chatSessionID)
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": chatSessionID,
			"status":          "completed",
			"session_id":      "ses-chat-warm",
			"work_dir":        "/tmp/chat-warm",
			"started_at":      testutil.Raw("now() - interval '30 minutes'"),
			"completed_at":    testutil.Raw("now() - interval '20 minutes'"),
		})
		sendDirectChat(t, ctx, agentID, chatSessionID, "follow up")
		chatClaimed := claimForkTask(t, runtimeID, daemonID)
		if chatClaimed.PriorSessionID != "ses-chat-warm" {
			t.Fatalf("chat prior_session_id = %q, want ses-chat-warm", chatClaimed.PriorSessionID)
		}
	})

	t.Run("taint check runs when within TTL and is skipped when expired", func(t *testing.T) {
		agentID, _, runtimeID, _ := presetAgent(t, "antigravity", "gemini-4-neon-high", "high")
		issueID := dbfx.Issue(t, "Taint and TTL", testutil.Cols{
			"assignee_type": "agent",
			"assignee_id":   agentID,
			"status":        "in_progress",
		})
		t.Setenv(staleSessionModelTTLMapEnv, `{"`+runtimeID+`/antigravity/gemini-4-neon-high":55}`)

		// Case 1: fresh within TTL, taint inheritance fails -> taint_refused.
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-neon-taint",
			"work_dir":      "/tmp/neon-taint-workdir",
			"taint_ids":     []string{"t-prior"},
			"started_at":    testutil.Raw("now() - interval '15 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '10 minutes'"),
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		h := *testHandler
		m := obsmetrics.NewBusinessMetrics()
		h.Metrics = m
		h.TxStarter = failingTaintTxStarter{err: errors.New("taint tx failed")}
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil)
		req = withURLParam(req, "runtimeId", runtimeID)
		var resp claimCommentTaskResp
		testutil.Call(t, h.ClaimTaskByRuntime, req).Want(http.StatusOK).JSON(&resp)
		if resp.Task == nil || resp.Task.PriorSessionID != "" {
			t.Fatalf("expected empty prior_session_id on taint refusal, got %+v", resp.Task)
		}
		if got := issueClaimResumeCounterValue(t, m, "taint_refused", "false"); got != 1 {
			t.Errorf("taint_refused = %v, want 1", got)
		}

		// Case 2: expired past TTL on a tainted prior session -> TTL wins, session is not adopted, taint is not inherited.
		issueID2 := dbfx.Issue(t, "Taint and TTL expired", testutil.Cols{
			"assignee_type": "agent",
			"assignee_id":   agentID,
			"status":        "in_progress",
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID2,
			"status":        "completed",
			"workflow_step": "in_progress",
			"session_id":    "ses-neon-taint-expired",
			"work_dir":      "/tmp/neon-taint-expired-workdir",
			"taint_ids":     []string{"t-expired"},
			"started_at":    testutil.Raw("now() - interval '70 minutes'"),
			"completed_at":  testutil.Raw("now() - interval '60 minutes'"),
		})
		queuedID := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":    runtimeID,
			"issue_id":      issueID2,
			"status":        "queued",
			"workflow_step": "in_progress",
		})

		m2 := obsmetrics.NewBusinessMetrics()
		resp2 := claimIssueTaskWithMetrics(t, m2, runtimeID)
		if resp2.Task.PriorSessionID != "" {
			t.Fatalf("prior_session_id = %q, want empty on expired tainted session", resp2.Task.PriorSessionID)
		}
		if resp2.Task.PriorWorkDir != "/tmp/neon-taint-expired-workdir" {
			t.Errorf("prior_work_dir = %q, want /tmp/neon-taint-expired-workdir", resp2.Task.PriorWorkDir)
		}
		if got := issueClaimResumeCounterValue(t, m2, "model_cache_ttl", "false"); got != 1 {
			t.Errorf("model_cache_ttl = %v, want 1", got)
		}
		var gotTaints []string
		dbfx.QueryRow(t, `SELECT taint_ids FROM agent_task_queue WHERE id = $1`, queuedID).Scan(&gotTaints)
		if len(gotTaints) != 0 {
			t.Errorf("expired fresh task inherited taints = %v, want none", gotTaints)
		}
	})
}

func claimWithFailingSnapshotAndMetrics(t *testing.T, m *obsmetrics.BusinessMetrics, runtimeID, daemonID string) AgentTaskResponse {
	t.Helper()
	h := *testHandler
	h.Metrics = m
	h.Queries = db.New(failSnapshotDB{testPool})
	request := newDaemonTokenRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil, testWorkspaceID, daemonID)
	request = withURLParam(request, "runtimeId", runtimeID)
	var response struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, h.ClaimTaskByRuntime, request).Want(http.StatusOK).JSON(&response)
	if response.Task == nil {
		t.Fatal("no task was claimed")
	}
	return *response.Task
}

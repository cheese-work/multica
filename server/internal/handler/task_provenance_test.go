package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func provText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func TestBuildTaskProvenance(t *testing.T) {
	rt := &db.AgentRuntime{Name: "Claude (example-host)", CustomName: provText("example-host"), DeviceInfo: "example-host.local"}

	t.Run("claimed preset run", func(t *testing.T) {
		task := db.AgentTaskQueue{
			PresetName: provText("Deep"), ClaimedModel: provText("claude-sonnet-5-5"),
			ClaimedThinkingLevel: provText("high"), ClaimedContextArgs: []byte(`["--ctx","200k"]`),
		}
		p := buildTaskProvenance(task, rt, nil)
		if *p.RuntimeName != "example-host" || *p.HostName != "example-host.local" || *p.Model != "claude-sonnet-5-5" ||
			p.PresetName != "Deep" || *p.ThinkingLevel != "high" || *p.ContextCap != "--ctx 200k" {
			t.Fatalf("unexpected provenance: %s", mustJSON(t, p))
		}
	})

	t.Run("session resume decision", func(t *testing.T) {
		hit := buildTaskProvenance(db.AgentTaskQueue{
			SessionResumeReason:      provText("resumed"),
			SessionResumeStepChanged: pgtype.Bool{Bool: true, Valid: true},
		}, rt, nil)
		if hit.SessionResume == nil || !hit.SessionResume.Reused || hit.SessionResume.Reason != "resumed" || !hit.SessionResume.StepChanged {
			t.Fatalf("resumed run must read as a reuse hit on a step change: %s", mustJSON(t, hit))
		}
		miss := buildTaskProvenance(db.AgentTaskQueue{SessionResumeReason: provText("claude_cache_ttl")}, rt, nil)
		if miss.SessionResume == nil || miss.SessionResume.Reused || miss.SessionResume.Reason != "claude_cache_ttl" || miss.SessionResume.StepChanged {
			t.Fatalf("stale session must read as a reuse miss: %s", mustJSON(t, miss))
		}
		if none := buildTaskProvenance(db.AgentTaskQueue{}, rt, nil); none.SessionResume != nil {
			t.Fatalf("unrecorded decision must stay null: %s", mustJSON(t, none))
		}
	})

	t.Run("applied wins over claimed once reported", func(t *testing.T) {
		task := db.AgentTaskQueue{
			ClaimedModel: provText("a"), AppliedModel: provText("b"), AppliedReportedAt: pgtype.Timestamptz{Valid: true},
		}
		if got := *buildTaskProvenance(task, rt, nil).Model; got != "b" {
			t.Fatalf("model = %q, want applied b", got)
		}
	})

	t.Run("legacy run: nulls and default preset", func(t *testing.T) {
		p := buildTaskProvenance(db.AgentTaskQueue{}, nil, nil)
		if p.PresetName != "default" || p.RuntimeName != nil || p.HostName != nil || p.Model != nil ||
			p.ThinkingLevel != nil || p.ContextCap != nil {
			t.Fatalf("legacy provenance must be nulls + default: %s", mustJSON(t, p))
		}
		if s := mustJSON(t, p); s != `{"runtime_name":null,"host_name":null,"model":null,"preset_name":"default","thinking_level":null,"context_cap":null,"session_resume":null}` {
			t.Fatalf("wire shape: %s", s)
		}
	})

	t.Run("legacy run falls back to the agent's model and thinking level", func(t *testing.T) {
		ag := &db.Agent{Model: provText("claude-opus-5-5"), ThinkingLevel: provText("medium")}
		p := buildTaskProvenance(db.AgentTaskQueue{}, rt, ag)
		if *p.Model != "claude-opus-5-5" || *p.ThinkingLevel != "medium" || p.PresetName != "default" {
			t.Fatalf("fallback: %s", mustJSON(t, p))
		}
		claimed := buildTaskProvenance(db.AgentTaskQueue{ClaimedModel: provText("x")}, rt, ag)
		if *claimed.Model != "x" {
			t.Fatalf("claimed must beat agent default: %s", mustJSON(t, claimed))
		}
	})

	t.Run("runtime falls back to registered name", func(t *testing.T) {
		p := buildTaskProvenance(db.AgentTaskQueue{}, &db.AgentRuntime{Name: "Codex (host-b)"}, nil)
		if *p.RuntimeName != "Codex (host-b)" || p.HostName != nil {
			t.Fatalf("unexpected: %s", mustJSON(t, p))
		}
	})
}

// TestTaskReadsExposeProvenance: both run-history reads carry provenance with
// the bound runtime's name and host, and a legacy run (nothing claimed) gets
// the agent's configured model as fallback and the "default" preset.
func TestTaskReadsExposeProvenance(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID := createHandlerTestAgent(t, "ProvenanceAgent", []byte("[]"))
	if _, err := testPool.Exec(ctx, `UPDATE agent SET model = 'current-agent-model' WHERE id = $1`, agentID); err != nil {
		t.Fatalf("set agent model: %v", err)
	}
	runtimeID := handlerTestRuntimeID(t)
	if _, err := testPool.Exec(ctx, `UPDATE agent_runtime SET custom_name = 'prov-box', device_info = 'prov-host.local' WHERE id = $1`, runtimeID); err != nil {
		t.Fatalf("set runtime: %v", err)
	}
	var issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, status, priority, creator_id, creator_type, number, position)
		VALUES ($1, 'provenance-issue', 'todo', 'medium', $2, 'member', 92779, 0)
		RETURNING id
	`, testWorkspaceID, testUserID).Scan(&issueID); err != nil {
		t.Fatalf("create issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })

	rich := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "completed",
		"claimed_model": "claude-sonnet-5-5", "preset_name": "Deep", "claimed_thinking_level": "high",
	})
	legacy := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "completed"})

	reads := map[string]func() []byte{
		"agent tasks": func() []byte {
			req := withURLParam(newRequest(http.MethodGet, "/api/agents/"+agentID+"/tasks", nil), "id", agentID)
			return testutil.Call(t, testHandler.ListAgentTasks, req).Want(http.StatusOK).Body.Bytes()
		},
		"issue runs": func() []byte {
			req := withURLParam(newRequest(http.MethodGet, "/api/issues/"+issueID+"/task-runs", nil), "id", issueID)
			return testutil.Call(t, testHandler.ListTasksByIssue, req).Want(http.StatusOK).Body.Bytes()
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			var rows []struct {
				ID         string          `json:"id"`
				Provenance json.RawMessage `json:"provenance"`
			}
			if err := json.Unmarshal(read(), &rows); err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, r := range rows {
				got[r.ID] = string(r.Provenance)
			}
			wantRich := `{"runtime_name":"prov-box","host_name":"prov-host.local","model":"claude-sonnet-5-5","preset_name":"Deep","thinking_level":"high","context_cap":null,"session_resume":null}`
			wantLegacy := `{"runtime_name":"prov-box","host_name":"prov-host.local","model":"current-agent-model","preset_name":"default","thinking_level":null,"context_cap":null,"session_resume":null}`
			if got[rich] != wantRich {
				t.Errorf("rich provenance = %s, want %s", got[rich], wantRich)
			}
			if got[legacy] != wantLegacy {
				t.Errorf("legacy provenance = %s, want %s", got[legacy], wantLegacy)
			}
		})
	}
}

// TestActiveTaskForIssueExposesProvenance covers the live-run read: a running
// task carries the same provenance object as run history.
func TestActiveTaskForIssueExposesProvenance(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID := createHandlerTestAgent(t, "ProvenanceLiveAgent", []byte("[]"))
	var issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, status, priority, creator_id, creator_type, number, position)
		VALUES ($1, 'provenance-live', 'todo', 'medium', $2, 'member', 92780, 0)
		RETURNING id
	`, testWorkspaceID, testUserID).Scan(&issueID); err != nil {
		t.Fatalf("create issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, issueID) })
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": handlerTestRuntimeID(t), "issue_id": issueID, "status": "running",
		"claimed_model": "claude-sonnet-5-5", "claimed_thinking_level": "high",
	})
	req := withURLParam(newRequest(http.MethodGet, "/api/issues/"+issueID+"/active-task", nil), "id", issueID)
	body := testutil.Call(t, testHandler.GetActiveTaskForIssue, req).Want(http.StatusOK).Body.Bytes()
	var out struct {
		Tasks []struct {
			ID         string `json:"id"`
			Provenance *struct {
				Model         *string `json:"model"`
				ThinkingLevel *string `json:"thinking_level"`
				PresetName    string  `json:"preset_name"`
			} `json:"provenance"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Tasks) != 1 || out.Tasks[0].ID != taskID || out.Tasks[0].Provenance == nil ||
		*out.Tasks[0].Provenance.Model != "claude-sonnet-5-5" || *out.Tasks[0].Provenance.ThinkingLevel != "high" ||
		out.Tasks[0].Provenance.PresetName != "default" {
		t.Fatalf("active task provenance: %s", body)
	}
}

// TestProvenanceWithheldFromRestrictedReaders: live events carry identifiers
// only and clients refetch the reads. This pins that the refetch itself
// withholds provenance for a run in a private project the reader cannot see,
// while a member who can see the project still gets it.
func TestProvenanceWithheldFromRestrictedReaders(t *testing.T) {
	f := newPrivateProjectFixture(t)
	agentID := seededHandlerTestAgent(t)
	autopilotID := dbfx.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    testWorkspaceID,
		"title":           f.marker + " provenance autopilot",
		"assignee_id":     agentID,
		"execution_mode":  "run_only",
		"project_id":      f.projectID,
		"created_by_type": "member",
		"created_by_id":   f.insider,
	})
	runID := dbfx.Insert(t, "autopilot_run", testutil.Cols{"autopilot_id": autopilotID, "source": "manual", "status": "running"})
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": testRuntimeID, "autopilot_run_id": runID,
		"claimed_model": "secret-model-" + f.marker, "claimed_thinking_level": "high",
	})

	read := func(userID string) (raw string, task AgentTaskResponse) {
		req := withURLParam(asUser(newRequest(http.MethodGet, "/api/agents/"+agentID+"/tasks", nil), userID), "id", agentID)
		body := testutil.Call(t, testHandler.ListAgentTasks, req).Want(http.StatusOK).Body.Bytes()
		var tasks []AgentTaskResponse
		if err := json.Unmarshal(body, &tasks); err != nil {
			t.Fatal(err)
		}
		for _, tk := range tasks {
			if tk.ID == taskID {
				return string(body), tk
			}
		}
		t.Fatalf("run %s missing from %s's history", taskID, userID)
		return
	}

	raw, hidden := read(f.outsider)
	if !hidden.Restricted || hidden.Provenance != nil {
		t.Errorf("outsider: restricted=%v provenance=%v, want restricted with none", hidden.Restricted, hidden.Provenance)
	}
	if strings.Contains(raw, "secret-model-"+f.marker) {
		t.Errorf("outsider response leaks the claimed model: %s", raw)
	}
	if _, visible := read(f.insider); visible.Restricted || visible.Provenance == nil ||
		visible.Provenance.Model == nil || *visible.Provenance.Model != "secret-model-"+f.marker {
		t.Errorf("insider provenance = %+v, want the claimed model", visible.Provenance)
	}
}

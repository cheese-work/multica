package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func provText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func TestBuildTaskProvenance(t *testing.T) {
	rt := &db.AgentRuntime{Name: "Claude (congvc-e5)", CustomName: provText("congvc-e5"), DeviceInfo: "congvc-e5.local"}

	t.Run("claimed preset run", func(t *testing.T) {
		task := db.AgentTaskQueue{
			PresetName: provText("Deep"), ClaimedModel: provText("claude-sonnet-5-5"),
			ClaimedThinkingLevel: provText("high"), ClaimedContextArgs: []byte(`["--ctx","200k"]`),
		}
		p := buildTaskProvenance(task, rt)
		if *p.RuntimeName != "congvc-e5" || *p.HostName != "congvc-e5.local" || *p.Model != "claude-sonnet-5-5" ||
			p.PresetName != "Deep" || *p.ThinkingLevel != "high" || *p.ContextCap != "--ctx 200k" {
			t.Fatalf("unexpected provenance: %s", mustJSON(t, p))
		}
	})

	t.Run("applied wins over claimed once reported", func(t *testing.T) {
		task := db.AgentTaskQueue{
			ClaimedModel: provText("a"), AppliedModel: provText("b"), AppliedReportedAt: pgtype.Timestamptz{Valid: true},
		}
		if got := *buildTaskProvenance(task, rt).Model; got != "b" {
			t.Fatalf("model = %q, want applied b", got)
		}
	})

	t.Run("legacy run: nulls and default preset", func(t *testing.T) {
		p := buildTaskProvenance(db.AgentTaskQueue{}, nil)
		if p.PresetName != "default" || p.RuntimeName != nil || p.HostName != nil || p.Model != nil ||
			p.ThinkingLevel != nil || p.ContextCap != nil {
			t.Fatalf("legacy provenance must be nulls + default: %s", mustJSON(t, p))
		}
		if s := mustJSON(t, p); s != `{"runtime_name":null,"host_name":null,"model":null,"preset_name":"default","thinking_level":null,"context_cap":null}` {
			t.Fatalf("wire shape: %s", s)
		}
	})

	t.Run("runtime falls back to registered name", func(t *testing.T) {
		p := buildTaskProvenance(db.AgentTaskQueue{}, &db.AgentRuntime{Name: "Codex (X99)"})
		if *p.RuntimeName != "Codex (X99)" || p.HostName != nil {
			t.Fatalf("unexpected: %s", mustJSON(t, p))
		}
	})
}

// TestTaskReadsExposeProvenance: both run-history reads carry provenance with
// the bound runtime's name and host, and a legacy run (nothing claimed) gets
// nulls plus the "default" preset, never the agent's current model.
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
			wantRich := `{"runtime_name":"prov-box","host_name":"prov-host.local","model":"claude-sonnet-5-5","preset_name":"Deep","thinking_level":"high","context_cap":null}`
			wantLegacy := `{"runtime_name":"prov-box","host_name":"prov-host.local","model":null,"preset_name":"default","thinking_level":null,"context_cap":null}`
			if got[rich] != wantRich {
				t.Errorf("rich provenance = %s, want %s", got[rich], wantRich)
			}
			if got[legacy] != wantLegacy {
				t.Errorf("legacy provenance = %s, want %s", got[legacy], wantLegacy)
			}
		})
	}
}

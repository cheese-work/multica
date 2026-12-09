package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestIssueUpdateLeavesRouteObservationsUntouched(t *testing.T) {
	for _, actor := range []string{"member", "agent"} {
		for _, atomic := range []bool{false, true} {
			t.Run(actor+map[bool]string{false: "/status", true: "/status-and-description"}[atomic], func(t *testing.T) {
				c := newRouteCase(t)
				caller := c.otherAgent(t)
				enableRouting(t, caller, "in_progress")
				dbfx.Exec(t, `INSERT INTO system1_observation (workspace_id, kind, subject_id, class) VALUES ($1, 'route', $2, 'reversible')`, testWorkspaceID, c.issueID)
				body := map[string]any{"status": "in_review", "suppress_run": true}
				if atomic {
					body["description"] = "Updated description"
				}
				req := withURLParam(workflowRequest("PUT", "/api/issues/"+c.issueID, body), "id", c.issueID)
				if actor == "agent" {
					for k, v := range c.agentRun(t, caller, "in_progress") {
						req.Header.Set(k, v)
					}
				}
				testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
				if status, _, _ := issueStatusAndAssignee(t, c.issueID); status != "in_review" {
					t.Fatalf("status = %q, want in_review", status)
				}
				var count, reversed int
				dbfx.QueryRow(t, `SELECT count(*), count(*) FILTER (WHERE reversed_at IS NOT NULL) FROM system1_observation WHERE kind = 'route' AND subject_id = $1`, c.issueID).Scan(&count, &reversed)
				if count != 1 || reversed != 0 {
					t.Fatalf("route observations = %d, reversed = %d; want 1, 0", count, reversed)
				}
			})
		}
	}
}

func TestWorkflowBriefInputMarksARoutingStep(t *testing.T) {
	c := newRouteCase(t)
	ctx := context.Background()
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	project, err := testHandler.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: parseUUID(c.projectID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatal(err)
	}
	def, err := issueworkflow.ForProjectRow(ctx, testHandler.Queries, project)
	if err != nil {
		t.Fatal(err)
	}
	if testHandler.workflowBriefInput(ctx, issue, *def, project).Routing {
		t.Fatal("routing is off: the brief keeps the status commands")
	}
	enableRouting(t, c.handlerID, "in_progress")
	if !testHandler.workflowBriefInput(ctx, issue, *def, project).Routing {
		t.Fatal("in_progress has a routing agent: the brief must use the route commands")
	}
	issue.Status = "todo"
	if testHandler.workflowBriefInput(ctx, issue, *def, project).Routing {
		t.Fatal("todo has no routing agent in this configuration")
	}
}

func enableRouting(t *testing.T, agentID string, statuses ...string) {
	t.Helper()
	var before []byte
	dbfx.QueryRow(t, `SELECT settings FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&before)
	t.Cleanup(func() { dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, before, testWorkspaceID) })
	list, _ := json.Marshal(statuses)
	dbfx.Exec(t, `UPDATE workspace SET settings = coalesce(settings, '{}'::jsonb) || jsonb_build_object('background_agents', jsonb_build_object('routing', jsonb_build_object('agent_id', $1::text, 'statuses', $2::jsonb))) WHERE id = $3`, agentID, string(list), testWorkspaceID)
}

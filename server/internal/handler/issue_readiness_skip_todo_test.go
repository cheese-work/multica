package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

type readinessSkipFixture struct {
	projectID         string
	workflowID        string
	todoAgentID       string
	authorID          string
	remoteHostAgentID string
	readinessID       string
	readyOptID        string
	gatedOptID        string
}

func newReadinessSkipFixture(t *testing.T) readinessSkipFixture {
	t.Helper()
	seedTestCatalog(t)
	suffix := workflowTestSuffix()

	authorID := seededReadyAgentID(t)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, authorID).Scan(&runtimeID)

	todoAgentID := dbfx.Agent(t, "readiness-todo-triage-"+suffix, runtimeID)
	remoteHostAgentID := dbfx.Agent(t, "remote-host-agent-"+suffix, runtimeID)

	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": todoAgentID}, "instructions": "Todo triage."},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}, "instructions": "Implement it."},
		{"status_key": "blocked"},
	}
	wf := createTestWorkflowSteps(t, "Readiness Skip "+suffix, steps)
	projectID := createWorkflowTestProject(t, "Readiness Skip Project "+suffix)
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	table, _ := json.Marshal(map[string]any{
		"feat":    map[string]any{"author": authorID, "reviewers": []string{todoAgentID}},
		"default": map[string]any{"author": authorID, "reviewers": []string{todoAgentID}},
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'capability_routing' WHERE id = $1`, testWorkspaceID)
	})

	readyOptID := "opt-ready-" + suffix
	gatedOptID := "opt-gated-" + suffix
	readinessID := dbfx.Insert(t, "issue_property", testutil.Cols{
		"workspace_id": testWorkspaceID,
		"name":         "Readiness",
		"type":         "select",
		"config":       fmtConfig(readyOptID, gatedOptID),
	})

	return readinessSkipFixture{
		projectID: projectID, workflowID: wf.ID,
		todoAgentID: todoAgentID, authorID: authorID, remoteHostAgentID: remoteHostAgentID,
		readinessID: readinessID, readyOptID: readyOptID, gatedOptID: gatedOptID,
	}
}

func fmtConfig(readyOptID, gatedOptID string) string {
	raw, _ := json.Marshal(map[string]any{
		"options": []map[string]any{
			{"id": readyOptID, "name": "ready"},
			{"id": gatedOptID, "name": "gated-human"},
		},
	})
	return string(raw)
}

func (f readinessSkipFixture) createIssue(t *testing.T, body map[string]any) IssueResponse {
	t.Helper()
	var created CreateIssueResponse
	req := workflowRequest("POST", "/api/issues", body)
	testutil.Call(t, testHandler.CreateIssue, req).Want(http.StatusCreated).JSON(&created)
	t.Cleanup(func() {
		testPool.Exec(t.Context(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, created.ID)
		testPool.Exec(t.Context(), `DELETE FROM issue WHERE id = $1`, created.ID)
	})
	return created.IssueResponse
}

func TestReadinessReadyCreateSkipsTodoToAuthorInProgress(t *testing.T) {
	f := newReadinessSkipFixture(t)

	created := f.createIssue(t, map[string]any{
		"title":      "feat(sync): skip todo hop",
		"project_id": f.projectID,
		"properties": map[string]any{f.readinessID: f.readyOptID},
	})

	if created.Status != "in_progress" {
		t.Fatalf("created status = %q, want in_progress", created.Status)
	}
	if created.AssigneeID == nil || *created.AssigneeID != f.authorID {
		t.Fatalf("created assignee = %v, want author %s", created.AssigneeID, f.authorID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, created.ID, f.todoAgentID); n != 0 {
		t.Fatalf("todo triage runs = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, created.ID, f.authorID); n != 1 {
		t.Fatalf("author queued runs = %d, want 1", n)
	}
}

func TestReadinessReadyPromotionFromBacklogSkipsTodo(t *testing.T) {
	f := newReadinessSkipFixture(t)
	created := f.createIssue(t, map[string]any{
		"title":      "feat(sync): promote from backlog",
		"project_id": f.projectID,
		"status":     "backlog",
		"properties": map[string]any{f.readinessID: f.readyOptID},
	})
	if created.Status != "backlog" {
		t.Fatalf("initial backlog status = %q, want backlog", created.Status)
	}

	req := withURLParam(workflowRequest("PUT", "/api/issues/"+created.ID, map[string]any{"status": "todo"}), "id", created.ID)
	testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)

	status, typ, id := issueStatusAndAssignee(t, created.ID)
	if status != "in_progress" || typ != "agent" || id != f.authorID {
		t.Fatalf("promoted issue = (%s, %s, %s), want (in_progress, agent, %s)", status, typ, id, f.authorID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, created.ID, f.todoAgentID); n != 0 {
		t.Fatalf("todo triage runs after promotion = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, created.ID, f.authorID); n != 1 {
		t.Fatalf("author queued runs after promotion = %d, want 1", n)
	}
}

func TestReadinessReadyPromotionViaRouteAndBatchSkipsTodo(t *testing.T) {
	f := newReadinessSkipFixture(t)
	// Via RouteIssue
	routed := f.createIssue(t, map[string]any{
		"title":      "feat(sync): route promote",
		"project_id": f.projectID,
		"status":     "backlog",
		"properties": map[string]any{f.readinessID: f.readyOptID},
	})
	routeReq := withURLParam(workflowRequest("POST", "/api/issues/"+routed.ID+"/route", map[string]any{
		"status": "todo", "reason": "ready", "confidence": 1.0,
	}), "id", routed.ID)
	testutil.Call(t, testHandler.RouteIssue, routeReq).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, routed.ID); status != "in_progress" || id != f.authorID {
		t.Fatalf("route-promoted = (%s, %s), want (in_progress, %s)", status, id, f.authorID)
	}

	// Via BatchUpdateIssues
	batched := f.createIssue(t, map[string]any{
		"title":      "feat(sync): batch promote",
		"project_id": f.projectID,
		"status":     "backlog",
		"properties": map[string]any{f.readinessID: f.readyOptID},
	})
	batchReq := workflowRequest("POST", "/api/issues/batch", map[string]any{
		"issue_ids": []string{batched.ID},
		"updates":   map[string]any{"status": "todo"},
	})
	testutil.Call(t, testHandler.BatchUpdateIssues, batchReq).Want(http.StatusOK)
	if status, _, id := issueStatusAndAssignee(t, batched.ID); status != "in_progress" || id != f.authorID {
		t.Fatalf("batch-promoted = (%s, %s), want (in_progress, %s)", status, id, f.authorID)
	}
}

func TestNonReadyOrBlockedIssuesStayInTodo(t *testing.T) {
	f := newReadinessSkipFixture(t)
	suffix := workflowTestSuffix()
	insertLabel := func(name string) string {
		return dbfx.Insert(t, "issue_label", testutil.Cols{"workspace_id": testWorkspaceID, "name": name, "color": "#ff0000", "resource_type": "issue"})
	}
	invLabel := insertLabel("investigating")
	needsInfoLabel := insertLabel("needs-info")
	hostLabel := insertLabel("host:remote")

	cases := map[string]map[string]any{
		"no Readiness property set": {
			"title": "feat(sync): missing readiness " + suffix, "project_id": f.projectID,
		},
		"Readiness is gated-human": {
			"title": "feat(sync): gated " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.gatedOptID},
		},
		"investigating label": {
			"title": "feat(sync): investigating " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID}, "label_ids": []string{invLabel},
		},
		"needs-info label": {
			"title": "feat(sync): needs-info " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID}, "label_ids": []string{needsInfoLabel},
		},
		"host routing label": {
			"title": "feat(sync): host remote " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID}, "label_ids": []string{hostLabel},
		},
		"remote host agent assignee": {
			"title": "feat(sync): remote assignee " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID}, "assignee_type": "agent", "assignee_id": f.remoteHostAgentID,
		},
		"human member assignee": {
			"title": "feat(sync): member assignee " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID}, "assignee_type": "member", "assignee_id": testUserID,
		},
	}

	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			created := f.createIssue(t, payload)
			if created.Status != "todo" {
				t.Fatalf("status = %q, want todo", created.Status)
			}
		})
	}

	t.Run("moving back from in_progress to todo stays in todo", func(t *testing.T) {
		created := f.createIssue(t, map[string]any{
			"title": "feat(sync): move back " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID},
		})
		if created.Status != "in_progress" {
			t.Fatalf("initial status = %q, want in_progress", created.Status)
		}
		req := withURLParam(workflowRequest("PUT", "/api/issues/"+created.ID, map[string]any{"status": "todo"}), "id", created.ID)
		testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
		if status, _, _ := issueStatusAndAssignee(t, created.ID); status != "todo" {
			t.Fatalf("status after moving back = %q, want todo", status)
		}
	})

	t.Run("open blocker on create or promotion stays in todo", func(t *testing.T) {
		blocker := f.createIssue(t, map[string]any{
			"title": "feat(sync): blocker " + suffix, "project_id": f.projectID, "status": "backlog",
		})
		created := f.createIssue(t, map[string]any{
			"title": "feat(sync): blocked on create " + suffix, "project_id": f.projectID,
			"properties": map[string]any{f.readinessID: f.readyOptID},
			"blocked_by": []string{blocker.ID},
		})
		if created.Status != "todo" {
			t.Fatalf("blocked create status = %q, want todo", created.Status)
		}

		promoted := f.createIssue(t, map[string]any{
			"title": "feat(sync): blocked on promote " + suffix, "project_id": f.projectID, "status": "backlog",
			"properties": map[string]any{f.readinessID: f.readyOptID},
			"blocked_by": []string{blocker.ID},
		})
		req := withURLParam(workflowRequest("PUT", "/api/issues/"+promoted.ID, map[string]any{"status": "todo"}), "id", promoted.ID)
		testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
		if status, _, _ := issueStatusAndAssignee(t, promoted.ID); status != "todo" {
			t.Fatalf("blocked promote status = %q, want todo", status)
		}
	})

	t.Run("open decision on promotion stays in todo", func(t *testing.T) {
		promoted := f.createIssue(t, map[string]any{
			"title": "feat(sync): open decision " + suffix, "project_id": f.projectID, "status": "backlog",
			"properties": map[string]any{f.readinessID: f.readyOptID},
		})
		var decID string
		dbfx.QueryRow(t, `INSERT INTO decision_request (workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, ask, ask_json, escalation_class, status, origin)
			VALUES ($1, $2, $3, $4, gen_random_uuid(), 'Approve?', '{}', 'reversible', 'open', 'asked') RETURNING id::text`,
			testWorkspaceID, promoted.ID, f.todoAgentID, testUserID).Scan(&decID)
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM decision_request WHERE id = $1`, decID) })
		req := withURLParam(workflowRequest("PUT", "/api/issues/"+promoted.ID, map[string]any{"status": "todo"}), "id", promoted.ID)
		testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
		if status, _, _ := issueStatusAndAssignee(t, promoted.ID); status != "todo" {
			t.Fatalf("open-decision promote status = %q, want todo", status)
		}
	})
}

func TestReadinessReadyTodoSkipPolicySettings(t *testing.T) {
	f := newReadinessSkipFixture(t)
	suffix := workflowTestSuffix()
	defaultHostLabel := dbfx.Insert(t, "issue_label", testutil.Cols{"workspace_id": testWorkspaceID, "name": "host:default", "color": "#00aa00", "resource_type": "issue"})
	blockedPrefixAgent := dbfx.Agent(t, "remote-worker-"+suffix, func() string {
		var rt string
		dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, f.authorID).Scan(&rt)
		return rt
	}())

	policy, _ := json.Marshal(map[string]any{
		"allowed_host_labels":       []string{"host:default"},
		"blocked_assignee_prefixes": []string{"remote-"},
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('todo_skip', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(policy))
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'todo_skip' WHERE id = $1`, testWorkspaceID)
	})

	// Allowed host label skips todo cleanly.
	allowed := f.createIssue(t, map[string]any{
		"title": "feat(sync): allowed host label " + suffix, "project_id": f.projectID,
		"properties": map[string]any{f.readinessID: f.readyOptID}, "label_ids": []string{defaultHostLabel},
	})
	if allowed.Status != "in_progress" {
		t.Fatalf("allowed host label status = %q, want in_progress", allowed.Status)
	}

	// Blocked assignee prefix stays in todo even if in_progress routes to that agent.
	customSteps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": f.todoAgentID}},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": blockedPrefixAgent}},
	}
	wf := createTestWorkflowSteps(t, "Blocked Prefix Skip "+suffix, customSteps)
	proj := createWorkflowTestProject(t, "Blocked Prefix Proj "+suffix)
	setProjectWorkflow(t, proj, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	blocked := f.createIssue(t, map[string]any{
		"title": "feat(sync): blocked prefix agent " + suffix, "project_id": proj,
		"properties": map[string]any{f.readinessID: f.readyOptID},
	})
	if blocked.Status != "todo" {
		t.Fatalf("blocked assignee prefix status = %q, want todo", blocked.Status)
	}
}

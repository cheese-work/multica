package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/workflowlint"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Read-only candidate lint (CHE-12292, plan CHE-12206 r3 S2): POST
// /api/issue-workflows/{id}/lint lints one complete candidate steps array
// through the canonical engine and writes nothing.

type candidateLintResult struct {
	WorkflowLintResponse
	Live               bool     `json:"live"`
	Field              string   `json:"field"`
	SourceVersion      string   `json:"source_version"`
	BaseSHA256         string   `json:"base_sha256"`
	AfterSHA256        string   `json:"after_sha256"`
	HiddenHandlerSteps []string `json:"hidden_handler_steps"`
}

type candidateErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// candidateReadOnlyHandler is the real handler over a pool that refuses every
// write (SQLSTATE 25006), so any INSERT, UPDATE or DELETE on the preview path
// fails the test instead of passing silently.
func candidateReadOnlyHandler(t *testing.T) *Handler {
	t.Helper()
	h := *testHandler
	h.Queries = readOnlyTestQueries(t)
	return &h
}

func candidateRequest(workflowID string, body any, mods ...func(*http.Request) *http.Request) *http.Request {
	var raw []byte
	switch b := body.(type) {
	case string:
		raw = []byte(b)
	case []byte:
		raw = b
	default:
		raw, _ = json.Marshal(b)
	}
	req := httptest.NewRequest("POST", "/api/issue-workflows/"+workflowID+"/lint?workspace_id="+testWorkspaceID, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", testUserID)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)
	req.Header.Set("X-Actor-Source", "interactive_jwt")
	req = withURLParam(req, "id", workflowID)
	for _, mod := range mods {
		req = mod(req)
	}
	return req
}

func candidateSteps(steps []map[string]any) map[string]any { return map[string]any{"steps": steps} }

func candidateAgentStep(key, agentID string) map[string]any {
	return map[string]any{"status_key": key, "handler": map[string]any{"type": "agent", "id": agentID}}
}

func candidateRule(findings []workflowlint.Finding, rule string) *workflowlint.Finding {
	for i := range findings {
		if findings[i].Rule == rule {
			return &findings[i]
		}
	}
	return nil
}

func candidateEnsureStatus(t *testing.T, key string) {
	t.Helper()
	seedTestCatalog(t)
	if dbfx.Count(t, `SELECT count(*) FROM issue_status WHERE workspace_id = $1 AND key = $2`, testWorkspaceID, key) == 0 {
		createTestCustomStatus(t, key, issuestatus.CategoryStarted)
	}
}

// candidateWorkflow stores the clean four-step workflow all tests lint against.
func candidateWorkflow(t *testing.T, name string) IssueWorkflowResponse {
	t.Helper()
	seedTestCatalog(t)
	return createTestWorkflowSteps(t, name+" "+workflowTestSuffix(), cleanSteps())
}

// candidateSnapshot is everything the preview must leave untouched.
type candidateSnapshot struct {
	Steps, UpdatedAt, Findings, OverrideReason, OverriddenAt string
	StatusRows, DecisionActions, OverrideLog                 int
}

func takeCandidateSnapshot(t *testing.T, workflowID string) candidateSnapshot {
	t.Helper()
	var s candidateSnapshot
	dbfx.QueryRow(t, `SELECT steps::text, updated_at::text, lint_findings::text, COALESCE(lint_override_reason, ''), COALESCE(lint_overridden_at::text, '')
		FROM issue_workflow WHERE id = $1`, workflowID).Scan(&s.Steps, &s.UpdatedAt, &s.Findings, &s.OverrideReason, &s.OverriddenAt)
	s.StatusRows = dbfx.Count(t, `SELECT count(*) FROM issue_status`)
	s.DecisionActions = dbfx.Count(t, `SELECT count(*) FROM decision_action`)
	s.OverrideLog = dbfx.Count(t, `SELECT count(*) FROM issue_workflow_lint_override`)
	return s
}

func assertNoMutation(t *testing.T, label string, before, after candidateSnapshot) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s mutated state:\nbefore %+v\nafter  %+v", label, before, after)
	}
}

func decodeCandidate(t *testing.T, resp *testutil.Response) candidateLintResult {
	t.Helper()
	var out candidateLintResult
	resp.JSON(&out)
	return out
}

// T1: a WF005 candidate round-trips with errors and live:true; a clean one has
// none; the digests equal the governed workflow.steps.set Read.
func TestWorkflowCandidateLintT1RoundTrip(t *testing.T) {
	wf := candidateWorkflow(t, "Candidate T1")
	agentID := createHandlerTestAgent(t, "Candidate T1 agent "+workflowTestSuffix(), nil)
	steps := cleanSteps()
	steps[2] = candidateAgentStep("in_progress", agentID)

	bad := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps))).Want(http.StatusOK))
	if bad.Errors < 1 || !bad.Live || candidateRule(bad.Findings, "WF005") == nil {
		t.Fatalf("want WF005 error and live:true, got %+v", bad)
	}
	if bad.WorkflowID != wf.ID {
		t.Fatalf("workflow_id = %q, want %q", bad.WorkflowID, wf.ID)
	}

	clean := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(cleanSteps()))).Want(http.StatusOK))
	if clean.Errors != 0 || !clean.Live {
		t.Fatalf("clean candidate: want errors 0 live true, got %+v", clean)
	}

	// The same file the governed action would accept: no status is removed.
	params, err := json.Marshal(map[string]any{"workflow_id": wf.ID, "steps": steps})
	if err != nil {
		t.Fatalf("encode params: %v", err)
	}
	read, err := configChanges["workflow.steps.set"].Read(context.Background(), testHandler.Queries, parseUUID(testWorkspaceID), params)
	if err != nil {
		t.Fatalf("governed read: %v", err)
	}
	if bad.BaseSHA256 != read.LiveSHA256 || bad.AfterSHA256 != read.AfterSHA256 || bad.Field != read.Field {
		t.Fatalf("digests: preview base=%s after=%s field=%s; governed live=%s after=%s field=%s",
			bad.BaseSHA256, bad.AfterSHA256, bad.Field, read.LiveSHA256, read.AfterSHA256, read.Field)
	}
	if bad.SourceVersion == "" {
		t.Fatal("source_version is empty")
	}
}

func candidateFindingKeys(findings []workflowlint.Finding, dropRule string) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		if f.Rule == dropRule {
			continue
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%t", f.Rule, f.Level, f.Step, f.Message, f.Waived))
	}
	return out
}

// T2: the preview findings, minus the live-only WF012, equal the save-time lint.
func TestWorkflowCandidateLintT2Parity(t *testing.T) {
	candidateEnsureStatus(t, "agent_review")
	agentA := createHandlerTestAgent(t, "Candidate T2 A "+workflowTestSuffix(), nil)
	agentB := createHandlerTestAgent(t, "Candidate T2 B "+workflowTestSuffix(), nil)
	paused := createHandlerTestAgent(t, "Candidate T2 paused "+workflowTestSuffix(), nil)

	wf := candidateWorkflow(t, "Candidate T2")
	wfStale := createTestWorkflowSteps(t, "Candidate T2 stale "+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"}, candidateAgentStep("in_progress", paused), leadStep("blocked"),
	})
	// Paused after it became the handler: the candidate keeps it, so only lint
	// (not handler validation) sees it.
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, paused)

	wf009 := cleanSteps()
	wf009[2] = map[string]any{"status_key": "in_progress", "handler": map[string]any{"type": "project_lead"},
		"instructions": "Build it, then move this issue to In review."}
	wf006 := []map[string]any{
		{"status_key": "backlog"}, leadStep("todo"), candidateAgentStep("in_progress", agentA),
		candidateAgentStep("agent_review", agentB), leadStep("blocked"),
	}
	wf005 := cleanSteps()
	wf005[2] = candidateAgentStep("in_progress", agentA)
	wf004 := cleanSteps()
	wf004[2] = candidateAgentStep("in_progress", paused)

	cases := []struct {
		name string
		id   string
		body []map[string]any
		rule string
	}{
		{"WF004", wfStale.ID, wf004, "WF004"},
		{"WF005", wf.ID, wf005, "WF005"},
		{"WF006", wf.ID, wf006, "WF006"},
		{"WF009", wf.ID, wf009, "WF009"},
		{"WF013", wf.ID, cleanSteps(), "WF013"},
	}
	ctx := context.Background()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(c.id, candidateSteps(c.body))).Want(http.StatusOK))
			if candidateRule(out.Findings, c.rule) == nil {
				t.Fatalf("fixture does not produce %s: %+v", c.rule, out.Findings)
			}
			current, err := testHandler.Queries.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: parseUUID(c.id), WorkspaceID: parseUUID(testWorkspaceID)})
			if err != nil {
				t.Fatalf("load workflow: %v", err)
			}
			catalog, err := readWorkflowStatusCatalog(ctx, testHandler.Queries, current.WorkspaceID)
			if err != nil {
				t.Fatalf("catalog: %v", err)
			}
			raw, _ := json.Marshal(c.body)
			after, err := workflowStepsAfterWith(ctx, testHandler.Queries, current, raw, catalog, false)
			if err != nil {
				t.Fatalf("resolve candidate: %v", err)
			}
			proposed := issueworkflow.Definition{ID: current.ID, Name: current.Name, IsDefault: current.IsDefault, Steps: after, IncludeChildPRs: current.IncludeChildPrs}
			proposed.MaxRunsPerIssue = int(current.MaxRunsPerIssue.Int32)
			projects, err := testHandler.Queries.ListProjectsUsingIssueWorkflow(ctx, db.ListProjectsUsingIssueWorkflowParams{WorkspaceID: current.WorkspaceID, WorkflowID: current.ID})
			if err != nil {
				t.Fatalf("projects: %v", err)
			}
			want, err := testHandler.lintProposed(ctx, current.WorkspaceID, testUserID, "owner", current, proposed, catalog, projects, false)
			if err != nil {
				t.Fatalf("save-time lint: %v", err)
			}
			got, wantKeys := candidateFindingKeys(out.Findings, "WF012"), candidateFindingKeys(want, "")
			if !reflect.DeepEqual(got, wantKeys) {
				t.Fatalf("preview minus WF012 differs from save-time lint:\npreview %v\nsave    %v", got, wantKeys)
			}
		})
	}
}

// T3: an offline runtime gives a WF012 warning in the preview, the error count
// does not change, and save lint never reports WF012.
func TestWorkflowCandidateLintT3LiveOnly(t *testing.T) {
	wf := candidateWorkflow(t, "Candidate T3")
	runtimeID := handlerTestRuntimeID(t)
	agentID := createHandlerTestAgent(t, "Candidate T3 agent "+workflowTestSuffix(), nil)
	steps := cleanSteps()
	steps[2] = candidateAgentStep("in_progress", agentID)

	var previous string
	dbfx.QueryRow(t, `SELECT status FROM agent_runtime WHERE id = $1`, runtimeID).Scan(&previous)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE agent_runtime SET status = $2 WHERE id = $1`, runtimeID, previous)
	})
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'online' WHERE id = $1`, runtimeID)
	online := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps))).Want(http.StatusOK))
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, runtimeID)
	offline := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps))).Want(http.StatusOK))

	if candidateRule(online.Findings, "WF012") != nil {
		t.Fatalf("online runtime gave WF012: %+v", online.Findings)
	}
	f := candidateRule(offline.Findings, "WF012")
	if f == nil || f.Level != workflowlint.LevelWarning {
		t.Fatalf("offline runtime: want a WF012 warning, got %+v", offline.Findings)
	}
	if online.Errors != offline.Errors {
		t.Fatalf("WF012 changed the error count: online %d, offline %d", online.Errors, offline.Errors)
	}

	var saved IssueWorkflowResponse
	saveWorkflow(t, wf.ID, map[string]any{"steps": steps, "lint_override": "T3"}).Want(http.StatusOK).JSON(&saved)
	for _, finding := range saved.LintFindings {
		if finding.Rule == "WF012" {
			t.Fatalf("save lint returned WF012: %+v", finding)
		}
	}
}

// T4: authorization, per-reader visibility and machine credentials.
func TestWorkflowCandidateLintT4AuthorizationAndHidden(t *testing.T) {
	wf := candidateWorkflow(t, "Candidate T4")

	t.Run("non-member and other workspace", func(t *testing.T) {
		stranger := createPermissionTestMember(t, "candidate-t4-stranger-"+workflowTestSuffix()+"@multica.test")
		dbfx.Exec(t, `DELETE FROM member WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, stranger)
		asStranger := func(r *http.Request) *http.Request { r.Header.Set("X-User-ID", stranger); return r }
		testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(cleanSteps()), asStranger)).Want(http.StatusNotFound)

		otherWS := dbfx.Workspace(t, "Candidate T4 other", "candidate-t4-other-"+workflowTestSuffix())
		dbfx.Member(t, otherWS, testUserID, "owner")
		inOther := func(r *http.Request) *http.Request {
			r.Header.Set("X-Workspace-ID", otherWS)
			r.URL.RawQuery = "workspace_id=" + otherWS
			return r
		}
		testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(cleanSteps()), inOther)).Want(http.StatusNotFound)
	})

	t.Run("hidden agent", func(t *testing.T) {
		agentID, ownerID, memberID := privateAgentTestFixture(t)
		steps := cleanSteps()
		steps[2] = candidateAgentStep("in_progress", agentID)
		as := func(userID string) func(*http.Request) *http.Request {
			return func(r *http.Request) *http.Request { r.Header.Set("X-User-ID", userID); return r }
		}

		member := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps), as(memberID))).Want(http.StatusOK))
		for _, rule := range []string{"WF004", "WF005", "WF006", "WF012"} {
			if candidateRule(member.Findings, rule) != nil {
				t.Fatalf("member without visibility got %s for the hidden agent: %+v", rule, member.Findings)
			}
		}
		if !reflect.DeepEqual(member.HiddenHandlerSteps, []string{"in_progress"}) {
			t.Fatalf("hidden_handler_steps = %v, want [in_progress]", member.HiddenHandlerSteps)
		}

		owner := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps), as(ownerID))).Want(http.StatusOK))
		if candidateRule(owner.Findings, "WF005") == nil {
			t.Fatalf("agent owner should see WF005: %+v", owner.Findings)
		}
		if len(owner.HiddenHandlerSteps) != 0 {
			t.Fatalf("agent owner has hidden_handler_steps %v", owner.HiddenHandlerSteps)
		}

		workspaceOwner := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps))).Want(http.StatusOK))
		if candidateRule(workspaceOwner.Findings, "WF005") == nil {
			t.Fatalf("workspace owner should see WF005: %+v", workspaceOwner.Findings)
		}

		// A task token is read-only here and is scoped to its reader.
		task := decodeCandidate(t, testutil.Call(t, testHandler.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(steps), func(r *http.Request) *http.Request {
			r = asAgentTask(t, r)
			r.Header.Set("X-User-ID", memberID)
			return r
		})).Want(http.StatusOK))
		if candidateRule(task.Findings, "WF005") != nil || !reflect.DeepEqual(task.HiddenHandlerSteps, []string{"in_progress"}) {
			t.Fatalf("task token result is not reader-scoped: %+v", task)
		}
	})
}

// T5: malformed input never reaches 200, with a code; a status removal does.
// T6: the whole handler runs through a read-only pool and writes nothing.
func TestWorkflowCandidateLintT5T6MalformedAndNoMutation(t *testing.T) {
	wf := candidateWorkflow(t, "Candidate T5")
	missing := "00000000-0000-4000-8000-0000000000aa"
	valid := cleanSteps()
	withKey := func(i int, key string, value any) []map[string]any {
		steps := cleanSteps()
		steps[i] = map[string]any{"status_key": steps[i]["status_key"], "handler": steps[i]["handler"], key: value}
		return steps
	}
	noHandlerBody, _ := json.Marshal(map[string]any{"steps": withKey(2, "bogus", 1)})
	_ = noHandlerBody

	cases := []struct {
		name string
		body any
		code string
	}{
		{"steps not an array", `{"steps": {"status_key": "backlog"}}`, "invalid_params"},
		{"steps missing", `{}`, "invalid_params"},
		{"body not an object", `[]`, "invalid_params"},
		{"body not json", `{"steps": [`, "invalid_params"},
		{"unknown top-level field", `{"steps": [], "extra": true}`, "invalid_params"},
		{"unknown step field", candidateSteps(withKey(2, "bogus", 1)), "invalid_params"},
		{"new_status", candidateSteps(withKey(2, "new_status", map[string]any{"name": "Fresh column", "category": "started"})), "invalid_params"},
		{"dangling next_status_key", candidateSteps(withKey(2, "next_status_key", "no_such_status")), "invalid_workflow"},
		{"invalid handler", candidateSteps(func() []map[string]any {
			steps := cleanSteps()
			steps[2] = candidateAgentStep("in_progress", missing)
			return steps
		}()), "invalid_handler"},
		{"missing sub-workflow", candidateSteps(withKey(2, "sub_workflow", map[string]any{"workflow_id": missing})), "invalid_workflow"},
	}

	ro := candidateReadOnlyHandler(t)
	before := takeCandidateSnapshot(t, wf.ID)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := testutil.Call(t, ro.LintIssueWorkflowCandidate, candidateRequest(wf.ID, c.body))
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("want 400 %s, got %d: %s", c.code, resp.Code, resp.Body.String())
			}
			var body candidateErrorBody
			resp.JSON(&body)
			if body.Code != c.code {
				t.Fatalf("code = %q, want %q (%s)", body.Code, c.code, body.Error)
			}
		})
	}

	t.Run("status removal is allowed", func(t *testing.T) {
		removal := []map[string]any{{"status_key": "backlog"}, leadStep("in_progress"), leadStep("blocked")}
		out := decodeCandidate(t, testutil.Call(t, ro.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(removal))).Want(http.StatusOK))
		if !out.Live || out.BaseSHA256 == out.AfterSHA256 {
			t.Fatalf("removal result: %+v", out)
		}
	})
	t.Run("success through the read-only pool", func(t *testing.T) {
		out := decodeCandidate(t, testutil.Call(t, ro.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(valid))).Want(http.StatusOK))
		if out.Errors != 0 || !out.Live {
			t.Fatalf("clean candidate through the read-only pool: %+v", out)
		}
	})
	assertNoMutation(t, "candidate lint", before, takeCandidateSnapshot(t, wf.ID))
}

// T6 (unseeded catalog): a workspace without its built-in statuses refuses with
// 409 and still writes nothing.
func TestWorkflowCandidateLintT6UnseededCatalogRefuses(t *testing.T) {
	wf := candidateWorkflow(t, "Candidate T6 unseeded")
	otherWS := dbfx.Workspace(t, "Candidate T6 unseeded", "candidate-t6-"+workflowTestSuffix())
	dbfx.Member(t, otherWS, testUserID, "owner")
	dbfx.Exec(t, `UPDATE issue_workflow SET workspace_id = $1 WHERE id = $2`, otherWS, wf.ID)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue_workflow WHERE id = $1`, wf.ID) })

	req := candidateRequest(wf.ID, candidateSteps(cleanSteps()), func(r *http.Request) *http.Request {
		r.Header.Set("X-Workspace-ID", otherWS)
		r.URL.RawQuery = "workspace_id=" + otherWS
		return r
	})
	resp := testutil.Call(t, candidateReadOnlyHandler(t).LintIssueWorkflowCandidate, req)
	if resp.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d: %s", resp.Code, resp.Body.String())
	}
	var body candidateErrorBody
	resp.JSON(&body)
	if body.Code != "status_catalog_unseeded" {
		t.Fatalf("code = %q", body.Code)
	}
	if rows := dbfx.Count(t, `SELECT count(*) FROM issue_status WHERE workspace_id = $1`, otherWS); rows != 0 {
		t.Fatalf("refusal wrote %d issue_status rows", rows)
	}
}

// candidateFailingDB fails every statement that mentions fragment and passes the rest on.
type candidateFailingDB struct {
	db.DBTX
	fragment string
}

func (f candidateFailingDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	return f.DBTX.Exec(ctx, sql, args...)
}

func (f candidateFailingDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	if strings.Contains(sql, f.fragment) {
		return nil, fmt.Errorf("injected failure for %q", f.fragment)
	}
	return f.DBTX.Query(ctx, sql, args...)
}

func (f candidateFailingDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	return f.DBTX.QueryRow(ctx, sql, args...)
}

// T7: a failure while loading the lint environment is a 500, never a 200.
func TestWorkflowCandidateLintT7EnvLoadFailureIs500(t *testing.T) {
	wf := candidateWorkflow(t, "Candidate T7")
	h := *testHandler
	h.Queries = db.New(candidateFailingDB{DBTX: testPool, fragment: "FROM agent_runtime"})
	resp := testutil.Call(t, h.LintIssueWorkflowCandidate, candidateRequest(wf.ID, candidateSteps(cleanSteps())))
	if resp.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d: %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), `"live"`) {
		t.Fatalf("a failed lint carries a result: %s", resp.Body.String())
	}
}

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func readOnlyTestQueries(t *testing.T) *db.Queries {
	t.Helper()

	config := testPool.Config().Copy()
	config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("open read-only test pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("ping read-only test pool: %v", err)
	}
	return db.New(pool)
}

func stepInputFromPayload(t *testing.T, payload IssueWorkflowStepPayload) IssueWorkflowStepInput {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode step payload: %v", err)
	}
	var input IssueWorkflowStepInput
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatalf("decode step input: %v", err)
	}
	return input
}

func TestWorkflowCandidateCoreR1(t *testing.T) {
	ctx := context.Background()
	reader := readOnlyTestQueries(t)
	unseededID := dbfx.Workspace(t, "Candidate core R1 unseeded", fmt.Sprintf("candidate-core-r1-unseeded-%d", time.Now().UnixNano()))
	unseededUUID := parseUUID(unseededID)
	if rows := dbfx.Count(t, "SELECT count(*) FROM issue_status WHERE workspace_id = $1", unseededID); rows != 0 {
		t.Fatalf("fresh workspace has %d issue_status rows before the read", rows)
	}

	_, err := readWorkflowStatusCatalog(ctx, reader, unseededUUID)
	var refusal decisionCodedRefusal
	if !errors.As(err, &refusal) || refusal.status != http.StatusConflict || refusal.code != "status_catalog_unseeded" {
		t.Fatalf("unseeded catalog refusal = %#v, want 409 status_catalog_unseeded (err %v)", refusal, err)
	}
	if rows := dbfx.Count(t, "SELECT count(*) FROM issue_status WHERE workspace_id = $1", unseededID); rows != 0 {
		t.Fatalf("catalog read created %d issue_status rows", rows)
	}

	seedTestCatalog(t)
	seededID := dbfx.Workspace(t, "Candidate core R1 seeded", fmt.Sprintf("candidate-core-r1-seeded-%d", time.Now().UnixNano()))
	seededUUID := parseUUID(seededID)
	if err := issuestatus.Ensure(ctx, testHandler.Queries, seededUUID); err != nil {
		t.Fatalf("seed candidate catalog: %v", err)
	}
	created := createTestWorkflow(t, "Candidate core R1 workflow "+workflowTestSuffix(), "in_progress")
	workflow, err := testHandler.Queries.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: parseUUID(created.ID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatalf("load workflow fixture: %v", err)
	}
	workflow.WorkspaceID = seededUUID
	raw, err := json.Marshal(created.Steps)
	if err != nil {
		t.Fatalf("encode candidate steps: %v", err)
	}
	catalog, err := readWorkflowStatusCatalog(ctx, reader, seededUUID)
	if err != nil {
		t.Fatalf("read seeded catalog: %v", err)
	}
	after, err := workflowStepsAfterWith(ctx, reader, workflow, raw, catalog, false)
	if err != nil {
		t.Fatalf("resolve candidate through the read-only pool: %v", err)
	}
	if len(after) == 0 {
		t.Fatal("candidate resolver returned no steps")
	}
}

func TestWorkflowCandidateCoreR2(t *testing.T) {
	ctx := context.Background()
	seedTestCatalog(t)
	customKey := "candidate_" + strings.ReplaceAll(workflowTestSuffix(), "-", "")[:12]
	createTestCustomStatus(t, customKey, issuestatus.CategoryStarted)
	created := createTestWorkflowSteps(t, "Candidate core R2 "+workflowTestSuffix(), statusSteps("backlog", "in_progress", customKey, "blocked"))
	workflow, err := testHandler.Queries.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: parseUUID(created.ID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatalf("load workflow fixture: %v", err)
	}
	live, err := issueworkflow.DecodeSteps(workflow.Steps)
	if err != nil {
		t.Fatalf("decode workflow fixture: %v", err)
	}
	catalog, err := loadWorkflowStatusCatalog(ctx, testHandler.Queries, workflow.WorkspaceID)
	if err != nil {
		t.Fatalf("load governed catalog: %v", err)
	}
	checkParity := func(name string, inputs []IssueWorkflowStepInput, wantCode string) {
		t.Helper()
		raw, err := json.Marshal(inputs)
		if err != nil {
			t.Fatalf("encode %s: %v", name, err)
		}
		_, wrapperErr := workflowStepsAfter(ctx, testHandler.Queries, workflow, raw)
		_, coreErr := workflowStepsAfterWith(ctx, testHandler.Queries, workflow, raw, catalog, true)
		if wrapperErr == nil || coreErr == nil {
			t.Fatalf("%s: wrapper err=%v, core err=%v; both must refuse", name, wrapperErr, coreErr)
		}
		code := strings.SplitN(wrapperErr.Error(), ":", 2)[0]
		if code != wantCode || wrapperErr.Error() != coreErr.Error() {
			t.Fatalf("%s: wrapper=%v, core=%v; want matching %s refusal", name, wrapperErr, coreErr, wantCode)
		}
	}

	removed := stepsPayload(live)
	filtered := make([]IssueWorkflowStepInput, 0, len(removed)-1)
	for _, step := range removed {
		input := stepInputFromPayload(t, step)
		if input.StatusKey != customKey {
			filtered = append(filtered, input)
		}
	}
	checkParity("removed status", filtered, "status_removed")

	withNewStatus := make([]IssueWorkflowStepInput, len(live))
	for i, step := range live {
		withNewStatus[i] = stepInputFromPayload(t, stepToPayload(step))
	}
	withNewStatus[0].StatusKey = ""
	withNewStatus[0].NewStatus = &NewWorkflowStatus{Name: "candidate new status", Category: issuestatus.CategoryStarted}
	checkParity("new status", withNewStatus, "invalid_params")

	changed := append([]issueworkflow.Step(nil), live...)
	for i := range changed {
		if changed[i].StatusKey == "in_progress" {
			changed[i].Instructions = "Candidate parity instruction."
		}
	}
	raw, err := json.Marshal(stepsPayload(changed))
	if err != nil {
		t.Fatalf("encode valid change: %v", err)
	}
	got, err := workflowStepsAfter(ctx, testHandler.Queries, workflow, raw)
	if err != nil {
		t.Fatalf("valid wrapper change: %v", err)
	}
	core, err := workflowStepsAfterWith(ctx, testHandler.Queries, workflow, raw, catalog, true)
	if err != nil {
		t.Fatalf("valid core change: %v", err)
	}
	_, _, expected := issueworkflow.Normalize(workflow.Name, workflow.Description, changed)
	encoded, err := issueworkflow.EncodeSteps(expected)
	if err != nil {
		t.Fatalf("encode expected change: %v", err)
	}
	expected, err = issueworkflow.DecodeSteps(encoded)
	if err != nil {
		t.Fatalf("decode expected change: %v", err)
	}
	want := workflowStepsHash(workflow.ID, expected)
	if gotHash, coreHash := workflowStepsHash(workflow.ID, got), workflowStepsHash(workflow.ID, core); gotHash != want || coreHash != want {
		t.Fatalf("valid after hashes: wrapper=%s core=%s want=%s", gotHash, coreHash, want)
	}
}

func TestWorkflowCandidateCoreR3(t *testing.T) {
	seedTestCatalog(t)
	runtimeID := handlerTestRuntimeID(t)
	var previousStatus string
	if err := testPool.QueryRow(context.Background(), `SELECT status FROM agent_runtime WHERE id = $1`, runtimeID).Scan(&previousStatus); err != nil {
		t.Fatalf("read test runtime status: %v", err)
	}
	agentID := createHandlerTestAgent(t, "Candidate core R3 "+workflowTestSuffix(), nil)
	wf := createTestWorkflow(t, "Candidate core R3 workflow "+workflowTestSuffix(), "in_progress")
	setWorkflowHandoff(t, wf.ID, "in_progress", handToAgent(agentID, "Run the candidate.")).Want(http.StatusOK)
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, runtimeID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE agent_runtime SET status = $2 WHERE id = $1`, runtimeID, previousStatus)
	})

	ctx := context.Background()
	current, err := testHandler.Queries.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: parseUUID(wf.ID), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		t.Fatalf("load lint workflow: %v", err)
	}
	catalog, err := loadWorkflowStatusCatalog(ctx, testHandler.Queries, current.WorkspaceID)
	if err != nil {
		t.Fatalf("load lint catalog: %v", err)
	}
	definition := decodeRows([]db.IssueWorkflow{current})[wf.ID]
	for _, live := range []bool{false, true} {
		findings, err := testHandler.lintProposed(ctx, current.WorkspaceID, testUserID, "owner", current, definition, catalog, nil, live)
		if err != nil {
			t.Fatalf("lint proposed live=%t: %v", live, err)
		}
		hasWF012 := false
		for _, finding := range findings {
			hasWF012 = hasWF012 || finding.Rule == "WF012"
		}
		if hasWF012 != live {
			t.Fatalf("live=%t WF012=%t; want WF012 only for the live lint", live, hasWF012)
		}
	}
}

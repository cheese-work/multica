package handler

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestWorkflowFailover_ExternalSnapshotNoNetworkUnderLockAndRefusesHeadChange(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	terra := reviewerAgent(t, "codex", "gpt-5.5")
	c := commitReviewerCase(t, author, terra)
	issueID := c.issue(t)
	roleTask(t, issueID, author, "agent", "in_progress")
	roleTask(t, issueID, terra, "agent", "in_progress")

	var prID string
	dbfx.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, head_sha, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'multica-ai', 'multica-fixture', 991538, 'che-11537 snapshot pr', 'open', 'https://example.test/pr', 'sha-locked-1', now(), now())
		RETURNING id::text`, testWorkspaceID,
	).Scan(&prID)
	dbfx.Cleanup(t, `DELETE FROM github_pull_request WHERE id = $1::uuid`, prID)
	dbfx.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id = $1::uuid`, prID)
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2::uuid)`, issueID, prID)

	calls := 0
	testHandler.readPRCommits = func(context.Context, int64, string, string, int32) ([]reviewindependence.PRCommit, error) {
		calls++
		return []reviewindependence.PRCommit{anthropicCommit}, nil
	}
	t.Cleanup(func() { testHandler.readPRCommits = nil })

	// 1. Move to in_review: readPRCommits runs ONCE outside the write lock, zero times under lock.
	updateIssueForTest(t, issueID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if calls != 1 {
		t.Fatalf("readPRCommits calls = %d, want exactly 1 (pre-lock snapshot only, zero under lock)", calls)
	}
	if status, _, id := issueStatusAndAssignee(t, issueID); status != "in_review" || id != terra {
		t.Fatalf("status=%q assignee=%q, want in_review/%s", status, id, terra)
	}

	// 2. If the linked PR head changes between pre-lock decideIssueWorkflow and under-lock verify,
	// verify refuses with errWorkflowChanged and makes zero network calls.
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, issueID)
	prev, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	params := db.UpdateIssueParams{
		ID:            prev.ID,
		ProjectID:     prev.ProjectID,
		Title:         pgtype.Text{String: prev.Title, Valid: true},
		Description:   prev.Description,
		Status:        pgtype.Text{String: "in_review", Valid: true},
		Priority:      pgtype.Text{String: prev.Priority, Valid: true},
		AssigneeType:  prev.AssigneeType,
		AssigneeID:    prev.AssigneeID,
		DueDate:       prev.DueDate,
		StartDate:     prev.StartDate,
		ParentIssueID: prev.ParentIssueID,
		Position:      pgtype.Float8{Float64: prev.Position, Valid: true},
	}
	_, wfWrite, err := testHandler.decideIssueWorkflow(context.Background(), prev, &params, true, false, false, workflowCaller{})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("pre-lock readPRCommits calls = %d, want 2", calls)
	}

	// Mutate head_sha before verify runs under lock.
	dbfx.Exec(t, `UPDATE github_pull_request SET head_sha = 'sha-locked-2' WHERE id = $1::uuid`, prID)
	tx, err := testPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	err = wfWrite.lockIssueAndVerify(context.Background(), testHandler, testHandler.Queries.WithTx(tx))
	if !errors.Is(err, errWorkflowChanged) {
		t.Fatalf("verify after head_sha change = %v, want errWorkflowChanged", err)
	}
	if calls != 2 {
		t.Fatalf("readPRCommits was called under lock (calls=%d, want 2)", calls)
	}
}

func TestWorkflowFailover_ProductionAssignmentFollowsDecision(t *testing.T) {
	seedTestCatalog(t)
	rtOpenAI := dbfx.Runtime(t, "rt-openai-"+workflowTestSuffix(), testutil.Cols{"provider": "codex"})
	primary := dbfx.Agent(t, "primary-"+workflowTestSuffix(), rtOpenAI, testutil.Cols{"model": "gpt-5.6-sol", "visibility": "workspace"})
	rtGoogle := dbfx.Runtime(t, "rt-google-"+workflowTestSuffix(), testutil.Cols{"provider": "antigravity"})
	alt := dbfx.Agent(t, "alt-"+workflowTestSuffix(), rtGoogle, testutil.Cols{"model": "gemini-4-hydrogen-high", "visibility": "workspace"})

	setWorkspaceSettings(t, mustJSON(t, map[string]any{
		"capability_routing": map[string]any{
			"feat": map[string]any{"author": primary, "reviewers": []string{alt}},
		},
		workflowfailover.SettingsKey: map[string]any{
			"enabled": true,
			"routes": map[string]any{
				primary: []workflowfailover.Alternative{{AgentID: alt, RuntimeID: rtGoogle}},
			},
		},
	}))

	dbfx.Exec(t, `
		INSERT INTO provider_breaker (workspace_id, provider, state, opened_at, next_probe_at)
		VALUES ($1, 'openai', 'open', now() - interval '1 minute', now() + interval '5 minutes')
		ON CONFLICT (workspace_id, provider) DO UPDATE
		SET state = 'open', opened_at = EXCLUDED.opened_at, next_probe_at = EXCLUDED.next_probe_at
	`, testWorkspaceID)
	t.Cleanup(func() {
		dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = 'openai'`, testWorkspaceID)
	})

	projectID := createWorkflowTestProject(t, "Failover baseline proj "+workflowTestSuffix())
	setColumnHandoff(t, projectID, "in_progress", map[string]any{
		"handler": map[string]any{"type": "author"}, "instructions": "Implement.",
	}).Want(http.StatusOK)
	issueID := dbfx.Issue(t, "feat(routing): baseline "+workflowTestSuffix(), testutil.Cols{"project_id": projectID, "status": "todo"})

	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	status, typ, id := issueStatusAndAssignee(t, issueID)
	// Step 5 wires the decision into the production write: a held primary with
	// a healthy configured alternate commits the alternate, with its decision.
	if status != "in_progress" || typ != "agent" || id != alt {
		t.Fatalf("production assignment = (%q, %q, %q), want the configured alternate (in_progress, agent, %s)", status, typ, id, alt)
	}
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != alt || d.Original != primary || d.Reason != "provider_breaker_hold" {
		t.Fatalf("decision = %+v ok=%v, want %s -> %s provider_breaker_hold", d, ok, primary, alt)
	}
}

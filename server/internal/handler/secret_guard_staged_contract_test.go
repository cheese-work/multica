//go:build secretguard_contract

package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// These contracts describe the Stage 1 refusal boundary before guard
// implementation. Run explicitly with -tags=secretguard_contract; they are
// intentionally excluded from the default suite while the guard is absent.
func TestSecretGuardIssueCreateCredentialContract(t *testing.T) {
	credential := "ghp_" + strings.Repeat("k", 36)
	title := "credential " + credential
	t.Cleanup(func() {
		testPool.Exec(t.Context(), `DELETE FROM issue WHERE workspace_id = $1 AND title = $2`, testWorkspaceID, title)
	})
	response := testutil.Call(t, testHandler.CreateIssue, newRequest(http.MethodPost,
		"/api/issues?workspace_id="+testWorkspaceID,
		map[string]any{"title": title, "description": "ordinary description"},
	))
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("credential issue create = %d %s, want safe 422 refusal", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), credential) {
		t.Error("issue-create refusal echoed the credential")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue WHERE workspace_id = $1 AND title = $2`, testWorkspaceID, title); got != 0 {
		t.Errorf("matching issues after refusal = %d, want 0", got)
	}
}

func TestSecretGuardIssueDescriptionAndBatchCredentialContracts(t *testing.T) {
	issueID := dbfx.Issue(t, "secret guard batch seed", nil)
	t.Cleanup(func() { testPool.Exec(t.Context(), `DELETE FROM issue WHERE id = $1`, issueID) })
	var original string
	dbfx.QueryRow(t, `SELECT COALESCE(description, '') FROM issue WHERE id = $1`, issueID).Scan(&original)
	credential := "ghp_" + strings.Repeat("m", 36)

	description := testutil.Call(t, testHandler.UpdateIssue, withURLParam(newRequest(http.MethodPut,
		"/api/issues/"+issueID, map[string]any{"description": "credential " + credential}), "id", issueID))
	if description.Code != http.StatusUnprocessableEntity || strings.Contains(description.Body.String(), credential) {
		t.Errorf("credential description update = %d %s, want safe 422 refusal", description.Code, description.Body.String())
	}
	var afterDescription string
	dbfx.QueryRow(t, `SELECT COALESCE(description, '') FROM issue WHERE id = $1`, issueID).Scan(&afterDescription)
	if afterDescription != original {
		t.Errorf("description after refusal = %q, want original %q", afterDescription, original)
	}

	batch := testutil.Call(t, testHandler.BatchUpdateIssues, newRequest(http.MethodPut,
		"/api/issues/batch", map[string]any{"issue_ids": []string{issueID}, "updates": map[string]any{"description": "credential " + credential}}))
	if batch.Code != http.StatusUnprocessableEntity || strings.Contains(batch.Body.String(), credential) {
		t.Errorf("credential batch update = %d %s, want safe 422 refusal", batch.Code, batch.Body.String())
	}
	var afterBatch string
	dbfx.QueryRow(t, `SELECT COALESCE(description, '') FROM issue WHERE id = $1`, issueID).Scan(&afterBatch)
	if afterBatch != original {
		t.Errorf("description after batch refusal = %q, want original %q", afterBatch, original)
	}
}

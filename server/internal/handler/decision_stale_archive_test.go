package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func staleCall(test *testing.T, method, path, body string, handlerFunc http.HandlerFunc) *testutil.Response {
	test.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("X-User-ID", testUserID)
	request = withChatTestWorkspaceCtx(test, request)
	return testutil.Call(test, handlerFunc, request)
}

func openIDs(test *testing.T, scope string) []string {
	test.Helper()
	path := "/api/decisions/open"
	if scope != "" {
		path += "?scope=" + scope
	}
	var open []struct {
		ID string `json:"id"`
	}
	staleCall(test, http.MethodGet, path, "", testHandler.ListOpenDecisions).Want(http.StatusOK).JSON(&open)
	ids := make([]string, len(open))
	for i, o := range open {
		ids[i] = o.ID
	}
	return ids
}

func hasID(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func TestOpenDecisionsHidePausedProjectCardsFromDefaultList(test *testing.T) {
	resetDecisionLease(test)
	fixture := newCardFixture(test)
	dbfx.Exec(test, `UPDATE decision_request SET human_user_id = $2 WHERE id = $1`, fixture.decision.ID, testUserID)
	id := uuidToString(fixture.decision.ID)
	if !hasID(openIDs(test, ""), id) {
		test.Fatal("control: card of an issue with no project must be in the default list")
	}
	projectID := dbfx.Insert(test, "project", testutil.Cols{"workspace_id": testWorkspaceID, "title": "Paused work", "status": "paused"})
	test.Cleanup(func() {
		dbfx.Exec(test, `UPDATE issue SET project_id = NULL WHERE id = $1`, fixture.issueID)
		dbfx.Exec(test, `DELETE FROM project WHERE id = $1`, projectID)
	})
	dbfx.Exec(test, `UPDATE issue SET project_id = $1 WHERE id = $2`, projectID, fixture.issueID)

	if hasID(openIDs(test, ""), id) || hasID(openIDs(test, "active"), id) {
		test.Error("paused-project card still in the active list")
	}
	if !hasID(openIDs(test, "paused_parked"), id) || !hasID(openIDs(test, "all"), id) {
		test.Error("paused-project card missing from paused_parked/all")
	}
	var counts openDecisionCountsResponse
	staleCall(test, http.MethodGet, "/api/decisions/open/counts", "", testHandler.CountOpenDecisions).Want(http.StatusOK).JSON(&counts)
	if counts.PausedParked < 1 || counts.Total != counts.Active+counts.PausedParked {
		test.Errorf("counts = %+v, want paused_parked >= 1 and total = active + paused_parked", counts)
	}
	staleCall(test, http.MethodGet, "/api/decisions/open?scope=bogus", "", testHandler.ListOpenDecisions).Want(http.StatusBadRequest)
}

func TestOpenDecisionsHideReadinessParkedCardsByName(test *testing.T) {
	resetDecisionLease(test)
	fixture := newCardFixture(test)
	dbfx.Exec(test, `UPDATE decision_request SET human_user_id = $2 WHERE id = $1`, fixture.decision.ID, testUserID)
	id := uuidToString(fixture.decision.ID)
	propertyID := dbfx.Insert(test, "issue_property", testutil.Cols{"workspace_id": testWorkspaceID, "name": "Readiness", "type": "select", "config": `{"options":[{"id":"opt-ready","name":"ready"},{"id":"opt-parked","name":"parked"}]}`})
	test.Cleanup(func() {
		dbfx.Exec(test, `UPDATE issue SET properties = '{}'::jsonb WHERE id = $1`, fixture.issueID)
		dbfx.Exec(test, `DELETE FROM issue_property WHERE id = $1`, propertyID)
	})
	dbfx.Exec(test, `UPDATE issue SET properties = jsonb_build_object($1::text, 'opt-ready') WHERE id = $2`, propertyID, fixture.issueID)
	if !hasID(openIDs(test, ""), id) {
		test.Fatal("Readiness=ready card must stay active")
	}
	dbfx.Exec(test, `UPDATE issue SET properties = jsonb_build_object($1::text, 'opt-parked') WHERE id = $2`, propertyID, fixture.issueID)
	if hasID(openIDs(test, ""), id) || !hasID(openIDs(test, "paused_parked"), id) {
		test.Error("Readiness=parked card must leave the active list and show under paused_parked")
	}
}

func TestArchiveStaleDecisionsPreviewThenCancelWithAudit(test *testing.T) {
	resetDecisionLease(test)
	fixture := newCardFixture(test)
	dbfx.Exec(test, `UPDATE decision_request SET human_user_id = $2 WHERE id = $1`, fixture.decision.ID, testUserID)
	id := uuidToString(fixture.decision.ID)
	projectID := dbfx.Insert(test, "project", testutil.Cols{"workspace_id": testWorkspaceID, "title": "Paused work", "status": "paused"})
	test.Cleanup(func() {
		dbfx.Exec(test, `UPDATE issue SET project_id = NULL WHERE id = $1`, fixture.issueID)
		dbfx.Exec(test, `DELETE FROM project WHERE id = $1`, projectID)
	})
	dbfx.Exec(test, `UPDATE issue SET project_id = $1 WHERE id = $2`, projectID, fixture.issueID)

	var preview archiveStaleResponse
	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", `{"scope":"paused_parked","dry_run":true}`, testHandler.ArchiveStaleDecisions).Want(http.StatusOK).JSON(&preview)
	if preview.Count < 1 || preview.Archived != 0 || !preview.DryRun {
		test.Fatalf("preview = %+v, want count >= 1, archived 0", preview)
	}
	if !hasID(openIDs(test, "paused_parked"), id) {
		test.Fatal("dry run must not cancel anything")
	}

	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", `{"scope":"paused_parked"}`, testHandler.ArchiveStaleDecisions).Want(http.StatusBadRequest)
	confirm, _ := json.Marshal(map[string]any{"scope": "paused_parked", "expected_ids": preview.IDs})
	var done archiveStaleResponse
	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", string(confirm), testHandler.ArchiveStaleDecisions).Want(http.StatusOK).JSON(&done)
	if done.Archived != preview.Count || len(done.FailedIDs) != 0 {
		test.Fatalf("archive = %+v, want %d archived, none failed", done, preview.Count)
	}
	var status, reason, note string
	dbfx.QueryRow(test, `SELECT status, COALESCE(cancel_reason, ''), withdraw_reason FROM decision_request WHERE id = $1`, fixture.decision.ID).Scan(&status, &reason, &note)
	if status != "cancelled" || reason != "stale_archived" || !strings.Contains(note, "Archived as stale") {
		test.Errorf("card = %s/%s/%q, want cancelled/stale_archived with audit note", status, reason, note)
	}
	if hasID(openIDs(test, "all"), id) {
		test.Error("archived card still open")
	}
}

func TestArchiveStaleDecisionsRejectsBadScope(test *testing.T) {
	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", `{"scope":"everything"}`, testHandler.ArchiveStaleDecisions).Want(http.StatusBadRequest)
	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", `{"scope":"older_than_days"}`, testHandler.ArchiveStaleDecisions).Want(http.StatusBadRequest)
}

// A card that turns stale between the preview and the confirm must not be cancelled unseen.
func TestArchiveStaleDecisionsRefusesWhenSetChangedSincePreview(test *testing.T) {
	resetDecisionLease(test)
	fixture := newCardFixture(test)
	dbfx.Exec(test, `UPDATE decision_request SET human_user_id = $2 WHERE id = $1`, fixture.decision.ID, testUserID)
	id := uuidToString(fixture.decision.ID)

	var preview archiveStaleResponse
	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", `{"scope":"paused_parked","dry_run":true}`, testHandler.ArchiveStaleDecisions).Want(http.StatusOK).JSON(&preview)
	if hasID(preview.IDs, id) {
		test.Fatal("control: card is not stale yet")
	}
	projectID := dbfx.Insert(test, "project", testutil.Cols{"workspace_id": testWorkspaceID, "title": "Paused work", "status": "paused"})
	test.Cleanup(func() {
		dbfx.Exec(test, `UPDATE issue SET project_id = NULL WHERE id = $1`, fixture.issueID)
		dbfx.Exec(test, `DELETE FROM project WHERE id = $1`, projectID)
	})
	dbfx.Exec(test, `UPDATE issue SET project_id = $1 WHERE id = $2`, projectID, fixture.issueID)

	confirm, _ := json.Marshal(map[string]any{"scope": "paused_parked", "expected_ids": preview.IDs})
	staleCall(test, http.MethodPost, "/api/decisions/open/archive-stale", string(confirm), testHandler.ArchiveStaleDecisions).Want(http.StatusConflict)
	if !hasID(openIDs(test, "paused_parked"), id) {
		test.Error("refused confirm must leave the newly stale card open")
	}
}

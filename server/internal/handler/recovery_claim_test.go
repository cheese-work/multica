package handler

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func seedStaleRecoveryClaim(t *testing.T, state string) (claimID, failedTaskID string) {
	t.Helper()
	dbfx.QueryRow(t, `
		INSERT INTO recovery_claim (workspace_id, issue_id, failed_task_id, lineage_root_task_id, mode, state, claimed_at)
		VALUES ($1, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'fresh_replay', $2, now() - interval '1 hour')
		RETURNING id::text, failed_task_id::text`, testWorkspaceID, state).Scan(&claimID, &failedTaskID)
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM recovery_claim WHERE id = $1`, claimID) })
	return claimID, failedTaskID
}

func recoveryClaimState(t *testing.T, id string) string {
	t.Helper()
	var state string
	dbfx.QueryRow(t, `SELECT state FROM recovery_claim WHERE id = $1`, id).Scan(&state)
	return state
}

func recoveryClaimsRequest(userID, method, path string, body any) *http.Request {
	req := newRequestAs(userID, method, "/api/workspaces/"+testWorkspaceID+path, body)
	return withURLParams(req, "id", testWorkspaceID)
}

func TestListRecoveryClaims(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	claimID, failed := seedStaleRecoveryClaim(t, "ambiguous")

	memberID, _ := addWorkflowTestMember(t, "claims-member")
	testutil.Call(t, testHandler.ListRecoveryClaims, recoveryClaimsRequest(memberID, "GET", "/recovery-claims", nil)).Want(http.StatusForbidden)

	machine := recoveryClaimsRequest(testUserID, "GET", "/recovery-claims", nil)
	machine.Header.Set("X-Actor-Source", "task_token")
	testutil.Call(t, testHandler.ListRecoveryClaims, machine).Want(http.StatusForbidden)

	var out struct {
		Claims []RecoveryClaimResponse `json:"claims"`
	}
	testutil.Call(t, testHandler.ListRecoveryClaims, recoveryClaimsRequest(testUserID, "GET", "/recovery-claims", nil)).Want(http.StatusOK).JSON(&out)
	for _, c := range out.Claims {
		if c.ID != claimID {
			continue
		}
		if c.State != "ambiguous" || !c.Paced || c.FailedTaskID != failed || !c.Stale || c.Live || c.AgeSeconds < 3000 || c.SuccessorTaskID != nil {
			t.Fatalf("claim = %+v, want a stale, not-live ambiguous claim about an hour old", c)
		}
		return
	}
	t.Fatalf("claim %s missing from %d listed claims", claimID, len(out.Claims))
}

// A page of open claims ends with a cursor; following it reaches the claims
// behind the page, so a stale occupant is never hidden by older live ones.
func TestListRecoveryClaimsPaginates(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	want := map[string]bool{}
	for i := 0; i < 5; i++ {
		id, _ := seedStaleRecoveryClaim(t, "ambiguous")
		want[id] = true
	}
	type page struct {
		Claims     []RecoveryClaimResponse `json:"claims"`
		NextCursor *string                 `json:"next_cursor"`
	}
	seen := map[string]bool{}
	path, pages := "/recovery-claims?limit=2", 0
	for {
		var out page
		req := recoveryClaimsRequest(testUserID, "GET", path, nil)
		testutil.Call(t, testHandler.ListRecoveryClaims, req).Want(http.StatusOK).JSON(&out)
		pages++
		if len(out.Claims) > 2 {
			t.Fatalf("page %d has %d claims, want at most 2", pages, len(out.Claims))
		}
		for _, c := range out.Claims {
			if seen[c.ID] {
				t.Fatalf("claim %s listed twice", c.ID)
			}
			seen[c.ID] = true
		}
		if out.NextCursor == nil {
			break
		}
		path = "/recovery-claims?limit=2&cursor=" + url.QueryEscape(*out.NextCursor)
	}
	for id := range want {
		if !seen[id] {
			t.Fatalf("claim %s never listed across %d pages", id, pages)
		}
	}
	if pages < 3 {
		t.Fatalf("walked %d pages, want at least 3 for 5+ claims at limit 2", pages)
	}

	testutil.Call(t, testHandler.ListRecoveryClaims,
		recoveryClaimsRequest(testUserID, "GET", "/recovery-claims?cursor=not-a-cursor", nil)).Want(http.StatusBadRequest)
}

func TestReconcileRecoveryClaims(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	one, _ := seedStaleRecoveryClaim(t, "ambiguous")
	other, _ := seedStaleRecoveryClaim(t, "ambiguous")

	memberID, _ := addWorkflowTestMember(t, "claims-reconcile-member")
	testutil.Call(t, testHandler.ReconcileRecoveryClaims, recoveryClaimsRequest(memberID, "POST", "/recovery-claims/reconcile", nil)).Want(http.StatusForbidden)
	if got := recoveryClaimState(t, one); got != "ambiguous" {
		t.Fatalf("refused request changed the claim to %q", got)
	}

	testutil.Call(t, testHandler.ReconcileRecoveryClaims,
		recoveryClaimsRequest(testUserID, "POST", "/recovery-claims/reconcile", map[string]string{"claim_id": "not-a-uuid"})).Want(http.StatusBadRequest)

	var out struct {
		Reconciled int  `json:"reconciled"`
		More       bool `json:"more"`
	}
	testutil.Call(t, testHandler.ReconcileRecoveryClaims,
		recoveryClaimsRequest(testUserID, "POST", "/recovery-claims/reconcile", map[string]string{"claim_id": one})).Want(http.StatusOK).JSON(&out)
	if out.Reconciled != 1 || recoveryClaimState(t, one) != "reconciled" || recoveryClaimState(t, other) != "ambiguous" {
		t.Fatalf("reconciled=%d one=%q other=%q, want only the named claim reconciled",
			out.Reconciled, recoveryClaimState(t, one), recoveryClaimState(t, other))
	}

	before := len(auditRowsFor(t, "workspace.recovery_claim.reconcile", testWorkspaceID))
	testutil.Call(t, testHandler.ReconcileRecoveryClaims, recoveryClaimsRequest(testUserID, "POST", "/recovery-claims/reconcile", nil)).Want(http.StatusOK).JSON(&out)
	if out.Reconciled < 1 || out.More || recoveryClaimState(t, other) != "reconciled" {
		t.Fatalf("reconciled=%d other=%q, want the remaining claim reconciled", out.Reconciled, recoveryClaimState(t, other))
	}
	if after := len(auditRowsFor(t, "workspace.recovery_claim.reconcile", testWorkspaceID)); after != before+1 {
		t.Fatalf("audit rows = %d, want %d", after, before+1)
	}
}

package handler

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12341 (CHE-12334 part 3): GET /api/github/pull-requests/gate-checks reads
// the stored checks of a head for the in_review gate. Facts only.

type gateChecksBody struct {
	Repo         string `json:"repo"`
	HeadSHA      string `json:"head_sha"`
	Linked       bool   `json:"linked"`
	HeadCurrent  bool   `json:"head_current"`
	ChecksRollup string `json:"checks_rollup"`
	CIGreen      bool   `json:"ci_green"`
	CIReason     string `json:"ci_reason"`
	SecurityGate struct {
		State   string `json:"state"`
		Success bool   `json:"success"`
	} `json:"security_gate"`
	Pass bool `json:"pass"`
}

// newGateChecksFixture stores a linked PR whose snapshot is for signersTestHead
// fetched just now with the given rollup, and returns its issue, number and id.
func newGateChecksFixture(t *testing.T, rollup string) (issueID string, number int, prID string) {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	number = 92000 + int(time.Now().UnixNano()%1000)
	issueID = dbfx.Issue(t, "pr gate checks endpoint")
	if err := testPool.QueryRow(context.Background(), `INSERT INTO github_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, head_sha, snapshot_head_sha, snapshot_fetched_at, checks_rollup_state)
		VALUES ($1, 1, 'acme', 'widget', $2, 'gate PR', 'open', 'https://example.test/pr', now(), now(), $3, $3, now(), $4)
		RETURNING id::text`, testWorkspaceID, number, signersTestHead, rollup).Scan(&prID); err != nil {
		t.Fatalf("seed PR: %v", err)
	}
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, issueID, prID)
	t.Cleanup(func() {
		ctx := context.Background()
		testPool.Exec(ctx, `DELETE FROM github_pull_request_check_run WHERE pr_id = $1`, prID)
		testPool.Exec(ctx, `DELETE FROM issue_pull_request WHERE pull_request_id = $1`, prID)
		testPool.Exec(ctx, `DELETE FROM github_pull_request WHERE id = $1`, prID)
	})
	return issueID, number, prID
}

func seedGateCheck(t *testing.T, prID string, ordinal int, name, status, conclusion string, statusContext bool) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, is_status_context)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7)`, prID, signersTestHead, ordinal, name, status, conclusion, statusContext)
}

func gateChecksRequest(issue string, number int, head string) *http.Request {
	q := url.Values{"repo": {"acme/widget"}, "pr": {strconv.Itoa(number)}, "head": {head}, "issue": {issue}}
	return newRequest(http.MethodGet, "/api/github/pull-requests/gate-checks?"+q.Encode(), nil)
}

func getGateChecks(t *testing.T, issue string, number int, head string) gateChecksBody {
	t.Helper()
	var got gateChecksBody
	testutil.Call(t, testHandler.GetPullRequestGateChecks, gateChecksRequest(issue, number, head)).Want(http.StatusOK).JSON(&got)
	return got
}

func TestGetPullRequestGateChecksRedNewestRunFails(t *testing.T) {
	issue, number, prID := newGateChecksFixture(t, "FAILURE")
	seedGateCheck(t, prID, 0, "build", "completed", "failure", false)
	seedGateCheck(t, prID, 1, "security-gate", "completed", "success", true)
	got := getGateChecks(t, issue, number, signersTestHead)
	if got.CIGreen || got.Pass || got.CIReason == "" {
		t.Fatalf("result = %+v, want ci_green=false, pass=false and a reason", got)
	}
	if !got.SecurityGate.Success {
		t.Fatalf("security_gate = %+v, want success", got.SecurityGate)
	}
}

func TestGetPullRequestGateChecksSecurityGateNotSuccessFails(t *testing.T) {
	issue, number, prID := newGateChecksFixture(t, "PENDING")
	seedGateCheck(t, prID, 0, "build", "completed", "success", false)
	seedGateCheck(t, prID, 1, "security-gate", "in_progress", "", true)
	got := getGateChecks(t, issue, number, signersTestHead)
	if got.SecurityGate.Success || got.SecurityGate.State != "pending" || got.Pass {
		t.Fatalf("result = %+v, want security_gate pending and pass=false", got)
	}
}

func TestGetPullRequestGateChecksBothOkPasses(t *testing.T) {
	issue, number, prID := newGateChecksFixture(t, "SUCCESS")
	seedGateCheck(t, prID, 0, "build", "completed", "success", false)
	seedGateCheck(t, prID, 1, "security-gate", "completed", "success", true)
	got := getGateChecks(t, issue, number, signersTestHead)
	if !got.CIGreen || !got.SecurityGate.Success || !got.Pass || !got.Linked || !got.HeadCurrent {
		t.Fatalf("result = %+v, want ci_green, security_gate.success, pass, linked and head_current", got)
	}
}

func TestGetPullRequestGateChecksStaleGreenSnapshotDoesNotPass(t *testing.T) {
	issue, number, prID := newGateChecksFixture(t, "SUCCESS")
	seedGateCheck(t, prID, 0, "build", "completed", "success", false)
	seedGateCheck(t, prID, 1, "security-gate", "completed", "success", true)
	dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = now() - interval '1 hour' WHERE id = $1`, prID)
	got := getGateChecks(t, issue, number, signersTestHead)
	if got.CIGreen || got.Pass || !strings.Contains(got.CIReason, "refresh") {
		t.Fatalf("result = %+v, want ci_green=false, pass=false and a refresh reason", got)
	}
}

func TestGetPullRequestGateChecksRefusesAnOlderHeadAndAnUnlinkedIssue(t *testing.T) {
	issue, number, prID := newGateChecksFixture(t, "SUCCESS")
	seedGateCheck(t, prID, 0, "build", "completed", "success", false)
	seedGateCheck(t, prID, 1, "security-gate", "completed", "success", true)
	older := "ffffffffffffffffffffffffffffffffffffffff"
	if got := getGateChecks(t, issue, number, older); got.Pass || got.HeadCurrent {
		t.Fatalf("an older head passed: %+v", got)
	}
	other := dbfx.Issue(t, "unlinked")
	testutil.Call(t, testHandler.GetPullRequestGateChecks, gateChecksRequest(other, number, signersTestHead)).Want(http.StatusConflict)
	testutil.Call(t, testHandler.GetPullRequestGateChecks, gateChecksRequest(issue, number+1, signersTestHead)).Want(http.StatusNotFound)
}

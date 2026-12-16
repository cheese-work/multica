package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-13084: a person mints, lists and revokes a one-time protected-path
// exception for one issue, one branch and one commit. The daemon reads the live
// ones for a task. No agent credential reaches any write.

const exceptionBranch = "agent/e5-engineer/che-13084-7f2e8c31fe34"

type exceptionJSON struct {
	ID        string                    `json:"id"`
	RepoID    string                    `json:"repo_id"`
	IssueID   string                    `json:"issue_id"`
	Name      string                    `json:"name"`
	Branch    string                    `json:"branch"`
	HeadSHA   string                    `json:"head_sha"`
	Paths     []string                  `json:"paths"`
	Pins      map[string]broker.PathPin `json:"pins"`
	Reason    string                    `json:"reason"`
	CreatedAt string                    `json:"created_at"`
	ExpiresAt string                    `json:"expires_at"`
	RevokedAt *string                   `json:"revoked_at"`
	Active    bool                      `json:"active"`
}

func validExceptionBody() map[string]any {
	return map[string]any{
		"repo_id": "129714106", "branch": exceptionBranch, "head_sha": sha40, "paths": []string{"AGENTS.md"},
		"ttl_seconds": 1800, "reason": "CHE-12848 upstream AGENTS.md line, reviewed",
	}
}

func postException(t *testing.T, issueID string, body map[string]any, tweak func(*http.Request)) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest("POST", "/api/issues/"+issueID+"/protected-path-grants", body), "id", issueID)
	if tweak != nil {
		tweak(req)
	}
	return testutil.Call(t, testHandler.CreateProtectedPathException, req)
}

func listExceptions(t *testing.T, issueID, query string, tweak func(*http.Request)) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest("GET", "/api/issues/"+issueID+"/protected-path-grants"+query, nil), "id", issueID)
	if tweak != nil {
		tweak(req)
	}
	return testutil.Call(t, testHandler.ListIssueProtectedPathExceptions, req)
}

func revokeException(t *testing.T, issueID, grantID string, tweak func(*http.Request)) *testutil.Response {
	t.Helper()
	req := withURLParams(newRequest("DELETE", "/api/issues/"+issueID+"/protected-path-grants/"+grantID, nil), "id", issueID, "grantId", grantID)
	if tweak != nil {
		tweak(req)
	}
	return testutil.Call(t, testHandler.RevokeProtectedPathException, req)
}

func daemonExceptions(t *testing.T, taskID string) []exceptionJSON {
	t.Helper()
	req := withURLParam(newOwnerDaemonRequest("GET", "/api/daemon/tasks/"+taskID+"/protected-path-exceptions", nil), "taskId", taskID)
	var got struct {
		Exceptions []exceptionJSON `json:"exceptions"`
	}
	testutil.Call(t, testHandler.GetDaemonTaskProtectedPathExceptions, req).Want(http.StatusOK).JSON(&got)
	return got.Exceptions
}

func exceptionRows(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM run_capability_grant WHERE issue_id = $1 AND pinned_branch IS NOT NULL`, issueID)
}

func mintException(t *testing.T, issueID string) exceptionJSON {
	t.Helper()
	var got exceptionJSON
	postException(t, issueID, validExceptionBody(), nil).Want(http.StatusCreated).JSON(&got)
	return got
}

func TestProtectedPathExceptionMintBindsBranchShaPathsAndTTL(t *testing.T) {
	issueID := dbfx.Issue(t, "exception target")
	before := time.Now()
	got := mintException(t, issueID)
	if got.ID == "" || got.IssueID != issueID || got.Name != "default" || got.RepoID != "129714106" || got.Branch != exceptionBranch || got.HeadSHA != sha40 ||
		len(got.Paths) != 1 || got.Paths[0] != "AGENTS.md" || !got.Active || got.RevokedAt != nil {
		t.Fatalf("response = %+v", got)
	}
	exp, err := time.Parse(time.RFC3339, got.ExpiresAt)
	if err != nil || exp.Before(before.Add(29*time.Minute)) || exp.After(time.Now().Add(31*time.Minute)) {
		t.Fatalf("expires_at %q (%v) is not about 30 minutes out", got.ExpiresAt, err)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM run_capability_grant WHERE id = $1 AND scopes = ARRAY['protected_paths:default'] AND pinned_branch = $2 AND pinned_head_sha = $3 AND pinned_repo_id = '129714106' AND pinned_paths = ARRAY['AGENTS.md'] AND revoked_at IS NULL`,
		got.ID, exceptionBranch, sha40); n != 1 {
		t.Fatalf("stored rows = %d, want 1", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM workspace_audit_event WHERE kind = 'issue.protected_path_exception.create' AND target_id = $1`, issueID); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
	// The global policy is untouched.
	if n := dbfx.Count(t, `SELECT count(*) FROM protected_path_policy WHERE workspace_id = $1`, testWorkspaceID); n != 0 {
		t.Fatalf("a policy row exists after the mint: %d", n)
	}
}

func TestProtectedPathExceptionDefaultsToOneHour(t *testing.T) {
	issueID := dbfx.Issue(t, "exception default ttl")
	body := validExceptionBody()
	delete(body, "ttl_seconds")
	var got exceptionJSON
	postException(t, issueID, body, nil).Want(http.StatusCreated).JSON(&got)
	exp, _ := time.Parse(time.RFC3339, got.ExpiresAt)
	if d := time.Until(exp); d < 59*time.Minute || d > time.Hour {
		t.Fatalf("default ttl = %v, want just under 1h", d)
	}
}

func TestProtectedPathExceptionRefusesEveryAgentCredential(t *testing.T) {
	issueID := dbfx.Issue(t, "exception agent target")
	agentID := seededReadyAgentID(t)
	taskID := createHandlerTestTaskForAgent(t, agentID)
	live := mintException(t, issueID)
	cases := map[string]func(*http.Request){
		"member-owned agent with task headers": func(r *http.Request) {
			r.Header.Set("X-Agent-ID", agentID)
			r.Header.Set("X-Task-ID", taskID)
		},
		"task token": func(r *http.Request) {
			r.Header.Set("X-Actor-Source", "task_token")
			r.Header.Set("X-Agent-ID", agentID)
		},
		"cloud pat": func(r *http.Request) { r.Header.Set("X-Actor-Source", "cloud_pat") },
	}
	for name, tweak := range cases {
		postException(t, issueID, validExceptionBody(), tweak).Want(http.StatusForbidden)
		listExceptions(t, issueID, "", tweak).Want(http.StatusForbidden)
		revokeException(t, issueID, live.ID, tweak).Want(http.StatusForbidden)
		if n := exceptionRows(t, issueID); n != 1 {
			t.Fatalf("%s: rows = %d, want only the person's grant", name, n)
		}
		if n := dbfx.Count(t, `SELECT count(*) FROM run_capability_grant WHERE id = $1 AND revoked_at IS NULL`, live.ID); n != 1 {
			t.Fatalf("%s: an agent revoked the grant", name)
		}
	}
}

func TestProtectedPathExceptionRefusesPlainMember(t *testing.T) {
	issueID := dbfx.Issue(t, "exception plain member")
	live := mintException(t, issueID)
	userID := dbfx.User(t, "Plain Member", "plain-member-exception@example.com")
	dbfx.Member(t, testWorkspaceID, userID, "member")
	as := func(r *http.Request) { r.Header.Set("X-User-ID", userID) }
	postException(t, issueID, validExceptionBody(), as).Want(http.StatusForbidden)
	listExceptions(t, issueID, "", as).Want(http.StatusForbidden)
	revokeException(t, issueID, live.ID, as).Want(http.StatusForbidden)
	if n := exceptionRows(t, issueID); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

func TestProtectedPathExceptionValidation(t *testing.T) {
	issueID := dbfx.Issue(t, "exception validation")
	mutate := func(k string, v any) map[string]any { b := validExceptionBody(); b[k] = v; return b }
	manyPaths := make([]string, 17)
	for i := range manyPaths {
		manyPaths[i] = "docs/f" + string(rune('a'+i)) + ".md"
	}
	cases := map[string]map[string]any{
		"no branch":             mutate("branch", ""),
		"full ref":              mutate("branch", "refs/heads/main"),
		"dotdot branch":         mutate("branch", "a/../b"),
		"branch with space":     mutate("branch", "a b"),
		"branch trailing slash": mutate("branch", "a/"),
		"no sha":                mutate("head_sha", ""),
		"short sha":             mutate("head_sha", "abc123"),
		"upper sha":             mutate("head_sha", "0123456789ABCDEF0123456789ABCDEF01234567"),
		"no paths":              mutate("paths", []string{}),
		"too many paths":        mutate("paths", manyPaths),
		"absolute path":         mutate("paths", []string{"/AGENTS.md"}),
		"dotdot path":           mutate("paths", []string{"a/../AGENTS.md"}),
		"empty path":            mutate("paths", []string{""}),
		"ttl zero":              mutate("ttl_seconds", 0),
		"ttl negative":          mutate("ttl_seconds", -5),
		"ttl over one hour":     mutate("ttl_seconds", 3601),
		"empty reason":          mutate("reason", " "),
		"reason too long":       mutate("reason", strings.Repeat("x", 1001)),
		"bad policy name":       mutate("name", "../x"),
		"unenforced policy":     mutate("name", "other-policy"),
		"no repo id":            mutate("repo_id", ""),
		"repo id not numeric":   mutate("repo_id", "acme/widget"),
		"repo id leading zero":  mutate("repo_id", "012"),
		"malformed bracket":     mutate("paths", []string{"docs/[x"}),
		"malformed in a list":   mutate("paths", []string{"AGENTS.md", "docs/[x"}),
		"malformed escape":      mutate("paths", []string{"docs/\\"}),
		"empty segment":         mutate("paths", []string{"docs//a.md"}),
		"unknown field":         mutate("granted_by_member_id", "00000000-0000-0000-0000-000000000000"),
	}
	for name, body := range cases {
		postException(t, issueID, body, nil).Want(http.StatusBadRequest)
		if n := exceptionRows(t, issueID); n != 0 {
			t.Fatalf("%s: rejected write left %d rows", name, n)
		}
	}
}

func TestProtectedPathExceptionIssueFromAnotherWorkspaceIs404(t *testing.T) {
	otherWS := dbfx.Workspace(t, "Exception Other", "exception-other-ws")
	otherIssue := dbfx.Issue(t, "foreign issue", testutil.Cols{"workspace_id": otherWS})
	postException(t, otherIssue, validExceptionBody(), nil).Want(http.StatusNotFound)
	if n := exceptionRows(t, otherIssue); n != 0 {
		t.Fatalf("cross-workspace write left %d rows", n)
	}
}

func TestProtectedPathExceptionListAndRevoke(t *testing.T) {
	issueID := dbfx.Issue(t, "exception list revoke")
	live := mintException(t, issueID)
	gone := mintException(t, issueID)
	revokeException(t, issueID, gone.ID, nil).Want(http.StatusOK)
	// An expired grant, written the way a past mint would have been.
	dbfx.Exec(t, `INSERT INTO run_capability_grant (workspace_id, issue_id, scopes, granted_by_member_id, created_at, expires_at, reason, pinned_head_sha, pinned_branch, pinned_paths, pinned_repo_id)
		SELECT $1, $2, ARRAY['protected_paths:default'], id, now() - interval '2 hours', now() - interval '1 hour', 'old', $3, $4, ARRAY['AGENTS.md'], '129714106' FROM member WHERE workspace_id = $1 LIMIT 1`,
		testWorkspaceID, issueID, sha40, exceptionBranch)
	// A plain grant with no branch is not an exception and is never listed.
	postGrant(t, issueID, validGrantBody(), nil).Want(http.StatusCreated)

	var active struct {
		Exceptions []exceptionJSON `json:"exceptions"`
	}
	listExceptions(t, issueID, "", nil).Want(http.StatusOK).JSON(&active)
	if len(active.Exceptions) != 1 || active.Exceptions[0].ID != live.ID || !active.Exceptions[0].Active {
		t.Fatalf("active list = %+v, want only %s", active.Exceptions, live.ID)
	}
	var all struct {
		Exceptions []exceptionJSON `json:"exceptions"`
	}
	listExceptions(t, issueID, "?include_inactive=true", nil).Want(http.StatusOK).JSON(&all)
	if len(all.Exceptions) != 3 {
		t.Fatalf("full list has %d, want 3 (live, revoked, expired)", len(all.Exceptions))
	}
	for _, e := range all.Exceptions {
		if e.Active != (e.ID == live.ID) {
			t.Fatalf("%s active = %v", e.ID, e.Active)
		}
		if e.ID == gone.ID && e.RevokedAt == nil {
			t.Fatal("revoked grant lists no revoked_at")
		}
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM workspace_audit_event WHERE kind = 'issue.protected_path_exception.revoke' AND target_id = $1`, issueID); n != 1 {
		t.Fatalf("revoke audit rows = %d, want 1", n)
	}
	revokeException(t, issueID, gone.ID, nil).Want(http.StatusNotFound) // already revoked
}

func TestProtectedPathExceptionRevokeIsScopedToItsIssue(t *testing.T) {
	issueA := dbfx.Issue(t, "exception revoke A")
	issueB := dbfx.Issue(t, "exception revoke B")
	a := mintException(t, issueA)
	revokeException(t, issueB, a.ID, nil).Want(http.StatusNotFound)
	// A plain capability grant is not revocable through this route.
	var plain struct {
		ID string `json:"id"`
	}
	postGrant(t, issueA, validGrantBody(), nil).Want(http.StatusCreated).JSON(&plain)
	revokeException(t, issueA, plain.ID, nil).Want(http.StatusNotFound)
	revokeException(t, issueA, "not-a-uuid", nil).Want(http.StatusBadRequest)
	if n := dbfx.Count(t, `SELECT count(*) FROM run_capability_grant WHERE issue_id = $1 AND revoked_at IS NOT NULL`, issueA); n != 0 {
		t.Fatalf("%d grants revoked, want 0", n)
	}
}

func TestProtectedPathExceptionWorkspaceList(t *testing.T) {
	issueID := dbfx.Issue(t, "exception workspace list")
	live := mintException(t, issueID)
	req := withURLParam(newRequest("GET", "/api/workspaces/"+testWorkspaceID+"/protected-path-grants", nil), "id", testWorkspaceID)
	var got struct {
		Exceptions []exceptionJSON `json:"exceptions"`
	}
	testutil.Call(t, testHandler.ListWorkspaceProtectedPathExceptions, req).Want(http.StatusOK).JSON(&got)
	found := false
	for _, e := range got.Exceptions {
		if e.ID == live.ID && e.IssueID == issueID {
			found = true
		}
		if !e.Active {
			t.Fatalf("workspace list holds an inactive grant %+v", e)
		}
	}
	if !found {
		t.Fatalf("workspace list %+v lacks %s", got.Exceptions, live.ID)
	}
	agentID := seededReadyAgentID(t)
	agentReq := withURLParam(newRequest("GET", "/api/workspaces/"+testWorkspaceID+"/protected-path-grants", nil), "id", testWorkspaceID)
	agentReq.Header.Set("X-Agent-ID", agentID)
	agentReq.Header.Set("X-Task-ID", createHandlerTestTaskForAgent(t, agentID))
	testutil.Call(t, testHandler.ListWorkspaceProtectedPathExceptions, agentReq).Want(http.StatusForbidden)
}

func TestDaemonReadsOnlyLiveExceptionsOfTheTasksIssue(t *testing.T) {
	issueID := dbfx.Issue(t, "exception daemon read")
	otherIssue := dbfx.Issue(t, "exception daemon read other")
	agentID := seededReadyAgentID(t)
	taskID := createHandlerTestTaskForAgentOnIssue(t, agentID, issueID)
	if got := daemonExceptions(t, taskID); len(got) != 0 {
		t.Fatalf("no grants yet, got %+v", got)
	}
	live := mintException(t, issueID)
	revoked := mintException(t, issueID)
	revokeException(t, issueID, revoked.ID, nil).Want(http.StatusOK)
	mintException(t, otherIssue)
	postGrant(t, issueID, validGrantBody(), nil).Want(http.StatusCreated)
	dbfx.Exec(t, `INSERT INTO run_capability_grant (workspace_id, issue_id, scopes, granted_by_member_id, created_at, expires_at, reason, pinned_head_sha, pinned_branch, pinned_paths, pinned_repo_id)
		SELECT $1, $2, ARRAY['protected_paths:default'], id, now() - interval '2 hours', now() - interval '1 hour', 'old', $3, $4, ARRAY['AGENTS.md'], '129714106' FROM member WHERE workspace_id = $1 LIMIT 1`,
		testWorkspaceID, issueID, sha40, exceptionBranch)
	// A grant for another named policy is not the one the broker enforces. The
	// mint refuses to write one, so it can only exist as a stray row.
	dbfx.Exec(t, `INSERT INTO run_capability_grant (workspace_id, issue_id, scopes, granted_by_member_id, created_at, expires_at, reason, pinned_head_sha, pinned_branch, pinned_paths, pinned_repo_id)
		SELECT $1, $2, ARRAY['protected_paths:other-policy'], id, now(), now() + interval '30 minutes', 'stray', $3, $4, ARRAY['AGENTS.md'], '129714106' FROM member WHERE workspace_id = $1 LIMIT 1`,
		testWorkspaceID, issueID, sha40, exceptionBranch)

	got := daemonExceptions(t, taskID)
	if len(got) != 1 || got[0].ID != live.ID || got[0].RepoID != "129714106" || got[0].Branch != exceptionBranch || got[0].HeadSHA != sha40 || got[0].Paths[0] != "AGENTS.md" {
		t.Fatalf("daemon read = %+v, want only %s", got, live.ID)
	}
	// A task bound to no issue has no workspace scope, so the daemon read is 404.
	noIssue := createHandlerTestTaskForAgent(t, agentID)
	req := withURLParam(newOwnerDaemonRequest("GET", "/api/daemon/tasks/"+noIssue+"/protected-path-exceptions", nil), "taskId", noIssue)
	testutil.Call(t, testHandler.GetDaemonTaskProtectedPathExceptions, req).Want(http.StatusNotFound)
}

// An exception is for the push broker only: it must not elevate the run.
func TestProtectedPathExceptionDoesNotElevateTheRun(t *testing.T) {
	issueID := dbfx.Issue(t, "exception no elevation")
	agentID := seededReadyAgentID(t)
	taskID := createHandlerTestTaskForAgentOnIssue(t, agentID, issueID)
	mintException(t, issueID)
	got := testHandler.runProfileForTask(context.Background(), parseUUID(testWorkspaceID), parseUUID(issueID), parseUUID(taskID), nil)
	if got.Profile != "restricted" {
		t.Fatalf("profile = %q, want restricted", got.Profile)
	}
}

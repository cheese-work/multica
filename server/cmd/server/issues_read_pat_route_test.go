package main

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
)

// issuesReadFixture is a workspace with one visible issue (a comment and a run
// on it), one issue in a private project, and users of each role, each holding
// an issues:read PAT and an unscoped PAT.
type issuesReadFixture struct {
	t          *testing.T
	fx         *dbfx.Fixture
	issueID    string
	issueIdent string
	privateID  string
	projectID  string
}

func newIssuesReadFixture(t *testing.T) *issuesReadFixture {
	t.Helper()
	if testPool == nil {
		t.Skip("no database connection")
	}
	f := dbfx.New(testPool, testWorkspaceID, testUserID)
	f.WorkspaceID = f.Workspace(t, "Issues read", "issues-read-"+uuid.NewString(), dbfx.Cols{"issue_prefix": "IRD"})
	r := &issuesReadFixture{t: t, fx: f}
	r.issueID = f.Issue(t, "Visible issue", dbfx.Cols{"number": 1})
	r.issueIdent = "IRD-1"
	f.Comment(t, r.issueID, "A comment on the visible issue")
	runtimeID := f.Runtime(t, "issues-read-runtime")
	agentID := f.Agent(t, "issues-read-agent", runtimeID)
	f.Task(t, agentID, dbfx.Cols{"issue_id": r.issueID, "runtime_id": runtimeID, "status": "failed"})
	r.projectID = f.Project(t, "Private project", dbfx.Cols{"visibility": "private"})
	r.privateID = f.Issue(t, "Private issue", dbfx.Cols{"number": 2, "project_id": r.projectID})
	return r
}

// user adds a workspace user with role and returns its PAT with scopes.
func (r *issuesReadFixture) user(role string, scopes []string) (userID, token string) {
	r.t.Helper()
	userID = r.fx.User(r.t, "Issues read "+role, "issues-read-"+uuid.NewString()+"@test.invalid")
	r.fx.Member(r.t, r.fx.WorkspaceID, userID, role)
	return userID, r.pat(userID, scopes)
}

func (r *issuesReadFixture) pat(userID string, scopes []string) string {
	r.t.Helper()
	raw, err := auth.GeneratePATToken()
	if err != nil {
		r.t.Fatal(err)
	}
	if scopes == nil {
		scopes = []string{}
	}
	r.fx.Insert(r.t, "personal_access_token", dbfx.Cols{
		"user_id": userID, "name": "issues-read-test", "token_hash": auth.HashToken(raw), "token_prefix": raw[:12], "scopes": scopes,
	})
	return raw
}

func (r *issuesReadFixture) get(token, method, path string) (int, string) {
	r.t.Helper()
	req, err := http.NewRequest(method, testServer.URL+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Workspace-ID", r.fx.WorkspaceID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// counts reports the rows a read must never change in this workspace.
func (r *issuesReadFixture) counts() [3]int {
	r.t.Helper()
	var c [3]int
	c[0] = r.fx.Count(r.t, `SELECT count(*) FROM issue WHERE workspace_id = $1`, r.fx.WorkspaceID)
	c[1] = r.fx.Count(r.t, `SELECT count(*) FROM comment WHERE workspace_id = $1`, r.fx.WorkspaceID)
	c[2] = r.fx.Count(r.t, `SELECT count(*) FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id = $1)`, r.fx.WorkspaceID)
	return c
}

// An issues:read PAT of a member answers R1 to R5 through the real router with
// UUID and identifier ids, changes no issue, comment or run row, and is refused
// everywhere else, including by a write on a route it can read.
func TestIssuesReadPATThroughRouter(t *testing.T) {
	r := newIssuesReadFixture(t)
	_, token := r.user("member", []string{"issues:read"})

	before := r.counts()
	if before[0] != 2 || before[1] != 1 || before[2] != 1 {
		t.Fatalf("fixture counts = %v, want [2 1 1]", before)
	}
	for _, path := range []string{
		"/api/issues?limit=50&offset=0",
		"/api/issues/" + r.issueID,
		"/api/issues/" + r.issueIdent,
		"/api/issues/" + r.issueID + "/comments",
		"/api/issues/" + r.issueIdent + "/comments?roots_only=true",
		"/api/issues/" + r.issueID + "/task-runs",
		"/api/issues/" + r.issueIdent + "/task-runs",
		"/api/properties",
	} {
		if code, body := r.get(token, http.MethodGet, path); code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %s", path, code, body)
		}
	}
	// A read of one issue must return that issue.
	if code, body := r.get(token, http.MethodGet, "/api/issues/"+r.issueIdent); code != http.StatusOK || !strings.Contains(body, r.issueID) {
		t.Errorf("GET issue by identifier = %d, body lacks id %s: %s", code, r.issueID, body)
	}
	if after := r.counts(); after != before {
		t.Errorf("row counts [issue comment task] changed across reads: %v -> %v", before, after)
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/issues/search?q=Visible"},
		{http.MethodGet, "/api/issues/child-progress"},
		{http.MethodGet, "/api/issues/" + r.issueID + "/timeline"},
		{http.MethodGet, "/api/issues/" + r.issueID + "/metadata"},
		{http.MethodGet, "/api/issues/" + r.issueID + "/active-task"},
		{http.MethodGet, "/api/properties/" + uuid.NewString()},
		{http.MethodPost, "/api/issues/" + r.issueID + "/comments"},
		{http.MethodPut, "/api/issues/" + r.issueID},
		{http.MethodDelete, "/api/issues/" + r.issueID},
		{http.MethodPost, "/api/issues"},
		{http.MethodGet, "/api/tokens"},
		{http.MethodPost, "/api/tokens"},
		{http.MethodPost, "/api/tokens/current/renew"},
		{http.MethodGet, "/api/decisions/feed"},
		{http.MethodGet, "/api/me"},
		{http.MethodHead, "/api/issues/" + r.issueIdent},
	} {
		if code, body := r.get(token, tc.method, tc.path); code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403: %s", tc.method, tc.path, code, body)
		}
	}
	if after := r.counts(); after != before {
		t.Errorf("row counts changed after refused writes: %v -> %v", before, after)
	}
}

// The token reads what its owner can read and no more: a member outside a
// private project gets the same 404 with the scoped token as with an unscoped
// one, and a member inside it reads the issue.
func TestIssuesReadPATKeepsPrivateProjectRows(t *testing.T) {
	r := newIssuesReadFixture(t)
	outsider, scoped := r.user("member", []string{"issues:read"})
	unscoped := r.pat(outsider, nil)
	want, wantBody := r.get(unscoped, http.MethodGet, "/api/issues/"+r.privateID)
	if want != http.StatusNotFound {
		t.Fatalf("unscoped outsider read of a private issue = %d, want 404: %s", want, wantBody)
	}
	if code, body := r.get(scoped, http.MethodGet, "/api/issues/"+r.privateID); code != want {
		t.Errorf("scoped outsider read = %d, want %d (same as unscoped): %s", code, want, body)
	}
	if code, body := r.get(scoped, http.MethodGet, "/api/issues/"+r.privateID+"/comments"); code != http.StatusNotFound {
		t.Errorf("scoped outsider comments = %d, want 404: %s", code, body)
	}

	insider, insiderToken := r.user("member", []string{"issues:read"})
	r.fx.InsertNoID(t, "project_member", dbfx.Cols{"workspace_id": r.fx.WorkspaceID, "project_id": r.projectID, "user_id": insider}, "project_id = $1 AND user_id = $2", r.projectID, insider)
	if code, body := r.get(insiderToken, http.MethodGet, "/api/issues/"+r.privateID); code != http.StatusOK {
		t.Errorf("scoped project member read = %d, want 200: %s", code, body)
	}
}

// A guest stays narrowed by guestRoutes: R4 is not a guest route, so the
// issues:read token of a guest answers 403 there.
func TestIssuesReadPATOfGuestCannotReadTaskRuns(t *testing.T) {
	r := newIssuesReadFixture(t)
	guest, token := r.user("guest", []string{"issues:read"})
	unscoped := r.pat(guest, nil)
	path := "/api/issues/" + r.issueID + "/task-runs"
	if code, body := r.get(unscoped, http.MethodGet, path); code != http.StatusForbidden {
		t.Fatalf("unscoped guest task-runs = %d, want 403: %s", code, body)
	}
	if code, body := r.get(token, http.MethodGet, path); code != http.StatusForbidden {
		t.Errorf("scoped guest task-runs = %d, want 403: %s", code, body)
	}
}

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// wfSHA is the commit the test exceptions pin.
const wfSHA = "0123456789012345678901234567890123456789"

func TestDaemonWorkflowsPermissionShape(t *testing.T) {
	for name, tc := range map[string]struct {
		perms    map[string]string
		shape    bool
		requests bool
		plainOK  bool
	}{
		"exact exception set":        {map[string]string{"contents": "write", "workflows": "write"}, true, true, false},
		"push set":                   {map[string]string{"contents": "write"}, false, false, true},
		"read set":                   {map[string]string{"contents": "read", "metadata": "read"}, false, false, true},
		"workflows read":             {map[string]string{"contents": "read", "workflows": "read"}, false, true, false},
		"workflows only":             {map[string]string{"workflows": "write"}, false, true, false},
		"workflows with pull write":  {map[string]string{"contents": "write", "pull_requests": "write", "workflows": "write"}, false, true, false},
		"workflows with extra write": {map[string]string{"contents": "write", "workflows": "write", "issues": "write"}, false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := daemonWorkflowsPermissions(tc.perms); got != tc.shape {
				t.Fatalf("daemonWorkflowsPermissions = %t, want %t", got, tc.shape)
			}
			if got := requestsWorkflows(tc.perms); got != tc.requests {
				t.Fatalf("requestsWorkflows = %t, want %t", got, tc.requests)
			}
			if got := daemonGitHubTokenPermissionsAllowed(tc.perms); got != tc.plainOK {
				t.Fatalf("daemonGitHubTokenPermissionsAllowed = %t, want %t: the plain sets never carry workflows", got, tc.plainOK)
			}
		})
	}
}

func TestExceptionNamesWorkflows(t *testing.T) {
	for pattern, want := range map[string]bool{
		".github/workflows/**":       true,
		".github/workflows/ci.yml":   true,
		".github/workflows/*.yml":    true,
		".github/**":                 false,
		".github/workflows":          false,
		".github/workflows/":         false,
		".github/release-tools/a.py": false,
		"AGENTS.md":                  false,
		"**/workflows/**":            false,
		"x/.github/workflows/a.yml":  false,
	} {
		if got := exceptionNamesWorkflows(pattern); got != want {
			t.Errorf("exceptionNamesWorkflows(%q) = %t, want %t", pattern, got, want)
		}
	}
}

func TestWorkflowsTokenGrantRefusal(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	const sha = wfSHA
	live := func(mut func(*db.RunCapabilityGrant)) db.RunCapabilityGrant {
		g := db.RunCapabilityGrant{
			PinnedRepoID: pgtype.Text{String: "42", Valid: true}, PinnedBranch: pgtype.Text{String: "agent/x/task-1", Valid: true},
			PinnedHeadSha: pgtype.Text{String: sha, Valid: true},
			PinnedPaths:   []string{".github/workflows/**"}, ExpiresAt: pgtype.Timestamptz{Time: now.Add(time.Hour), Valid: true},
		}
		if mut != nil {
			mut(&g)
		}
		return g
	}
	ci := []string{".github/workflows/ci.yml"}
	stale := live(func(g *db.RunCapabilityGrant) {
		g.WorkflowsTokenClaimedAt = pgtype.Timestamptz{Time: now.Add(-10 * time.Minute), Valid: true}
	})
	if msg := workflowsTokenGrantRefusal(stale, 42, "agent/x/task-1", sha, ci, now); msg != "" {
		t.Fatalf("a stale authorization blocks a new push: %s", msg)
	}
	if msg := workflowsTokenGrantRefusal(live(nil), 42, "agent/x/task-1", sha, ci, now); msg != "" {
		t.Fatalf("live matching grant refused: %s", msg)
	}
	if msg := workflowsTokenGrantRefusal(live(nil), 42, "agent/x/task-1", sha, []string{".github/workflows/a/b.yml", ".github/workflows/c.yml"}, now); msg != "" {
		t.Fatalf("several covered paths refused: %s", msg)
	}
	for name, tc := range map[string]struct {
		g      db.RunCapabilityGrant
		repo   int64
		branch string
		sha    string
		paths  []string
	}{
		"expired":        {live(func(g *db.RunCapabilityGrant) { g.ExpiresAt.Time = now.Add(-time.Second) }), 42, "agent/x/task-1", sha, ci},
		"expires now":    {live(func(g *db.RunCapabilityGrant) { g.ExpiresAt.Time = now }), 42, "agent/x/task-1", sha, ci},
		"revoked":        {live(func(g *db.RunCapabilityGrant) { g.RevokedAt = pgtype.Timestamptz{Time: now, Valid: true} }), 42, "agent/x/task-1", sha, ci},
		"already minted": {live(func(g *db.RunCapabilityGrant) { g.WorkflowsTokenMintedAt = pgtype.Timestamptz{Time: now, Valid: true} }), 42, "agent/x/task-1", sha, ci},
		"held by a push": {live(func(g *db.RunCapabilityGrant) {
			g.WorkflowsTokenClaimedAt = pgtype.Timestamptz{Time: now.Add(-time.Minute), Valid: true}
		}), 42, "agent/x/task-1", sha, ci},
		"wrong repository":  {live(nil), 43, "agent/x/task-1", sha, ci},
		"wrong branch":      {live(nil), 42, "agent/x/other", sha, ci},
		"empty branch":      {live(func(g *db.RunCapabilityGrant) { g.PinnedBranch.String = "" }), 42, "", sha, ci},
		"refs prefixed":     {live(nil), 42, "refs/heads/agent/x/task-1", sha, ci},
		"wrong commit":      {live(nil), 42, "agent/x/task-1", "ffffffffffffffffffffffffffffffffffffffff", ci},
		"no commit":         {live(nil), 42, "agent/x/task-1", "", ci},
		"no paths":          {live(nil), 42, "agent/x/task-1", sha, nil},
		"path not workflow": {live(nil), 42, "agent/x/task-1", sha, []string{"src/a.go"}},
		"one path outside":  {live(nil), 42, "agent/x/task-1", sha, []string{".github/workflows/ci.yml", ".github/release/a.py"}},
		"dot dot path":      {live(nil), 42, "agent/x/task-1", sha, []string{".github/workflows/../../AGENTS.md"}},
		"absolute path":     {live(nil), 42, "agent/x/task-1", sha, []string{"/.github/workflows/ci.yml"}},
		"pattern not named": {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = []string{"AGENTS.md"} }), 42, "agent/x/task-1", sha, ci},
		"broad github":      {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = []string{".github/**"} }), 42, "agent/x/task-1", sha, ci},
		"pattern misses":    {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = []string{".github/workflows/deploy.yml"} }), 42, "agent/x/task-1", sha, ci},
		"no pinned paths":   {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = nil }), 42, "agent/x/task-1", sha, ci},
	} {
		if msg := workflowsTokenGrantRefusal(tc.g, tc.repo, tc.branch, tc.sha, tc.paths, now); msg == "" {
			t.Errorf("%s: grant accepted, want refused", name)
		}
	}
}

// Without a matching exception the route refuses a workflows request before it
// reads the database or mints anything.
func TestRequestDaemonGitHubTokenRefusesWorkflowsWithoutException(t *testing.T) {
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	minter := &recordingDaemonGitHubTokenMinter{}
	h := &Handler{githubDaemonTokenMinter: minter}
	taskID := uuid.NewString()
	for name, body := range map[string]map[string]any{
		"push token asks workflows":      {"permissions": map[string]string{"contents": "write", "workflows": "write"}},
		"read token asks workflows":      {"permissions": map[string]string{"contents": "read", "workflows": "write"}},
		"read token asks workflows read": {"permissions": map[string]string{"contents": "read", "workflows": "read"}},
		"exception id without workflows": {"permissions": map[string]string{"contents": "write"}, "exception_id": uuid.NewString(), "branch": "agent/x/t"},
		"workflows without branch":       {"permissions": map[string]string{"contents": "write", "workflows": "write"}, "exception_id": uuid.NewString()},
		"workflows without head sha":     {"permissions": map[string]string{"contents": "write", "workflows": "write"}, "exception_id": uuid.NewString(), "branch": "agent/x/t", "paths": []string{".github/workflows/ci.yml"}},
		"workflows without paths":        {"permissions": map[string]string{"contents": "write", "workflows": "write"}, "exception_id": uuid.NewString(), "branch": "agent/x/t", "head_sha": "0123456789012345678901234567890123456789"},
	} {
		t.Run(name, func(t *testing.T) {
			body["task_id"], body["launch_path"], body["repo_id"] = taskID, "/run", 1
			body["daemon_sandbox"] = map[string]any{"mode": "on"}
			req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", body, "workspace", "daemon")
			req = withURLParam(req, "id", taskID)
			w := httptest.NewRecorder()
			h.RequestDaemonGitHubToken(w, req)
			if w.Code != http.StatusForbidden || minter.calls != 0 {
				t.Fatalf("status=%d calls=%d body=%s; want 403 without mint", w.Code, minter.calls, w.Body.String())
			}
		})
	}
}

// TestRequestDaemonGitHubTokenWorkflowsBoundToException walks the route against
// a database: a live exception that names .github/workflows/** mints exactly
// contents:write plus workflows:write and is audited; every other grant is refused.
func TestRequestDaemonGitHubTokenWorkflowsBoundToException(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	const daemonID = "github-token-workflows-test"
	const repoName = "acme/daemon-workflows-test"
	const repoID = int64(654321)
	const branch = "agent/x/workflows-test"
	taskID, runtimeID, issueID, agentID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	installID := int64(time.Now().UnixNano() % 1000000000)
	sandbox := json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)
	metadata, err := json.Marshal(map[string]json.RawMessage{"daemon_sandbox": sandbox})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO agent_runtime (id, workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, owner_id, last_seen_at) VALUES ($1,$2,$3,'wf-token-test','cloud','test','online','test',$4,$5,now())`, runtimeID, testWorkspaceID, daemonID, metadata, testUserID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id=$1`, runtimeID) })
	exec(`INSERT INTO agent (id, workspace_id, name, description, runtime_mode, runtime_config, runtime_id, owner_id) VALUES ($1,$2,'wf-token-test','','local','{}',$3,$4)`, agentID, testWorkspaceID, runtimeID, testUserID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id=$1`, agentID) })
	exec(`INSERT INTO issue (id, workspace_id, title, status, priority, creator_id, creator_type, number, position) VALUES ($1,$2,'workflows token test','in_progress','none',$3,'member',(SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$2),0)`, issueID, testWorkspaceID, testUserID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, issueID) })
	exec(`INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, priority, work_dir) VALUES ($1,$2,$3,$4,'running',0,'/workspace/wf-token-test')`, taskID, agentID, runtimeID, issueID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, taskID) })
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM run_capability_grant WHERE issue_id=$1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM workspace_audit_event WHERE target_id=$1`, issueID)
	})
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/" + repoName + ".git"}})
	if _, err := testHandler.Queries.CreateGitHubInstallation(t.Context(), db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM github_installation WHERE installation_id=$1`, installID)
	})

	// grant inserts one exception; createdAgo/ttl place it in time (the table
	// allows at most one hour between created_at and expires_at).
	grant := func(repo, br string, paths []string, createdAgo, ttl time.Duration, revoked bool) string {
		id := uuid.NewString()
		exec(`INSERT INTO run_capability_grant (id, workspace_id, issue_id, scopes, granted_by_member_id, created_at, expires_at, reason, revoked_at, pinned_head_sha, pinned_branch, pinned_paths, pinned_repo_id)
			VALUES ($1,$2,$3,ARRAY['protected_paths:default'],$4, now() - $5::float8 * interval '1 second', now() - $5::float8 * interval '1 second' + $6::float8 * interval '1 second', 'workflow change', CASE WHEN $7 THEN now() END, $8, $9, $10, $11)`,
			id, testWorkspaceID, issueID, uuid.NewString(), createdAgo.Seconds(), ttl.Seconds(), revoked, wfSHA, br, paths, repo)
		return id
	}
	workflows := []string{".github/workflows/**"}
	repo := "654321"
	ci := []string{".github/workflows/ci.yml"}
	// call posts one workflows token request; failMint makes GitHub refuse it.
	call := func(id, br, sha string, paths []string, perms map[string]string, failMint error) (*httptest.ResponseRecorder, *recordingDaemonGitHubTokenMinter) {
		minter := &recordingDaemonGitHubTokenMinter{err: failMint, token: daemonGitHubToken{
			Value: mint.Secret("ghs_workflows_token_must_not_appear"), ExpiresAt: time.Now().Add(time.Hour), BotLogin: "app[bot]", RepoName: repoName,
		}}
		h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}
		body := map[string]any{
			"task_id": taskID, "launch_path": "/workspace/wf-token-test/acme/daemon-workflows-test", "repo_id": repoID,
			"permissions": perms, "daemon_sandbox": json.RawMessage(sandbox), "exception_id": id, "branch": br,
			"head_sha": sha, "paths": paths,
		}
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", body, testWorkspaceID, daemonID)
		req = withURLParam(req, "id", taskID)
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		return w, minter
	}
	wide := map[string]string{"contents": "write", "workflows": "write"}
	auditRows := func(kind, grantID string) int {
		var n int
		if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM workspace_audit_event WHERE target_id=$1 AND kind=$2 AND after->>'grant_id'=$3 AND after->>'repo_id'=$4 AND after->>'branch'=$5 AND after->>'issue_id'=$1::text`,
			issueID, kind, grantID, repo, branch).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const authorized = "issue.protected_path_exception.workflows_token_authorized"
	const minted = "issue.protected_path_exception.workflows_token_minted"
	// authorize is the first step: the broker tells the server which push it makes.
	authorize := func(id, br, sha string, paths []string) *httptest.ResponseRecorder {
		body := map[string]any{"exception_id": id, "repo_id": repoID, "branch": br, "head_sha": sha, "paths": paths}
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/protected-path-exceptions/workflows-push", body, testWorkspaceID, daemonID)
		req = withURLParam(req, "taskId", taskID)
		w := httptest.NewRecorder()
		testHandler.AuthorizeDaemonWorkflowsPush(w, req)
		return w
	}
	fresh := func() string { return grant(repo, branch, workflows, time.Minute, 30*time.Minute, false) }

	good := fresh()
	// A matching exception without an authorized push cannot mint.
	if w, minter := call(good, branch, wfSHA, ci, wide, nil); w.Code != http.StatusForbidden || minter.calls != 0 {
		t.Fatalf("mint without an authorized push: status=%d calls=%d body=%s; want 403 without mint", w.Code, minter.calls, w.Body.String())
	}
	if w := authorize(good, branch, wfSHA, ci); w.Code != http.StatusOK {
		t.Fatalf("authorize: status=%d body=%s", w.Code, w.Body.String())
	}
	// The token request must repeat the authorized push.
	for name, c := range map[string]struct {
		branch, sha string
		paths       []string
	}{
		"other commit": {branch, "ffffffffffffffffffffffffffffffffffffffff", ci},
		"other branch": {"agent/x/other", wfSHA, ci},
		"other paths":  {branch, wfSHA, []string{".github/workflows/other.yml"}},
		"extra paths":  {branch, wfSHA, []string{".github/workflows/ci.yml", ".github/workflows/b.yml"}},
	} {
		if w, minter := call(good, c.branch, c.sha, c.paths, wide, nil); w.Code != http.StatusForbidden || minter.calls != 0 {
			t.Errorf("%s: status=%d calls=%d body=%s; want 403 without mint", name, w.Code, minter.calls, w.Body.String())
		}
	}
	w, minter := call(good, branch, wfSHA, ci, wide, nil)
	if w.Code != http.StatusOK || minter.calls != 1 || minter.repositoryID != repoID ||
		minter.permissions["workflows"] != "write" || minter.permissions["contents"] != "write" || len(minter.permissions) != 2 {
		t.Fatalf("matching exception: status=%d minter=%+v body=%s; want one contents+workflows write mint", w.Code, minter, w.Body.String())
	}
	if a, m := auditRows(authorized, good), auditRows(minted, good); a != 1 || m != 1 {
		t.Fatalf("audit rows authorized=%d minted=%d, want 1 and 1 naming grant, issue, repo and branch", a, m)
	}
	// The exception backed one token: neither a second authorization nor a second mint.
	if w := authorize(good, branch, wfSHA, ci); w.Code != http.StatusForbidden {
		t.Errorf("second authorize: status=%d body=%s; want 403", w.Code, w.Body.String())
	}
	if w, minter := call(good, branch, wfSHA, ci, wide, nil); w.Code != http.StatusForbidden || minter.calls != 0 {
		t.Errorf("second mint: status=%d calls=%d body=%s; want 403 without mint", w.Code, minter.calls, w.Body.String())
	}

	for name, tc := range map[string]struct {
		id, branch, sha string
		paths           []string
	}{
		"revoked":           {grant(repo, branch, workflows, time.Minute, 30*time.Minute, true), branch, wfSHA, ci},
		"expired":           {grant(repo, branch, workflows, 2*time.Minute, time.Minute, false), branch, wfSHA, ci},
		"wrong repository":  {grant("999", branch, workflows, time.Minute, 30*time.Minute, false), branch, wfSHA, ci},
		"wrong branch":      {grant(repo, "agent/x/other", workflows, time.Minute, 30*time.Minute, false), branch, wfSHA, ci},
		"non-workflow path": {grant(repo, branch, []string{"AGENTS.md"}, time.Minute, 30*time.Minute, false), branch, wfSHA, ci},
		"unknown grant":     {uuid.NewString(), branch, wfSHA, ci},
		"request branch":    {fresh(), "agent/x/other", wfSHA, ci},
		"wrong commit":      {fresh(), branch, "ffffffffffffffffffffffffffffffffffffffff", ci},
		"path not covered":  {grant(repo, branch, []string{".github/workflows/deploy.yml"}, time.Minute, 30*time.Minute, false), branch, wfSHA, ci},
		"path not workflow": {fresh(), branch, wfSHA, []string{"src/a.go"}},
	} {
		if w := authorize(tc.id, tc.branch, tc.sha, tc.paths); w.Code != http.StatusForbidden {
			t.Errorf("%s: authorize status=%d body=%s; want 403", name, w.Code, w.Body.String())
		}
		if w, minter := call(tc.id, tc.branch, tc.sha, tc.paths, wide, nil); w.Code != http.StatusForbidden || minter.calls != 0 {
			t.Errorf("%s: mint status=%d calls=%d body=%s; want 403 without mint", name, w.Code, minter.calls, w.Body.String())
		}
		if auditRows(authorized, tc.id) != 0 || auditRows(minted, tc.id) != 0 {
			t.Errorf("%s: a refused request wrote an audit event", name)
		}
	}
	if w, minter := call(good, branch, wfSHA, ci, map[string]string{"contents": "read", "workflows": "write"}, nil); w.Code != http.StatusForbidden || minter.calls != 0 {
		t.Errorf("read token with workflows: status=%d calls=%d, want 403 without mint", w.Code, minter.calls)
	}

	// GitHub refuses the mint: the attempt is on record, no success event exists,
	// and the exception is given back for the next push.
	refused := fresh()
	upstream := &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "permissions"}
	if w := authorize(refused, branch, wfSHA, ci); w.Code != http.StatusOK {
		t.Fatalf("authorize: status=%d body=%s", w.Code, w.Body.String())
	}
	if w, minter := call(refused, branch, wfSHA, ci, wide, upstream); w.Code != http.StatusForbidden || minter.calls != 1 {
		t.Fatalf("refused mint: status=%d calls=%d body=%s; want 403 after one attempt", w.Code, minter.calls, w.Body.String())
	}
	if a, m := auditRows(authorized, refused), auditRows(minted, refused); a != 1 || m != 0 {
		t.Fatalf("after an upstream refusal audit rows authorized=%d minted=%d, want 1 and 0", a, m)
	}
	if w := authorize(refused, branch, wfSHA, ci); w.Code != http.StatusOK {
		t.Fatalf("authorize after a refused mint: status=%d body=%s; want the released exception to authorize again", w.Code, w.Body.String())
	}
	if w, minter := call(refused, branch, wfSHA, ci, wide, nil); w.Code != http.StatusOK || minter.calls != 1 {
		t.Fatalf("retry after refusal: status=%d calls=%d body=%s; want one mint", w.Code, minter.calls, w.Body.String())
	}

	// The minted event cannot be written: the token is revoked, never returned,
	// and the exception stays used.
	exec(`CREATE OR REPLACE FUNCTION wf_token_audit_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced audit failure'; END $$`)
	if err := testutil.ExecDDL(t.Context(), testPool, `CREATE TRIGGER wf_token_audit_fail BEFORE INSERT ON workspace_audit_event FOR EACH ROW WHEN (NEW.kind = 'issue.protected_path_exception.workflows_token_minted' AND NEW.target_id = '`+issueID+`') EXECUTE FUNCTION wf_token_audit_fail()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = testutil.ExecDDL(context.Background(), testPool, `DROP TRIGGER IF EXISTS wf_token_audit_fail ON workspace_audit_event`)
		_, _ = testPool.Exec(context.Background(), `DROP FUNCTION IF EXISTS wf_token_audit_fail()`)
	})
	unrecorded := fresh()
	if w := authorize(unrecorded, branch, wfSHA, ci); w.Code != http.StatusOK {
		t.Fatalf("authorize: status=%d body=%s", w.Code, w.Body.String())
	}
	w, minter = call(unrecorded, branch, wfSHA, ci, wide, nil)
	if w.Code != http.StatusInternalServerError || minter.calls != 1 || len(minter.revoked) != 1 || minter.revoked[0] != minter.token.Value ||
		strings.Contains(w.Body.String(), minter.token.Value.Reveal()) {
		t.Fatalf("unrecorded mint: status=%d calls=%d revoked=%d body=%s; want 500, one revoke and no token in the answer", w.Code, minter.calls, len(minter.revoked), w.Body.String())
	}
	if auditRows(minted, unrecorded) != 0 {
		t.Fatal("a minted event exists although its write was forced to fail")
	}
	if w := authorize(unrecorded, branch, wfSHA, ci); w.Code != http.StatusForbidden {
		t.Errorf("authorize after an unrecorded mint: status=%d body=%s; want 403 (the exception is used)", w.Code, w.Body.String())
	}
}

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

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
	live := func(mut func(*db.RunCapabilityGrant)) db.RunCapabilityGrant {
		g := db.RunCapabilityGrant{
			PinnedRepoID: pgtype.Text{String: "42", Valid: true}, PinnedBranch: pgtype.Text{String: "agent/x/task-1", Valid: true},
			PinnedPaths: []string{".github/workflows/**"}, ExpiresAt: pgtype.Timestamptz{Time: now.Add(time.Hour), Valid: true},
		}
		if mut != nil {
			mut(&g)
		}
		return g
	}
	if msg := workflowsTokenGrantRefusal(live(nil), 42, "agent/x/task-1", now); msg != "" {
		t.Fatalf("live matching grant refused: %s", msg)
	}
	for name, tc := range map[string]struct {
		g      db.RunCapabilityGrant
		repo   int64
		branch string
	}{
		"expired":           {live(func(g *db.RunCapabilityGrant) { g.ExpiresAt.Time = now.Add(-time.Second) }), 42, "agent/x/task-1"},
		"expires now":       {live(func(g *db.RunCapabilityGrant) { g.ExpiresAt.Time = now }), 42, "agent/x/task-1"},
		"revoked":           {live(func(g *db.RunCapabilityGrant) { g.RevokedAt = pgtype.Timestamptz{Time: now, Valid: true} }), 42, "agent/x/task-1"},
		"wrong repository":  {live(nil), 43, "agent/x/task-1"},
		"wrong branch":      {live(nil), 42, "agent/x/other"},
		"empty branch":      {live(func(g *db.RunCapabilityGrant) { g.PinnedBranch.String = "" }), 42, ""},
		"refs prefixed":     {live(nil), 42, "refs/heads/agent/x/task-1"},
		"non-workflow path": {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = []string{"AGENTS.md"} }), 42, "agent/x/task-1"},
		"broad github path": {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = []string{".github/**"} }), 42, "agent/x/task-1"},
		"no paths":          {live(func(g *db.RunCapabilityGrant) { g.PinnedPaths = nil }), 42, "agent/x/task-1"},
	} {
		if msg := workflowsTokenGrantRefusal(tc.g, tc.repo, tc.branch, now); msg == "" {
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
			id, testWorkspaceID, issueID, uuid.NewString(), createdAgo.Seconds(), ttl.Seconds(), revoked, "0123456789012345678901234567890123456789", br, paths, repo)
		return id
	}
	workflows := []string{".github/workflows/**"}
	repo := "654321"
	call := func(id, br string, perms map[string]string) (*httptest.ResponseRecorder, *recordingDaemonGitHubTokenMinter) {
		minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{
			Value: mint.Secret("ghs_workflows_token_must_not_appear"), ExpiresAt: time.Now().Add(time.Hour), BotLogin: "app[bot]", RepoName: repoName,
		}}
		h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}
		body := map[string]any{
			"task_id": taskID, "launch_path": "/workspace/wf-token-test/acme/daemon-workflows-test", "repo_id": repoID,
			"permissions": perms, "daemon_sandbox": json.RawMessage(sandbox), "exception_id": id, "branch": br,
		}
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", body, testWorkspaceID, daemonID)
		req = withURLParam(req, "id", taskID)
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		return w, minter
	}
	wide := map[string]string{"contents": "write", "workflows": "write"}

	good := grant(repo, branch, workflows, time.Minute, 30*time.Minute, false)
	w, minter := call(good, branch, wide)
	if w.Code != http.StatusOK || minter.calls != 1 || minter.repositoryID != repoID ||
		minter.permissions["workflows"] != "write" || minter.permissions["contents"] != "write" || len(minter.permissions) != 2 {
		t.Fatalf("matching exception: status=%d minter=%+v body=%s; want one contents+workflows write mint", w.Code, minter, w.Body.String())
	}
	var audited int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM workspace_audit_event WHERE target_id=$1 AND kind='issue.protected_path_exception.workflows_token' AND after->>'grant_id'=$2 AND after->>'repo_id'=$3 AND after->>'branch'=$4`,
		issueID, good, repo, branch).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("workflows mint audit rows = %d (err %v), want 1 naming grant, repo and branch", audited, err)
	}

	for name, tc := range map[string]struct {
		id, branch string
	}{
		"revoked":           {grant(repo, branch, workflows, time.Minute, 30*time.Minute, true), branch},
		"expired":           {grant(repo, branch, workflows, 2*time.Minute, time.Minute, false), branch},
		"wrong repository":  {grant("999", branch, workflows, time.Minute, 30*time.Minute, false), branch},
		"wrong branch":      {grant(repo, "agent/x/other", workflows, time.Minute, 30*time.Minute, false), branch},
		"non-workflow path": {grant(repo, branch, []string{"AGENTS.md"}, time.Minute, 30*time.Minute, false), branch},
		"unknown grant":     {uuid.NewString(), branch},
		"request branch":    {good, "agent/x/other"},
	} {
		w, minter := call(tc.id, tc.branch, wide)
		if w.Code != http.StatusForbidden || minter.calls != 0 {
			t.Errorf("%s: status=%d calls=%d body=%s; want 403 without mint", name, w.Code, minter.calls, w.Body.String())
		}
	}
	if w, minter := call(good, branch, map[string]string{"contents": "read", "workflows": "write"}); w.Code != http.StatusForbidden || minter.calls != 0 {
		t.Errorf("read token with workflows: status=%d calls=%d, want 403 without mint", w.Code, minter.calls)
	}
}

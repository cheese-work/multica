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
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestDaemonRegisterIssuesDaemonTokenForProbeAndControls(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	ctx := context.Background()
	daemonID := "reg-token-probe-" + uuid.NewString()
	const repoName = "acme/reg-probe-repo"
	const repoID = int64(246810)
	installID := int64(time.Now().UnixNano()%900000000 + 100000000)

	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM daemon_token WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
		_, _ = testPool.Exec(ctx, `DELETE FROM github_installation WHERE installation_id = $1`, installID)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	})

	onMap := map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{}}
	regReq := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
		"workspace_id":       testWorkspaceID,
		"daemon_id":          daemonID,
		"issue_daemon_token": true,
		"daemon_sandbox":     onMap,
		"runtimes": []map[string]any{
			{"name": "Probe Claude", "type": "claude", "version": "2.1.318", "status": "online", "daemon_sandbox": onMap},
		},
	})
	regResp := testutil.Decode[struct {
		Runtimes             []AgentRuntimeResponse `json:"runtimes"`
		DaemonToken          string                 `json:"daemon_token"`
		DaemonTokenExpiresAt *time.Time             `json:"daemon_token_expires_at"`
	}](t, testHandler.DaemonRegister, regReq, http.StatusOK)

	if !strings.HasPrefix(regResp.DaemonToken, "mdt_") {
		t.Fatalf("DaemonToken = %q, want mdt_ token", regResp.DaemonToken)
	}
	if regResp.DaemonTokenExpiresAt == nil || !regResp.DaemonTokenExpiresAt.After(time.Now()) {
		t.Fatalf("DaemonTokenExpiresAt = %v, want future timestamp", regResp.DaemonTokenExpiresAt)
	}
	if len(regResp.Runtimes) != 1 {
		t.Fatalf("runtimes = %d, want 1", len(regResp.Runtimes))
	}
	runtimeID := regResp.Runtimes[0].ID

	// Re-registering with the mdt_ token itself must NOT mint another mdt_ token.
	reRegReq := newDaemonTokenRequest(http.MethodPost, "/api/daemon/register", map[string]any{
		"workspace_id":       testWorkspaceID,
		"daemon_id":          daemonID,
		"issue_daemon_token": true,
		"daemon_sandbox":     onMap,
		"runtimes": []map[string]any{
			{"name": "Probe Claude", "type": "claude", "version": "2.1.318", "status": "online", "daemon_sandbox": onMap},
		},
	}, testWorkspaceID, daemonID)
	reRegReq = reRegReq.WithContext(middleware.WithDaemonTokenOwnerID(reRegReq.Context(), testUserID))
	reRegResp := testutil.Decode[struct {
		DaemonToken string `json:"daemon_token"`
	}](t, testHandler.DaemonRegister, reRegReq, http.StatusOK)
	if reRegResp.DaemonToken != "" {
		t.Fatalf("re-registration with mdt_ token minted another daemon_token")
	}

	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/" + repoName + ".git"}})
	if _, err := testHandler.Queries.CreateGitHubInstallation(ctx, db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
	}); err != nil {
		t.Fatalf("insert installation: %v", err)
	}

	agentID := dbfx.Agent(t, "probe-agent-"+uuid.NewString()[:8], runtimeID)
	issueID := dbfx.Issue(t, "probe issue "+uuid.NewString()[:8])
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"issue_id":   issueID,
		"runtime_id": runtimeID,
		"status":     "running",
		"work_dir":   "/workspace/probe-run",
	})

	minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{
		Value: mint.Secret("ghs_probe_ok"), ExpiresAt: time.Now().Add(time.Hour), BotLogin: "app[bot]", RepoName: repoName,
	}}
	h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}

	callViaAuthMiddleware := func(bearer, targetTaskID, launchPath string, sandbox json.RawMessage) (int, string) {
		body, _ := json.Marshal(map[string]any{
			"task_id":        targetTaskID,
			"launch_path":    launchPath,
			"repo_id":        repoID,
			"permissions":    map[string]string{"contents": "read", "metadata": "read"},
			"daemon_sandbox": sandbox,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/daemon/tasks/"+targetTaskID+"/github/token", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		req = withURLParam(req, "id", targetTaskID)
		w := httptest.NewRecorder()
		middleware.DaemonAuth(testHandler.Queries, nil, nil)(http.HandlerFunc(h.RequestDaemonGitHubToken)).ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	// Owner PAT must be refused by RequestDaemonGitHubToken.
	patRaw, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `INSERT INTO personal_access_token (user_id, name, token_hash, token_prefix, scopes) VALUES ($1, 'probe-pat-test', $2, $3, ARRAY[]::text[])`,
		testUserID, auth.HashToken(patRaw), patRaw[:12])
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM personal_access_token WHERE token_hash = $1`, auth.HashToken(patRaw))
	})
	if code, _ := callViaAuthMiddleware(patRaw, taskID, "/workspace/probe-run/repo", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)); code != http.StatusForbidden {
		t.Fatalf("PAT auth code = %d, want 403", code)
	}

	// Positive control: runtime created >10 min ago with fresh heartbeat still mints via registered mdt_ token.
	dbfx.Exec(t, `UPDATE agent_runtime SET created_at = now() - interval '11 minutes', last_seen_at = now() WHERE id = $1`, runtimeID)
	if code, body := callViaAuthMiddleware(regResp.DaemonToken, taskID, "/workspace/probe-run/repo", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)); code != http.StatusOK {
		t.Fatalf("positive >10m control code=%d body=%s, want 200", code, body)
	}

	// NC2: stale >90s heartbeat refuses.
	dbfx.Exec(t, `UPDATE agent_runtime SET last_seen_at = now() - interval '95 seconds' WHERE id = $1`, runtimeID)
	if code, _ := callViaAuthMiddleware(regResp.DaemonToken, taskID, "/workspace/probe-run/repo", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)); code != http.StatusForbidden {
		t.Fatalf("NC2 stale heartbeat code=%d, want 403", code)
	}
}

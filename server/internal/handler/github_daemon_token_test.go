package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestDaemonGitHubTokenLaunchPathRouted(t *testing.T) {
	runtimeID := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	tests := []struct {
		name string
		task db.AgentTaskQueue
		path string
		want bool
	}{
		{
			name: "repository checkout below task work directory",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/task-1", Valid: true}},
			path: "/runs/task-1/repo",
			want: true,
		},
		{
			name: "work directory itself is not a checkout descendant",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/task-1", Valid: true}},
			path: "/runs/task-1",
		},
		{
			name: "checkout escapes work directory",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/task-1", Valid: true}},
			path: "/runs/task-1/../other",
		},
		{
			name: "noncanonical work directory",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/task-1/..", Valid: true}},
			path: "/runs/repo",
		},
		{
			name: "missing pinned path",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID},
			path: "/runs/task-1",
		},
		{
			name: "sibling checkout",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/other", Valid: true}},
			path: "/runs/task-1/repo",
		},
		{
			name: "task is not running",
			task: db.AgentTaskQueue{Status: "completed", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/task-1", Valid: true}},
			path: "/runs/task-1/repo",
		},
		{
			name: "task is not bound to a runtime",
			task: db.AgentTaskQueue{Status: "running", WorkDir: pgtype.Text{String: "/runs/task-1", Valid: true}},
			path: "/runs/task-1/repo",
		},
		{
			name: "empty request path",
			task: db.AgentTaskQueue{Status: "running", RuntimeID: runtimeID, WorkDir: pgtype.Text{String: "/runs/task-1", Valid: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := daemonGitHubTokenLaunchPathRouted(tt.task, tt.path); got != tt.want {
				t.Fatalf("daemonGitHubTokenLaunchPathRouted() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestDaemonSandboxAttestation(t *testing.T) {
	valid := json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)
	tests := []struct {
		name    string
		stored  json.RawMessage
		request json.RawMessage
		want    bool
	}{
		{"matching", valid, valid, true},
		{"missing stored metadata", nil, valid, false},
		{"missing request copy", valid, nil, false},
		{"mode off", json.RawMessage(`{"mode":"off","isolated":true,"broker":"ready","unsandboxed_paths":[]}`), valid, false},
		{"not isolated", json.RawMessage(`{"mode":"on","isolated":false,"broker":"ready","unsandboxed_paths":[]}`), valid, false},
		{"broker unavailable", json.RawMessage(`{"mode":"on","isolated":true,"broker":"off","unsandboxed_paths":[]}`), valid, false},
		{"unsandboxed path", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["/tmp"]}`), json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["/tmp"]}`), false},
		{"unsandboxed background", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["background"]}`), json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["background"]}`), false},
		{"unsandboxed script", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["script"]}`), json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["script"]}`), false},
		{"request differs", valid, json.RawMessage(`{"mode":"off","isolated":true,"broker":"ready","unsandboxed_paths":[]}`), false},
		{"malformed metadata", json.RawMessage(`{`), valid, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := daemonSandboxAttestationValid(tt.stored, tt.request); got != tt.want {
				t.Fatalf("daemonSandboxAttestationValid() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestDaemonGitHubTokenPermissions(t *testing.T) {
	tests := []struct {
		name string
		got  map[string]string
		want bool
	}{
		{"push set", map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}, true},
		{"read set", map[string]string{"contents": "read", "metadata": "read"}, true},
		{"full broker read set", map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read", "metadata": "read"}, true},
		{"subset", map[string]string{"contents": "read"}, true},
		{"checks read", map[string]string{"checks": "read"}, true},
		{"mixed read and push set", map[string]string{"contents": "read", "pull_requests": "write"}, false},
		{"mixed read and write checks", map[string]string{"contents": "write", "checks": "read"}, false},
		{"wide permissions", map[string]string{"contents": "write", "pull_requests": "write", "workflows": "write"}, false},
		{"metadata write", map[string]string{"metadata": "write"}, false},
		{"checks write", map[string]string{"checks": "write"}, false},
		{"unknown permission", map[string]string{"administration": "read"}, false},
		{"empty", map[string]string{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := daemonGitHubTokenPermissionsAllowed(tt.got); got != tt.want {
				t.Fatalf("daemonGitHubTokenPermissionsAllowed(%v) = %t, want %t", tt.got, got, tt.want)
			}
		})
	}
}

func TestDaemonGitHubTokenLastSeenLiveness(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		age  time.Duration
		want bool
	}{
		{"fresh", 0, true},
		{"at 90 second boundary", runtimeLivenessTTL, true},
		{"past 90 second boundary", runtimeLivenessTTL + time.Nanosecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := daemonGitHubTokenLastSeenLive(now.Add(-tc.age), now); got != tc.want {
				t.Fatalf("last seen age %s: got %t, want %t", tc.age, got, tc.want)
			}
		})
	}
}

type recordingDaemonGitHubTokenMinter struct {
	token           daemonGitHubToken
	installationID  int64
	repositoryID    int64
	permissions     mint.Permissions
	configuredRepos []string
	calls           int
}

func (m *recordingDaemonGitHubTokenMinter) Mint(_ context.Context, installationID, repositoryID int64, permissions mint.Permissions, configuredRepos []string) (daemonGitHubToken, error) {
	m.calls++
	m.installationID = installationID
	m.repositoryID = repositoryID
	m.permissions = permissions
	m.configuredRepos = configuredRepos
	return m.token, nil
}

func TestRequestDaemonGitHubTokenKillSwitchAndAuth(t *testing.T) {
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "off")
	minter := &recordingDaemonGitHubTokenMinter{}
	h := &Handler{githubDaemonTokenMinter: minter}
	body := map[string]any{"task_id": uuid.NewString(), "launch_path": "/run", "repo_id": 1,
		"permissions": map[string]string{"contents": "read"}, "daemon_sandbox": map[string]any{"mode": "on"}}

	t.Run("kill switch defaults off", func(t *testing.T) {
		t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "")
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/task/github/token", body, "workspace", "daemon")
		req = withURLParam(req, "id", body["task_id"].(string))
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		if w.Code != http.StatusForbidden || minter.calls != 0 {
			t.Fatalf("status=%d calls=%d body=%s; want forbidden without mint", w.Code, minter.calls, w.Body.String())
		}
	})

	t.Run("requires daemon-token auth", func(t *testing.T) {
		t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
		req := newRequest(http.MethodPost, "/api/daemon/tasks/task/github/token", body)
		req = withURLParam(req, "id", body["task_id"].(string))
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		if w.Code != http.StatusForbidden || minter.calls != 0 {
			t.Fatalf("status=%d calls=%d body=%s; want forbidden without mint", w.Code, minter.calls, w.Body.String())
		}
	})

	t.Run("refuses disallowed permission and invalid repo id with 403", func(t *testing.T) {
		t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
		for name, perms := range map[string]any{
			"disallowed write": map[string]string{"checks": "write"},
			"zero repo id":     map[string]string{"contents": "read"},
		} {
			badBody := map[string]any{
				"task_id": body["task_id"], "launch_path": "/run", "repo_id": 1,
				"permissions": perms, "daemon_sandbox": map[string]any{"mode": "on"},
			}
			if name == "zero repo id" {
				badBody["repo_id"] = 0
			}
			req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/task/github/token", badBody, "workspace", "daemon")
			req = withURLParam(req, "id", body["task_id"].(string))
			w := httptest.NewRecorder()
			h.RequestDaemonGitHubToken(w, req)
			if w.Code != http.StatusForbidden || minter.calls != 0 {
				t.Fatalf("%s: status=%d calls=%d body=%s; want 403 without mint", name, w.Code, minter.calls, w.Body.String())
			}
		}
	})
}

func TestRequestDaemonGitHubTokenMintsScopedTokenWithoutLoggingIt(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	const daemonID = "github-token-route-test"
	const repoName = "acme/daemon-token-test"
	const repoID = int64(123456)
	taskID := uuid.NewString()
	runtimeID := uuid.NewString()
	issueID := uuid.NewString()
	agentID := uuid.NewString()
	installID := int64(time.Now().UnixNano() % 1000000000)
	sandbox := json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)
	metadata, err := json.Marshal(map[string]json.RawMessage{"daemon_sandbox": sandbox})
	if err != nil {
		t.Fatalf("marshal runtime metadata: %v", err)
	}

	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent_runtime (id, workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, owner_id, last_seen_at) VALUES ($1,$2,$3,'token-test','cloud','test','online','test',$4,$5,now())`, runtimeID, testWorkspaceID, daemonID, metadata, testUserID); err != nil {
		t.Fatalf("insert runtime: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id=$1`, runtimeID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent (id, workspace_id, name, description, runtime_mode, runtime_config, runtime_id, owner_id) VALUES ($1,$2,'daemon-token-test','','local','{}',$3,$4)`, agentID, testWorkspaceID, runtimeID, testUserID); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id=$1`, agentID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO issue (id, workspace_id, title, status, priority, creator_id, creator_type, number, position) VALUES ($1,$2,'daemon token route test','in_progress','none',$3,'member',(SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$2),0)`, issueID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, issueID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, priority, work_dir) VALUES ($1,$2,$3,$4,'running',0,'/workspace/daemon-token-test')`, taskID, agentID, runtimeID, issueID); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, taskID) })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/" + repoName + ".git"}})
	_, err = testHandler.Queries.CreateGitHubInstallation(t.Context(), db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
	})
	if err != nil {
		t.Fatalf("insert installation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM github_installation WHERE installation_id=$1`, installID)
	})

	secret := mint.Secret("ghs_test_token_must_not_appear_in_logs")
	minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{
		Value: secret, ExpiresAt: time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC), BotLogin: "app[bot]", RepoName: repoName,
	}}
	h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}
	request := map[string]any{
		"task_id": taskID, "launch_path": "/workspace/daemon-token-test/acme/daemon-token-test", "repo_id": repoID,
		"permissions": map[string]string{
			"contents": "read", "pull_requests": "read", "issues": "read",
			"checks": "read", "actions": "read", "metadata": "read",
		},
		"daemon_sandbox": json.RawMessage(sandbox),
	}
	req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", request, testWorkspaceID, daemonID)
	req = withURLParam(req, "id", taskID)
	logs := new(strings.Builder)
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	w := httptest.NewRecorder()
	h.RequestDaemonGitHubToken(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Token    string    `json:"token"`
		Expires  time.Time `json:"expires_at"`
		BotLogin string    `json:"bot_login"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Token != secret.Reveal() || response.BotLogin != "app[bot]" || !response.Expires.Equal(minter.token.ExpiresAt) {
		t.Fatalf("unexpected response: %+v", response)
	}
	if minter.calls != 1 || minter.installationID != installID || minter.repositoryID != repoID || len(minter.configuredRepos) != 1 || minter.configuredRepos[0] != repoName {
		t.Fatalf("unexpected mint request: %+v", minter)
	}
	if strings.Contains(logs.String(), secret.Reveal()) {
		t.Fatalf("token appeared in logs: %s", logs.String())
	}
}

func TestDaemonGitHubTokenRegistrationHeartbeatFakeClockIntegration(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	ctx := context.Background()
	daemonID := "github-token-lifecycle-" + uuid.NewString()
	const repoName = "acme/daemon-token-lifecycle"
	const repoID = int64(123457)
	taskID, issueID, agentID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	installID := int64(time.Now().UnixNano() % 1000000000)
	on := map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{}}
	off := map[string]any{"mode": "off", "isolated": false, "broker": "off", "unsandboxed_paths": []string{"background"}}
	sandbox, err := json.Marshal(on)
	if err != nil {
		t.Fatal(err)
	}
	var runtimeID string
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_task_queue WHERE id=$1`, taskID)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent WHERE id=$1`, agentID)
		_, _ = testPool.Exec(ctx, `DELETE FROM issue WHERE id=$1`, issueID)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE daemon_id=$1`, daemonID)
		_, _ = testPool.Exec(ctx, `DELETE FROM github_installation WHERE installation_id=$1`, installID)
	})

	register := func(state map[string]any) {
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id": testWorkspaceID, "daemon_id": daemonID,
			"runtimes":       []map[string]any{{"name": "token lifecycle", "type": "claude", "version": "1", "status": "online"}},
			"daemon_sandbox": state,
		})
		w := httptest.NewRecorder()
		testHandler.DaemonRegister(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("DaemonRegister status=%d body=%s", w.Code, w.Body.String())
		}
	}
	register(on)
	if err := testPool.QueryRow(ctx, `SELECT id::text FROM agent_runtime WHERE workspace_id=$1 AND daemon_id=$2`, testWorkspaceID, daemonID).Scan(&runtimeID); err != nil {
		t.Fatalf("read registered runtime: %v", err)
	}
	var runtimeStart time.Time
	if _, err := testPool.Exec(ctx, `INSERT INTO agent (id, workspace_id, name, description, runtime_mode, runtime_config, runtime_id, owner_id) VALUES ($1,$2,'daemon-token-lifecycle','','local','{}',$3,$4)`, agentID, testWorkspaceID, runtimeID, testUserID); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO issue (id, workspace_id, title, status, priority, creator_id, creator_type, number, position) VALUES ($1,$2,'daemon token lifecycle','in_progress','none',$3,'member',(SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$2),0)`, issueID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, priority, work_dir) VALUES ($1,$2,$3,$4,'running',0,'/workspace/daemon-token-lifecycle')`, taskID, agentID, runtimeID, issueID); err != nil {
		t.Fatalf("insert running task: %v", err)
	}
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/" + repoName + ".git"}})
	_, err = testHandler.Queries.CreateGitHubInstallation(ctx, db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
	})
	if err != nil {
		t.Fatalf("insert installation: %v", err)
	}
	if err := testPool.QueryRow(ctx, `SELECT last_seen_at FROM agent_runtime WHERE id=$1`, runtimeID).Scan(&runtimeStart); err != nil {
		t.Fatalf("read registration timestamp: %v", err)
	}

	clockNow := runtimeStart
	minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{
		Value: mint.Secret("lifecycle-token"), ExpiresAt: runtimeStart.Add(time.Hour), BotLogin: "app[bot]", RepoName: repoName,
	}}
	h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter, githubDaemonTokenNow: func() time.Time { return clockNow }}
	request := func() *http.Request {
		return newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", map[string]any{
			"task_id": taskID, "launch_path": "/workspace/daemon-token-lifecycle/acme/daemon-token-lifecycle", "repo_id": repoID,
			"permissions": map[string]string{"contents": "read", "metadata": "read"}, "daemon_sandbox": json.RawMessage(sandbox),
		}, testWorkspaceID, daemonID)
	}
	callToken := func(wantStatus int) {
		t.Helper()
		req := withURLParam(request(), "id", taskID)
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		if w.Code != wantStatus {
			t.Fatalf("token request status=%d want=%d body=%s", w.Code, wantStatus, w.Body.String())
		}
	}
	heartbeat := func() {
		t.Helper()
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/heartbeat", map[string]any{"runtime_id": runtimeID}, testWorkspaceID, daemonID)
		w := httptest.NewRecorder()
		testHandler.DaemonHeartbeat(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("DaemonHeartbeat status=%d body=%s", w.Code, w.Body.String())
		}
		// Align the DB timestamp with the fake clock after exercising the real
		// handler, so the subsequent token request uses deterministic time.
		if _, err := testPool.Exec(ctx, `UPDATE agent_runtime SET last_seen_at=$2 WHERE id=$1`, runtimeID, clockNow); err != nil {
			t.Fatalf("set fake heartbeat timestamp: %v", err)
		}
	}
	assertSandbox := func(want string) {
		t.Helper()
		var got string
		if err := testPool.QueryRow(ctx, `SELECT metadata->'daemon_sandbox'->>'mode' FROM agent_runtime WHERE id=$1`, runtimeID).Scan(&got); err != nil {
			t.Fatalf("read daemon_sandbox mode: %v", err)
		}
		if got != want {
			t.Fatalf("stored daemon_sandbox mode=%q want=%q", got, want)
		}
	}
	advance := func(at time.Time) {
		t.Helper()
		clockNow = at
		if _, err := testPool.Exec(ctx, `UPDATE agent_runtime SET last_seen_at=$2 WHERE id=$1`, runtimeID, clockNow); err != nil {
			t.Fatalf("set fake runtime time: %v", err)
		}
	}

	clockNow = runtimeStart.Add(11 * time.Minute)
	heartbeat()
	callToken(http.StatusOK)
	assertSandbox("on")
	clockNow = runtimeStart.Add(60 * time.Minute)
	heartbeat()
	callToken(http.StatusOK)
	assertSandbox("on")
	callCount := minter.calls
	clockNow = clockNow.Add(runtimeLivenessTTL + time.Nanosecond)
	callToken(http.StatusForbidden)
	if minter.calls != callCount {
		t.Fatal("mint called after heartbeat liveness expired")
	}

	register(off)
	advance(clockNow)
	callToken(http.StatusForbidden)
	if minter.calls != callCount {
		t.Fatal("mint called with mode-off registration")
	}
	register(on)
	advance(clockNow)
	heartbeat()
	callToken(http.StatusOK)
	assertSandbox("on")
}

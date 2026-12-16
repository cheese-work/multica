package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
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
		{"pr ready push set with checks read", map[string]string{"contents": "write", "pull_requests": "write", "checks": "read"}, true},
		{"read set", map[string]string{"contents": "read", "metadata": "read"}, true},
		{"full broker read set", map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read", "metadata": "read"}, true},
		{"subset", map[string]string{"contents": "read"}, true},
		{"checks read", map[string]string{"checks": "read"}, true},
		{"ci rerun set", map[string]string{"actions": "write", "pull_requests": "read", "metadata": "read"}, true},
		{"ci rerun actions only", map[string]string{"actions": "write"}, true},
		{"ci rerun with contents write", map[string]string{"actions": "write", "contents": "write"}, false},
		{"ci rerun with contents read", map[string]string{"actions": "write", "contents": "read"}, false},
		{"ci rerun with pull request write", map[string]string{"actions": "write", "pull_requests": "write"}, false},
		{"ci rerun with checks", map[string]string{"actions": "write", "checks": "read"}, false},
		{"ci rerun with issues", map[string]string{"actions": "write", "issues": "read"}, false},
		{"actions admin", map[string]string{"actions": "admin"}, false},
		{"mixed read and push set", map[string]string{"contents": "read", "pull_requests": "write"}, false},
		{"mixed write and checks read", map[string]string{"contents": "write", "checks": "read"}, true},
		{"mixed write and issues read", map[string]string{"contents": "write", "issues": "read"}, false},
		{"mixed write and actions read", map[string]string{"contents": "write", "actions": "read"}, false},
		{"pr ready with checks write refused", map[string]string{"contents": "write", "pull_requests": "write", "checks": "write"}, false},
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

func TestDaemonGitHubTokenPermissionsBrokerContract(t *testing.T) {
	for name, perms := range broker.TokenPermissionSets() {
		t.Run(name, func(t *testing.T) {
			if !daemonGitHubTokenPermissionsAllowed(perms) {
				t.Fatalf("broker permission set %q (%v) rejected by daemonGitHubTokenPermissionsAllowed", name, perms)
			}
		})
	}
	if got := daemonGitHubTokenKind(broker.PRPermissions("ready")); got != ghsnapshot.BrokerTokenWrite {
		t.Fatalf("daemonGitHubTokenKind(pr-ready) = %v, want %v", got, ghsnapshot.BrokerTokenWrite)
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
	err             error
	installationID  int64
	repositoryID    int64
	permissions     mint.Permissions
	configuredRepos []string
	calls           int
	revoked         []mint.Secret
}

// Revoke records a token the handler took back.
func (m *recordingDaemonGitHubTokenMinter) Revoke(_ context.Context, _ int64, token mint.Secret) error {
	m.revoked = append(m.revoked, token)
	return nil
}

func (m *recordingDaemonGitHubTokenMinter) Mint(_ context.Context, installationID, repositoryID int64, permissions mint.Permissions, configuredRepos []string) (daemonGitHubToken, error) {
	m.calls++
	m.installationID = installationID
	m.repositoryID = repositoryID
	m.permissions = permissions
	m.configuredRepos = configuredRepos
	if m.err != nil {
		return daemonGitHubToken{}, m.err
	}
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

func generateTestAppKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}))
}

type fakeDaemonGitHubUpstream struct {
	server           *httptest.Server
	mintStatus       int
	mintBody         map[string]any
	repoStatus       int
	repoFullName     string
	appStatus        int
	appSlug          string
	secretHeaderBody string
}

func newFakeDaemonGitHubUpstream(t *testing.T) *fakeDaemonGitHubUpstream {
	t.Helper()
	fg := &fakeDaemonGitHubUpstream{
		repoFullName: "acme/daemon-token-test",
		appSlug:      "test-app",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		if fg.secretHeaderBody != "" {
			w.Header().Set("X-Debug-Secret", fg.secretHeaderBody)
		}
		if fg.mintStatus != 0 {
			w.WriteHeader(fg.mintStatus)
			if fg.secretHeaderBody != "" {
				_, _ = io.WriteString(w, fg.secretHeaderBody)
			} else {
				_, _ = io.WriteString(w, `{"message":"mint failed"}`)
			}
			return
		}
		resp := map[string]any{
			"token":                "ghs_test_ephemeral_token",
			"expires_at":           "2026-12-08T13:00:00Z",
			"permissions":          map[string]string{"contents": "read", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []map[string]any{{"id": 123456}},
		}
		if fg.mintBody != nil {
			resp = fg.mintBody
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("DELETE /installation/token", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /repositories/{id}", func(w http.ResponseWriter, r *http.Request) {
		if fg.secretHeaderBody != "" {
			w.Header().Set("X-Debug-Secret", fg.secretHeaderBody)
		}
		if fg.repoStatus != 0 {
			w.WriteHeader(fg.repoStatus)
			if fg.secretHeaderBody != "" {
				_, _ = io.WriteString(w, fg.secretHeaderBody)
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"full_name": fg.repoFullName})
	})
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) {
		if fg.secretHeaderBody != "" {
			w.Header().Set("X-Debug-Secret", fg.secretHeaderBody)
		}
		if fg.appStatus != 0 {
			w.WriteHeader(fg.appStatus)
			if fg.secretHeaderBody != "" {
				_, _ = io.WriteString(w, fg.secretHeaderBody)
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"slug": fg.appSlug})
	})
	fg.server = httptest.NewServer(mux)
	t.Cleanup(fg.server.Close)
	oldBase := githubAPIBase
	githubAPIBase = fg.server.URL
	t.Cleanup(func() { githubAPIBase = oldBase })
	return fg
}

func TestGithubAppDaemonTokenMinterStages(t *testing.T) {
	validPEM := generateTestAppKeyPEM(t)
	configured := []string{"acme/daemon-token-test"}
	perms := mint.Permissions{"contents": "read", "metadata": "read"}

	cases := []struct {
		name       string
		setup      func(*testing.T, *fakeDaemonGitHubUpstream)
		wantStage  string
		wantOp     string
		wantStatus int
	}{
		{
			name: "new_minter",
			setup: func(t *testing.T, _ *fakeDaemonGitHubUpstream) {
				t.Setenv("GITHUB_APP_ID", "")
				t.Setenv("GITHUB_APP_PRIVATE_KEY", "not-a-pem")
			},
			wantStage: mintStageNewMinter,
		},
		{
			name: "mint upstream 422",
			setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
				t.Setenv("GITHUB_APP_ID", "4093382")
				t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
				fg.mintStatus = http.StatusUnprocessableEntity
			},
			wantStage:  mintStageMint,
			wantOp:     "mint",
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "mint_scope mismatch",
			setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
				t.Setenv("GITHUB_APP_ID", "4093382")
				t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
				fg.mintBody = map[string]any{
					"token":                "ghs_overscoped",
					"expires_at":           "2026-12-08T13:00:00Z",
					"permissions":          map[string]string{"contents": "read"},
					"repository_selection": "all",
				}
			},
			wantStage:  mintStageMintScope,
			wantOp:     "mint scope",
			wantStatus: http.StatusCreated,
		},
		{
			name: "repo_full_name upstream 404",
			setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
				t.Setenv("GITHUB_APP_ID", "4093382")
				t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
				fg.repoStatus = http.StatusNotFound
			},
			wantStage:  mintStageRepoFullName,
			wantOp:     "repository identity",
			wantStatus: http.StatusNotFound,
		},
		{
			name: "repo_not_configured",
			setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
				t.Setenv("GITHUB_APP_ID", "4093382")
				t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
				fg.repoFullName = "other/repo"
			},
			wantStage: mintStageRepoNotConfigured,
		},
		{
			name: "app_login upstream 500",
			setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
				t.Setenv("GITHUB_APP_ID", "4093382")
				t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
				fg.appStatus = http.StatusInternalServerError
			},
			wantStage:  mintStageAppLogin,
			wantOp:     "app identity",
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeDaemonGitHubUpstream(t)
			tc.setup(t, fg)
			_, err := (githubAppDaemonTokenMinter{}).Mint(t.Context(), 162072622, 123456, perms, configured)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			var dm *daemonMintError
			if !errors.As(err, &dm) {
				t.Fatalf("expected *daemonMintError, got %T (%v)", err, err)
			}
			if dm.stage != tc.wantStage || dm.upstreamOp != tc.wantOp || dm.upstreamStatus != tc.wantStatus {
				t.Fatalf("got (stage=%q op=%q status=%d), want (stage=%q op=%q status=%d)",
					dm.stage, dm.upstreamOp, dm.upstreamStatus, tc.wantStage, tc.wantOp, tc.wantStatus)
			}
		})
	}
}

func TestRequestDaemonGitHubTokenMintStageDiagnosticsAndSecretSafety(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	const daemonID = "github-token-stage-diag-test"
	const repoName = "acme/daemon-token-test"
	const repoID = int64(123456)
	taskID := uuid.NewString()
	runtimeID := uuid.NewString()
	issueID := uuid.NewString()
	agentID := uuid.NewString()
	installID := time.Now().UnixNano() % 1000000000
	sandbox := json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)
	metadata, err := json.Marshal(map[string]json.RawMessage{"daemon_sandbox": sandbox})
	if err != nil {
		t.Fatalf("marshal runtime metadata: %v", err)
	}

	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent_runtime (id, workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, owner_id, last_seen_at) VALUES ($1,$2,$3,'token-diag-test','cloud','test','online','test',$4,$5,now())`, runtimeID, testWorkspaceID, daemonID, metadata, testUserID); err != nil {
		t.Fatalf("insert runtime: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id=$1`, runtimeID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent (id, workspace_id, name, description, runtime_mode, runtime_config, runtime_id, owner_id) VALUES ($1,$2,'daemon-token-diag-test','','local','{}',$3,$4)`, agentID, testWorkspaceID, runtimeID, testUserID); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id=$1`, agentID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO issue (id, workspace_id, title, status, priority, creator_id, creator_type, number, position) VALUES ($1,$2,'daemon token diag test','in_progress','none',$3,'member',(SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$2),0)`, issueID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, issueID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, priority, work_dir) VALUES ($1,$2,$3,$4,'running',0,'/workspace/daemon-token-diag')`, taskID, agentID, runtimeID, issueID); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, taskID) })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/" + repoName + ".git"}})

	if _, err := testHandler.Queries.CreateGitHubInstallation(t.Context(), db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
	}); err != nil {
		t.Fatalf("insert installation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM github_installation WHERE installation_id=$1`, installID)
	})

	callHandler := func(t *testing.T, minter daemonGitHubTokenMinter) (int, string, string) {
		t.Helper()
		h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}
		request := map[string]any{
			"task_id": taskID, "launch_path": "/workspace/daemon-token-diag/acme/daemon-token-test", "repo_id": repoID,
			"permissions": map[string]string{
				"contents": "read", "pull_requests": "read", "issues": "read",
				"checks": "read", "actions": "read", "metadata": "read",
			},
			"daemon_sandbox": json.RawMessage(sandbox),
		}
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", request, testWorkspaceID, daemonID)
		req = withURLParam(req, "id", taskID)
		logs := new(strings.Builder)
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		return w.Code, w.Body.String(), logs.String()
	}

	validPEM := generateTestAppKeyPEM(t)

	t.Run("all real mint stages produce bounded logs and refusal without opaque installation message", func(t *testing.T) {
		cases := []struct {
			name        string
			setup       func(*testing.T, *fakeDaemonGitHubUpstream)
			wantLogSub  []string
			wantBodySub []string
		}{
			{
				name: "new_minter",
				setup: func(t *testing.T, _ *fakeDaemonGitHubUpstream) {
					t.Setenv("GITHUB_APP_ID", "4093382")
					t.Setenv("GITHUB_APP_PRIVATE_KEY", "bad-pem")
				},
				wantLogSub:  []string{"outcome=refused", "skipped_installations=0", "mint_stage=new_minter", "upstream_status=0"},
				wantBodySub: []string{"mint_stage=new_minter"},
			},
			{
				name: "mint 422",
				setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
					t.Setenv("GITHUB_APP_ID", "4093382")
					t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
					fg.mintStatus = http.StatusUnprocessableEntity
				},
				wantLogSub:  []string{"outcome=refused", "skipped_installations=0", "mint_stage=mint", "upstream_status=422", "upstream_op=mint"},
				wantBodySub: []string{"mint_stage=mint", "upstream_op=mint", "upstream_status=422"},
			},
			{
				name: "mint_scope 201",
				setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
					t.Setenv("GITHUB_APP_ID", "4093382")
					t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
					fg.mintBody = map[string]any{
						"token":                "ghs_overscoped",
						"expires_at":           "2026-12-08T13:00:00Z",
						"permissions":          map[string]string{"contents": "read"},
						"repository_selection": "all",
					}
				},
				wantLogSub:  []string{"outcome=refused", "mint_stage=mint_scope", "upstream_status=201", `upstream_op="mint scope"`},
				wantBodySub: []string{"mint_stage=mint_scope", "upstream_op=mint scope", "upstream_status=201"},
			},
			{
				name: "repo_full_name 404",
				setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
					t.Setenv("GITHUB_APP_ID", "4093382")
					t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
					fg.repoStatus = http.StatusNotFound
				},
				wantLogSub:  []string{"outcome=refused", "mint_stage=repo_full_name", "upstream_status=404", `upstream_op="repository identity"`},
				wantBodySub: []string{"mint_stage=repo_full_name", "upstream_op=repository identity", "upstream_status=404"},
			},
			{
				name: "repo_not_configured",
				setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
					t.Setenv("GITHUB_APP_ID", "4093382")
					t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
					fg.repoFullName = "other/wrong-repo"
				},
				wantLogSub:  []string{"outcome=refused", "mint_stage=repo_not_configured", "upstream_status=0"},
				wantBodySub: []string{"mint_stage=repo_not_configured"},
			},
			{
				name: "app_login 500",
				setup: func(t *testing.T, fg *fakeDaemonGitHubUpstream) {
					t.Setenv("GITHUB_APP_ID", "4093382")
					t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
					fg.appStatus = http.StatusInternalServerError
				},
				wantLogSub:  []string{"outcome=refused", "mint_stage=app_login", "upstream_status=500", `upstream_op="app identity"`},
				wantBodySub: []string{"mint_stage=app_login", "upstream_op=app identity", "upstream_status=500"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fg := newFakeDaemonGitHubUpstream(t)
				tc.setup(t, fg)
				code, body, logOut := callHandler(t, githubAppDaemonTokenMinter{})
				if code != http.StatusForbidden {
					t.Fatalf("status=%d body=%s, want 403", code, body)
				}
				if strings.Contains(body, "no allowed GitHub App installation covers") {
					t.Fatalf("collapsed into opaque installation message: %s", body)
				}
				for _, want := range tc.wantLogSub {
					if !strings.Contains(logOut, want) {
						t.Fatalf("log missing %q; log=%s", want, logOut)
					}
				}
				for _, want := range tc.wantBodySub {
					if !strings.Contains(body, want) {
						t.Fatalf("body missing %q; body=%s", want, body)
					}
				}
			})
		}
	})

	t.Run("mock UpstreamError directly", func(t *testing.T) {
		for _, tc := range []struct {
			err       error
			wantStage string
			wantStat  string
		}{
			{&mint.UpstreamError{Op: "mint", Status: 422}, "mint_stage=mint", "upstream_status=422"},
			{&mint.UpstreamError{Op: "mint scope", Status: 201}, "mint_stage=mint_scope", "upstream_status=201"},
		} {
			code, body, logOut := callHandler(t, &recordingDaemonGitHubTokenMinter{err: tc.err})
			if code != http.StatusForbidden {
				t.Fatalf("status=%d body=%s, want 403", code, body)
			}
			if !strings.Contains(logOut, tc.wantStage) || !strings.Contains(logOut, tc.wantStat) {
				t.Fatalf("log missing %q / %q; log=%s", tc.wantStage, tc.wantStat, logOut)
			}
			if !strings.Contains(body, tc.wantStage) || !strings.Contains(body, tc.wantStat) {
				t.Fatalf("body missing %q / %q; body=%s", tc.wantStage, tc.wantStat, body)
			}
		}
	})

	t.Run("skipped installation count is distinguishable", func(t *testing.T) {
		skippedInstallID := installID + 1
		if _, err := testHandler.Queries.CreateGitHubInstallation(t.Context(), db.CreateGitHubInstallationParams{
			WorkspaceID: parseUUID(testWorkspaceID), InstallationID: skippedInstallID, AccountLogin: "other-org", AccountType: "Organization",
		}); err != nil {
			t.Fatalf("insert skipped installation: %v", err)
		}
		t.Cleanup(func() {
			_, _ = testPool.Exec(context.Background(), `DELETE FROM github_installation WHERE installation_id=$1`, skippedInstallID)
		})

		code, body, logOut := callHandler(t, &recordingDaemonGitHubTokenMinter{err: &mint.UpstreamError{Op: "mint", Status: 422}})
		if code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", code, body)
		}
		if !strings.Contains(logOut, "skipped_installations=1") || !strings.Contains(logOut, "mint_stage=mint") {
			t.Fatalf("expected skipped_installations=1 and mint_stage=mint in log: %s", logOut)
		}

		// When only the skipped installation exists, no mint is attempted and skipped_installations=1 is logged.
		if _, err := testPool.Exec(t.Context(), `DELETE FROM github_installation WHERE installation_id=$1`, installID); err != nil {
			t.Fatalf("delete matching installation: %v", err)
		}
		code, body, logOut = callHandler(t, &recordingDaemonGitHubTokenMinter{})
		if code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", code, body)
		}
		if !strings.Contains(logOut, "skipped_installations=1") || strings.Contains(logOut, "mint_stage=") {
			t.Fatalf("expected skipped_installations=1 without mint_stage in log: %s", logOut)
		}
		if !strings.Contains(body, "skipped_installations=1") {
			t.Fatalf("expected skipped_installations=1 in body: %s", body)
		}
	})

	t.Run("secret safety negative test", func(t *testing.T) {
		// Re-insert matching installation in case the prior subtest removed it.
		_, _ = testHandler.Queries.CreateGitHubInstallation(t.Context(), db.CreateGitHubInstallationParams{
			WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
		})
		pemHeader := "-----BEGIN RSA PRIVATE " + "KEY-----"
		secrets := []string{"ghs_secret_123", pemHeader, "raw error text"}

		assertNoSecrets := func(t *testing.T, body, logOut string) {
			t.Helper()
			for _, secret := range secrets {
				if strings.Contains(body, secret) {
					t.Fatalf("secret %q leaked in response body: %s", secret, body)
				}
				if strings.Contains(logOut, secret) {
					t.Fatalf("secret %q leaked in slog output: %s", secret, logOut)
				}
			}
		}

		// 1. Raw error text + token + PEM header returned directly by minter.
		code, body, logOut := callHandler(t, &recordingDaemonGitHubTokenMinter{
			err: errors.New("raw error text ghs_secret_123 " + pemHeader),
		})
		if code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", code, body)
		}
		assertNoSecrets(t, body, logOut)

		// 2. Secret injected inside UpstreamError.Op.
		code, body, logOut = callHandler(t, &recordingDaemonGitHubTokenMinter{
			err: &mint.UpstreamError{Op: "mint ghs_secret_123 " + pemHeader + " raw error text", Status: 502},
		})
		if code != http.StatusForbidden || !strings.Contains(logOut, "upstream_op=unknown") {
			t.Fatalf("status=%d body=%s log=%s", code, body, logOut)
		}
		assertNoSecrets(t, body, logOut)

		// 3. Real minter with secret-bearing invalid PEM.
		t.Setenv("GITHUB_APP_ID", "4093382")
		t.Setenv("GITHUB_APP_PRIVATE_KEY", pemHeader+"\nghs_secret_123 raw error text")
		code, body, logOut = callHandler(t, githubAppDaemonTokenMinter{})
		if code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", code, body)
		}
		assertNoSecrets(t, body, logOut)

		// 4. Real minter with secret-bearing upstream response body and header.
		fg := newFakeDaemonGitHubUpstream(t)
		fg.secretHeaderBody = "ghs_secret_123 " + pemHeader + " raw error text"
		fg.mintStatus = http.StatusBadGateway
		t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)
		code, body, logOut = callHandler(t, githubAppDaemonTokenMinter{})
		if code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", code, body)
		}
		assertNoSecrets(t, body, logOut)
	})
}

type multiInstallDaemonGitHubTokenMinter struct {
	errsByInstall map[int64]error
	calls         []int64
}

func (m *multiInstallDaemonGitHubTokenMinter) Mint(_ context.Context, installationID, _ int64, _ mint.Permissions, _ []string) (daemonGitHubToken, error) {
	m.calls = append(m.calls, installationID)
	if err, ok := m.errsByInstall[installationID]; ok {
		return daemonGitHubToken{}, err
	}
	return daemonGitHubToken{}, &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity}
}

func TestRequestDaemonGitHubTokenMultipleInstallationsPreserveMatchingFailure(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	const daemonID = "github-token-multi-install-test"
	const repoID = int64(555123)
	taskID := uuid.NewString()
	runtimeID := uuid.NewString()
	issueID := uuid.NewString()
	agentID := uuid.NewString()
	baseInstall := time.Now().UnixNano()%900000000 + 100000000
	instFirst := baseInstall + 1
	instMatch := baseInstall + 2
	instLast := baseInstall + 3

	sandbox := json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)
	metadata, err := json.Marshal(map[string]json.RawMessage{"daemon_sandbox": sandbox})
	if err != nil {
		t.Fatalf("marshal runtime metadata: %v", err)
	}
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent_runtime (id, workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, owner_id, last_seen_at) VALUES ($1,$2,$3,'token-multi-test','cloud','test','online','test',$4,$5,now())`, runtimeID, testWorkspaceID, daemonID, metadata, testUserID); err != nil {
		t.Fatalf("insert runtime: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id=$1`, runtimeID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent (id, workspace_id, name, description, runtime_mode, runtime_config, runtime_id, owner_id) VALUES ($1,$2,'daemon-token-multi-test','','local','{}',$3,$4)`, agentID, testWorkspaceID, runtimeID, testUserID); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id=$1`, agentID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO issue (id, workspace_id, title, status, priority, creator_id, creator_type, number, position) VALUES ($1,$2,'daemon token multi install test','in_progress','none',$3,'member',(SELECT COALESCE(MAX(number),0)+1 FROM issue WHERE workspace_id=$2),0)`, issueID, testWorkspaceID, testUserID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id=$1`, issueID) })
	if _, err := testPool.Exec(t.Context(), `INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, priority, work_dir) VALUES ($1,$2,$3,$4,'running',0,'/workspace/daemon-token-multi')`, taskID, agentID, runtimeID, issueID); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, taskID) })

	setHandlerTestWorkspaceRepos(t, []map[string]string{
		{"url": "https://github.com/org-first/repo-a.git"},
		{"url": "https://github.com/org-match/widget.git"},
		{"url": "https://github.com/org-last/repo-z.git"},
	})

	baseTime := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)
	for i, inst := range []struct {
		id    int64
		login string
	}{
		{instFirst, "org-first"},
		{instMatch, "org-match"},
		{instLast, "org-last"},
	} {
		if _, err := testHandler.Queries.CreateGitHubInstallation(t.Context(), db.CreateGitHubInstallationParams{
			WorkspaceID: parseUUID(testWorkspaceID), InstallationID: inst.id, AccountLogin: inst.login, AccountType: "Organization",
		}); err != nil {
			t.Fatalf("insert installation %d: %v", inst.id, err)
		}
		if _, err := testPool.Exec(t.Context(), `UPDATE github_installation SET created_at=$2 WHERE installation_id=$1`, inst.id, baseTime.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatalf("set created_at for installation %d: %v", inst.id, err)
		}
		t.Cleanup(func() {
			_, _ = testPool.Exec(context.Background(), `DELETE FROM github_installation WHERE installation_id=$1`, inst.id)
		})
	}

	callHandler := func(t *testing.T, minter daemonGitHubTokenMinter) (int, string, string) {
		t.Helper()
		h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}
		request := map[string]any{
			"task_id": taskID, "launch_path": "/workspace/daemon-token-multi/multica", "repo_id": repoID,
			"permissions": map[string]string{
				"contents": "read", "pull_requests": "read", "issues": "read",
				"checks": "read", "actions": "read", "metadata": "read",
			},
			"daemon_sandbox": json.RawMessage(sandbox),
		}
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/github/token", request, testWorkspaceID, daemonID)
		req = withURLParam(req, "id", taskID)
		logs := new(strings.Builder)
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		return w.Code, w.Body.String(), logs.String()
	}

	cases := []struct {
		name        string
		errs        map[int64]error
		wantLogSub  []string
		wantBodySub []string
	}{
		{
			name: "matching repo_full_name 403 not masked by trailing unrelated 422",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
				instMatch: &mint.UpstreamError{Op: "repository identity", Status: http.StatusForbidden, Reason: "rate_limit"},
				instLast:  &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
			},
			wantLogSub:  []string{"mint_stage=repo_full_name", "upstream_status=403", `upstream_op="repository identity"`, "upstream_reason=rate_limit", "installation_attempts="},
			wantBodySub: []string{"mint_stage=repo_full_name", "upstream_op=repository identity", "upstream_status=403", "upstream_reason=rate_limit"},
		},
		{
			name: "matching mint 403 rate_limit not masked by unrelated 422 before or after",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
				instMatch: &mint.UpstreamError{Op: "mint", Status: http.StatusForbidden, Reason: "rate_limit"},
				instLast:  &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
			},
			wantLogSub:  []string{"mint_stage=mint", "upstream_status=403", "upstream_reason=rate_limit", "installation_attempts="},
			wantBodySub: []string{"mint_stage=mint", "upstream_status=403", "upstream_reason=rate_limit"},
		},
		{
			name: "matching mint 422 permissions not masked by unrelated 422 repository_ids",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
				instMatch: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "permissions"},
				instLast:  &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
			},
			wantLogSub:  []string{"mint_stage=mint", "upstream_status=422", "upstream_reason=permissions", "installation_attempts="},
			wantBodySub: []string{"mint_stage=mint", "upstream_status=422", "upstream_reason=permissions"},
		},
		{
			name: "matching mint_scope 201 not masked by trailing unrelated 422",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity},
				instMatch: &mint.UpstreamError{Op: "mint scope", Status: http.StatusCreated},
				instLast:  &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity},
			},
			wantLogSub:  []string{"mint_stage=mint_scope", "upstream_status=201", `upstream_op="mint scope"`},
			wantBodySub: []string{"mint_stage=mint_scope", "upstream_op=mint scope", "upstream_status=201"},
		},
		{
			name: "matching repo_not_configured not masked by trailing unrelated 422",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity},
				instMatch: &daemonMintError{stage: mintStageRepoNotConfigured},
				instLast:  &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity},
			},
			wantLogSub:  []string{"mint_stage=repo_not_configured", "upstream_status=0"},
			wantBodySub: []string{"mint_stage=repo_not_configured"},
		},
		{
			name: "matching first before unrelated 422",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "repository identity", Status: http.StatusForbidden, Reason: "rate_limit"},
				instMatch: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
				instLast:  &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
			},
			wantLogSub:  []string{"mint_stage=repo_full_name", "upstream_status=403", "upstream_reason=rate_limit"},
			wantBodySub: []string{"mint_stage=repo_full_name", "upstream_status=403", "upstream_reason=rate_limit"},
		},
		{
			name: "matching last after unrelated 422s",
			errs: map[int64]error{
				instFirst: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
				instMatch: &mint.UpstreamError{Op: "mint", Status: http.StatusUnprocessableEntity, Reason: "repository_ids"},
				instLast:  &mint.UpstreamError{Op: "app identity", Status: http.StatusInternalServerError},
			},
			wantLogSub:  []string{"mint_stage=app_login", "upstream_status=500"},
			wantBodySub: []string{"mint_stage=app_login", "upstream_status=500"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body, logOut := callHandler(t, &multiInstallDaemonGitHubTokenMinter{errsByInstall: tc.errs})
			if code != http.StatusForbidden {
				t.Fatalf("status=%d body=%s, want 403", code, body)
			}
			for _, want := range tc.wantLogSub {
				if !strings.Contains(logOut, want) {
					t.Fatalf("log missing %q; log=%s", want, logOut)
				}
			}
			for _, want := range tc.wantBodySub {
				if !strings.Contains(body, want) {
					t.Fatalf("body missing %q; body=%s", want, body)
				}
			}
		})
	}

	t.Run("real minter succeeds across multiple installations when repo GET is rate-limited", func(t *testing.T) {
		validPEM := generateTestAppKeyPEM(t)
		t.Setenv("GITHUB_APP_ID", "123456")
		t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)

		var repoGetCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/app/installations/%d/access_tokens", instMatch):
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":                "ghs_matching_install_secret",
					"expires_at":           "2026-12-08T13:00:00Z",
					"permissions":          map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read", "metadata": "read"},
					"repository_selection": "selected",
					"repositories":         []map[string]any{{"id": repoID, "full_name": "org-match/widget"}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"message":"Some repositories are not accessible to this installation","errors":[{"resource":"Installation","field":"repository_ids","code":"invalid"}]}`)
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repositories/"):
				repoGetCalls++
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"message":"API rate limit exceeded for installation ID %d."}`, instMatch))
			case r.Method == http.MethodGet && r.URL.Path == "/app":
				_ = json.NewEncoder(w).Encode(map[string]string{"slug": "example-app"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		oldBase := githubAPIBase
		githubAPIBase = srv.URL
		t.Cleanup(func() { githubAPIBase = oldBase })

		code, body, logOut := callHandler(t, githubAppDaemonTokenMinter{})
		if code != http.StatusOK {
			t.Fatalf("status=%d body=%s, want 200", code, body)
		}
		if repoGetCalls != 0 {
			t.Fatalf("expected 0 GET /repositories/{id} calls when access_tokens includes full_name, got %d", repoGetCalls)
		}
		if !strings.Contains(body, "example-app[bot]") {
			t.Fatalf("expected bot_login in response, got %s", body)
		}
		if strings.Contains(logOut, "ghs_matching_install_secret") {
			t.Fatalf("token leaked into logs: %s", logOut)
		}
	})

	t.Run("real minter preserves rate_limit 403 and revokes token when repo GET is fallback and fails", func(t *testing.T) {
		validPEM := generateTestAppKeyPEM(t)
		t.Setenv("GITHUB_APP_ID", "123456")
		t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)

		var revoked bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/app/installations/%d/access_tokens", instMatch):
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":                "ghs_revoke_on_403_secret",
					"expires_at":           "2026-12-08T13:00:00Z",
					"permissions":          map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "actions": "read", "metadata": "read"},
					"repository_selection": "selected",
					"repositories":         []map[string]any{{"id": repoID}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"message":"Some repositories are not accessible","errors":[{"field":"repository_ids"}]}`)
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repositories/"):
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"message":"API rate limit exceeded for installation ID %d. ghs_BODYSECRET"}`, instMatch))
			case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
				revoked = true
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		oldBase := githubAPIBase
		githubAPIBase = srv.URL
		t.Cleanup(func() { githubAPIBase = oldBase })

		code, body, logOut := callHandler(t, githubAppDaemonTokenMinter{})
		if code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s, want 403", code, body)
		}
		if !revoked {
			t.Fatal("expected minted token to be revoked after repo_full_name 403")
		}
		for _, want := range []string{"mint_stage=repo_full_name", "upstream_status=403", "upstream_reason=rate_limit"} {
			if !strings.Contains(body, want) || !strings.Contains(logOut, want) {
				t.Fatalf("missing %q in body=%s or log=%s", want, body, logOut)
			}
		}
		for _, secret := range []string{"ghs_revoke_on_403_secret", "ghs_BODYSECRET", "API rate limit exceeded"} {
			if strings.Contains(body, secret) || strings.Contains(logOut, secret) {
				t.Fatalf("raw body/secret %q leaked into body=%s or log=%s", secret, body, logOut)
			}
		}
	})
}

func TestGithubAppDaemonTokenMinterUsesAccessTokenRepoFullNameWhenRepoGetRateLimited(t *testing.T) {
	validPEM := generateTestAppKeyPEM(t)
	t.Setenv("GITHUB_APP_ID", "123456")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", validPEM)

	fg := newFakeDaemonGitHubUpstream(t)
	fg.repoStatus = http.StatusForbidden
	fg.mintBody = map[string]any{
		"token":                "ghs_test_ephemeral_token",
		"expires_at":           "2026-12-08T13:00:00Z",
		"permissions":          map[string]string{"contents": "read", "metadata": "read"},
		"repository_selection": "selected",
		"repositories":         []map[string]any{{"id": 555123, "full_name": "org-match/widget"}},
	}
	perms := mint.Permissions{"contents": "read", "metadata": "read"}
	tok, err := (githubAppDaemonTokenMinter{}).Mint(t.Context(), 990002, 555123, perms, []string{"org-match/widget"})
	if err != nil {
		t.Fatalf("expected Mint to succeed from access_tokens repositories[].full_name even when GET /repositories/{id} returns 403, got err=%v", err)
	}
	if tok.RepoName != "org-match/widget" || tok.BotLogin != "test-app[bot]" {
		t.Fatalf("unexpected token metadata: %+v", tok)
	}
}

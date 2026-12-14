package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12619: commit_author_app is retired, so a stored flag leaves the claim in
// host mode with no bot identity. Only agent_git_identity_mode=bot (which the
// SQL migration sets for flagged workspaces) carries the bot identity.
func TestBuildClaimedTaskResponse_RetiredCommitAuthorAppCarriesNoBotIdentity(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	t.Setenv("GITHUB_APP_SLUG", "")

	agentID, runtimeID := sharedClaimAgent(t)
	var original []byte
	dbfx.QueryRow(t, `SELECT settings FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&original)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, original, testWorkspaceID)
	})

	cases := []struct {
		name     string
		settings string
		wantMode string
		wantBot  bool
	}{
		{"retired flag on", `{"commit_author_app":true}`, AgentGitIdentityModeHost, false},
		{"migrated flag plus bot mode", `{"commit_author_app":true,"agent_git_identity_mode":"bot"}`, AgentGitIdentityModeBot, true},
		{"retired flag off", `{"commit_author_app":false}`, AgentGitIdentityModeHost, false},
		{"explicit bot", `{"agent_git_identity_mode":"bot"}`, AgentGitIdentityModeBot, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbfx.Exec(t, `UPDATE workspace SET settings = $1::jsonb WHERE id = $2`, tc.settings, testWorkspaceID)
			issueID := dbfx.Issue(t, "claim git identity "+tc.name, nil)
			taskID := dbfx.Task(t, agentID, map[string]any{"runtime_id": runtimeID, "issue_id": issueID})
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'dispatched' WHERE id = $1`, taskID)
			task := db.AgentTaskQueue{
				ID:        parseUUID(taskID),
				AgentID:   parseUUID(agentID),
				RuntimeID: parseUUID(runtimeID),
				IssueID:   parseUUID(issueID),
				Status:    "dispatched",
			}
			runtime := db.AgentRuntime{ID: parseUUID(runtimeID), WorkspaceID: parseUUID(testWorkspaceID)}
			req := httptest.NewRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil)
			resp, _, _, _, _, failure := testHandler.buildClaimedTaskResponse(req, &task, runtime, runtimeID, testWorkspaceID)
			if failure != nil {
				t.Fatalf("claim failed: %+v", failure)
			}
			if resp.AgentGitIdentityMode != tc.wantMode {
				t.Fatalf("claim mode = %q, want %q", resp.AgentGitIdentityMode, tc.wantMode)
			}
			if got := resp.GitHubBotName != "" && resp.GitHubBotEmail != ""; got != tc.wantBot {
				t.Fatalf("claim bot identity = (%q, %q), want set=%v", resp.GitHubBotName, resp.GitHubBotEmail, tc.wantBot)
			}
		})
	}
}

package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAppCallUsageRejectsMachineCredentials(t *testing.T) {
	var agentID string
	if err := testPool.QueryRow(context.Background(),
		`SELECT id::text FROM agent WHERE workspace_id = $1 ORDER BY created_at LIMIT 1`, testWorkspaceID,
	).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	path := "/api/workspaces/" + testWorkspaceID + "/app-call-usage"
	call := func(token string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, testServer.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		// Auth must replace this forged human stamp with the task-token source.
		req.Header.Set("X-Actor-Source", "member")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}

	if code, body := call(testToken); code != http.StatusOK {
		t.Fatalf("owner session status = %d, want 200: %s", code, body)
	}

	taskToken := mintAgentTaskToken(t, agentID, ensureAgentTask(t, agentID), testUserID)
	if code, body := call(taskToken); code != http.StatusForbidden || strings.Contains(body, `"members"`) {
		t.Fatalf("owner-bound task token response = %d %s, want 403 without member usage", code, body)
	}
}

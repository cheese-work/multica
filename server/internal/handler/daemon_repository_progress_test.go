package handler

import (
	"context"
	"encoding/json"
	"testing"
)

func TestCompleteTaskPersistsUnknownRepositoryProgressFromOlderDaemon(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	var agentID, runtimeID string
	if err := testPool.QueryRow(ctx, `SELECT a.id, a.runtime_id FROM agent a WHERE a.workspace_id = $1 LIMIT 1`, testWorkspaceID).Scan(&agentID, &runtimeID); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	var issueID, taskID string
	if err := testPool.QueryRow(ctx, `INSERT INTO issue (workspace_id, title, status, priority, creator_id, creator_type, number, position) VALUES ($1, 'repository progress fixture', 'in_progress', 'none', $2, 'member', 111340, 0) RETURNING id`, testWorkspaceID, testUserID).Scan(&issueID); err != nil {
		t.Fatalf("create issue: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, `DELETE FROM issue WHERE id = $1`, issueID) })
	if err := testPool.QueryRow(ctx, `INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, started_at) VALUES ($1, $2, $3, 'running', 0, now()) RETURNING id`, agentID, runtimeID, issueID).Scan(&taskID); err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, `DELETE FROM agent_task_queue WHERE id = $1`, taskID) })
	if w := completeTaskViaHandler(t, taskID, "done"); w.Code != 200 {
		t.Fatalf("complete task: %d %s", w.Code, w.Body.String())
	}
	var raw []byte
	if err := testPool.QueryRow(ctx, `SELECT result->'repository_progress' FROM agent_task_queue WHERE id = $1`, taskID).Scan(&raw); err != nil {
		t.Fatalf("read completion result: %v", err)
	}
	var evidence struct {
		State    string `json:"state"`
		Complete bool   `json:"complete"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &evidence); err != nil {
		t.Fatalf("decode progress evidence: %v", err)
	}
	if evidence.State != "unknown" || evidence.Complete || evidence.Reason != "runtime_did_not_report" {
		t.Fatalf("repository progress = %+v, want explicit unknown for older runtime", evidence)
	}
}

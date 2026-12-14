package main

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-10255: evidence rows live 30 days, then the sweep removes them.
func TestGateEvaluationSweepKeepsThirtyDays(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := context.Background()
	q := db.New(testPool)
	workflowID := uuid.NewString()
	t.Cleanup(func() {
		testPool.Exec(ctx, `DELETE FROM workflow_gate_evaluation WHERE workflow_id = $1`, workflowID)
	})
	for name, age := range map[string]string{"expired": "31 days", "edge": "29 days", "fresh": "0 seconds"} {
		if _, err := testPool.Exec(ctx, `
			INSERT INTO workflow_gate_evaluation (workspace_id, workflow_id, attempt_id, issue_id, from_status, to_status,
				snapshot_revision, locked_revision, gate, kind, mode, verdict, write_outcome, created_at)
			VALUES ($1, $2, gen_random_uuid(), gen_random_uuid(), 'a', 'b', 1, 1, $3, 'core', 'block', 'allow', 'committed', now() - $4::interval)`,
			testWorkspaceID, workflowID, name, age); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := sweepGateEvaluations(ctx, q, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	rows, err := testPool.Query(ctx, `SELECT gate FROM workflow_gate_evaluation WHERE workflow_id = $1 ORDER BY gate`, workflowID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var gate string
		if err := rows.Scan(&gate); err != nil {
			t.Fatal(err)
		}
		left = append(left, gate)
	}
	if removed < 1 || len(left) != 2 || left[0] != "edge" || left[1] != "fresh" {
		t.Fatalf("removed=%d left=%v, want the 31-day row gone and the other two kept", removed, left)
	}
}

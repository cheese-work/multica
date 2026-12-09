package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestClaimPrefersClosingAndReviewStepsWithinAgedPriority(t *testing.T) {
	f := newClaimDecisionFixture(t, 6)
	agent := util.UUIDToString(f.agentID)
	runtime := util.UUIDToString(f.runtimeID)
	wakeupID := "00000000-0000-0000-0000-000000000001"
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO issue_wakeup(id,workspace_id,issue_id,agent_id,created_by,instruction,kind,mode)
VALUES ($1,$2,$3,$4,$5,'sweep','event','continuous')`, wakeupID, f.fx.WorkspaceID, f.issueID, agent, f.fx.UserID); err != nil {
		t.Fatalf("insert periodic sweep wakeup: %v", err)
	}
	f.fx.Cleanup(t, "DELETE FROM issue_wakeup WHERE id=$1", wakeupID)
	queue := func(title, step string, extra testutil.Cols) string {
		t.Helper()
		issue := f.fx.Issue(t, title)
		cols := testutil.Cols{
			"runtime_id": runtime, "issue_id": issue, "status": "queued", "priority": 3,
			"workflow_step": step, "created_at": testutil.Raw("now() - interval '1 minute'"),
		}
		for key, value := range extra {
			cols[key] = value
		}
		return f.fx.Task(t, agent, cols)
	}

	ordinary := queue("ordinary work", "in_progress", nil)
	sweep := queue("periodic sweep", "in_progress", testutil.Cols{
		"context": testutil.Raw("'{\"wakeup_id\":\"00000000-0000-0000-0000-000000000001\",\"wakeup_revision\":1}'::jsonb"),
	})
	review := queue("agent review", "agent_review", nil)
	approved := queue("approved close", "approved", nil)
	agentAccepted := queue("agent accepted close", "agent_accepted", nil)

	q := db.New(f.pool)
	candidates, err := q.ListQueuedClaimCandidatesByRuntime(context.Background(), db.ListQueuedClaimCandidatesByRuntimeParams{
		RuntimeID: f.runtimeID, AgingStepSecs: queueAgingStep.Seconds(),
	})
	if err != nil {
		t.Fatalf("ListQueuedClaimCandidatesByRuntime: %v", err)
	}
	batchCandidates, err := q.ListQueuedClaimCandidatesByRuntimes(context.Background(), db.ListQueuedClaimCandidatesByRuntimesParams{
		RuntimeIds: []pgtype.UUID{f.runtimeID}, AgingStepSecs: queueAgingStep.Seconds(),
	})
	if err != nil {
		t.Fatalf("ListQueuedClaimCandidatesByRuntimes: %v", err)
	}
	wantOrder := []string{approved, agentAccepted, review, ordinary, sweep}
	assertOrder := func(name string, rows []db.AgentTaskQueue) {
		t.Helper()
		got := make([]string, len(rows))
		for i, row := range rows {
			got[i] = util.UUIDToString(row.ID)
		}
		if len(got) != len(wantOrder) {
			t.Fatalf("%s candidate count = %d, want %d", name, len(got), len(wantOrder))
		}
		for i := range wantOrder {
			if got[i] != wantOrder[i] {
				t.Fatalf("%s candidate order = %v, want %v", name, got, wantOrder)
			}
		}
	}
	assertOrder("runtime", candidates)
	assertOrder("batch", batchCandidates)

	for _, want := range []string{approved, agentAccepted, review} {
		claimed, err := f.svc.ClaimTaskForRuntime(context.Background(), f.runtimeID)
		if err != nil {
			t.Fatalf("ClaimTaskForRuntime: %v", err)
		}
		if claimed == nil || util.UUIDToString(claimed.ID) != want {
			got := "<nil>"
			if claimed != nil {
				got = util.UUIDToString(claimed.ID)
			}
			t.Fatalf("claimed %s, want step-ranked task %s", got, want)
		}
	}

	// An ordinary run gains the top step rank after two aging intervals, so a
	// continuous stream of closing work cannot starve it forever.
	agedOrdinary := queue("aged ordinary", "in_progress", testutil.Cols{
		"created_at": testutil.Raw("now() - interval '2 hours'"),
	})
	freshClose := queue("fresh close", "approved", testutil.Cols{
		"created_at": testutil.Raw("now() - interval '1 minute'"),
	})
	claimed, err := f.svc.ClaimTaskForRuntime(context.Background(), f.runtimeID)
	if err != nil {
		t.Fatalf("ClaimTaskForRuntime after step aging: %v", err)
	}
	if claimed == nil || util.UUIDToString(claimed.ID) != agedOrdinary {
		got := "<nil>"
		if claimed != nil {
			got = util.UUIDToString(claimed.ID)
		}
		t.Fatalf("claimed %s, want aged ordinary task %s ahead of fresh close %s", got, agedOrdinary, freshClose)
	}
}

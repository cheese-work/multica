package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12916: a daemon whose disk is critically full sends hold_non_chat. The
// server must then hand it chat tasks only (DM and group), whichever path
// selects them: a fresh queued claim, an immediate redelivery after a lost
// claim response, or a stale-dispatch reclaim. Everything else stays put.

// queueDispatchedChatTask adds a chat task that is already dispatched and past
// its recovery window and prepare lease, i.e. what a lost claim response leaves.
func (f *claimDecisionFixture) queueDispatchedChatTask(t *testing.T, name, chatType string) string {
	t.Helper()
	agentID := f.fx.Agent(t, name, util.UUIDToString(f.runtimeID), testutil.Cols{
		"owner_id":             f.fx.UserID,
		"max_concurrent_tasks": 5,
	})
	session := f.fx.ChatSession(t, agentID)
	taskID := f.fx.Task(t, agentID, testutil.Cols{
		"runtime_id":               util.UUIDToString(f.runtimeID),
		"chat_session_id":          session,
		"status":                   "dispatched",
		"dispatched_at":            testutil.Raw("now() - interval '2 minutes'"),
		"prepare_lease_expires_at": testutil.Raw("now() - interval '1 minute'"),
	})
	if chatType != "" {
		f.fx.InsertNoID(t, "channel_task_delivery", testutil.Cols{
			"task_id":         taskID,
			"binding_id":      uuid.NewString(),
			"installation_id": uuid.NewString(),
			"channel_type":    "slack",
			"channel_chat_id": "C-" + name,
			"chat_type":       chatType,
			"route_revision":  1,
		}, "task_id = $1", taskID)
	}
	return taskID
}

func idSet(tasks []db.AgentTaskQueue) map[string]bool {
	out := map[string]bool{}
	for _, task := range tasks {
		out[util.UUIDToString(task.ID)] = true
	}
	return out
}

func TestClaimTasksHoldingNonChat_QueuedMixedWork(t *testing.T) {
	ctx := context.Background()
	f := newClaimDecisionFixture(t, 5)
	issueA := f.insertTask(t, "queued")
	f.addRuntimeAgentWithTask(t, "hold-issue-agent-b")
	dm := f.queueChatTask(t, "hold-dm-agent", "p2p")
	web := f.queueChatTask(t, "hold-web-agent", "")
	group := f.queueChatTask(t, "hold-group-agent", "group")
	ids := []pgtype.UUID{f.runtimeID}

	claimed, _, err := f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, ids, 10, nil, true, nil)
	if err != nil {
		t.Fatalf("held claim: %v", err)
	}
	got := idSet(claimed)
	if got[issueA] {
		t.Fatal("held claim returned an issue task")
	}
	if !got[dm] || !got[web] || !got[group] || len(claimed) != 3 {
		t.Fatalf("held claim returned %d tasks (dm=%v web=%v group=%v), want all three chat tasks and no issue task", len(claimed), got[dm], got[web], got[group])
	}

	// Releasing the hold gives the issue tasks that were left queued.
	claimed, _, err = f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, ids, 10, nil, false, nil)
	if err != nil {
		t.Fatalf("released claim: %v", err)
	}
	chat, issue := countChat(claimed)
	if chat != 0 || issue != 2 {
		t.Fatalf("released claim chat=%d issue=%d, want the 2 issue tasks that stayed queued", chat, issue)
	}
}

func TestClaimTasksHoldingNonChat_HeldIssueTaskStaysQueuedWithoutChat(t *testing.T) {
	ctx := context.Background()
	f := newClaimDecisionFixture(t, 5)
	issue := f.insertTask(t, "queued")
	claimed, _, err := f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, []pgtype.UUID{f.runtimeID}, 5, nil, true, nil)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("held claim with only an issue queued = %d tasks, err %v; want 0", len(claimed), err)
	}
	var status string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM agent_task_queue WHERE id = $1`, issue).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("issue task status = %q, err %v; want queued", status, err)
	}
}

func TestClaimTasksHoldingNonChat_RedeliveryAfterLostResponse(t *testing.T) {
	ctx := context.Background()
	f := newClaimDecisionFixture(t, 5)
	issue := f.insertTask(t, "dispatched")
	group := f.queueDispatchedChatTask(t, "hold-redeliver-group", "group")
	dm := f.queueDispatchedChatTask(t, "hold-redeliver-dm", "p2p")
	ids := []pgtype.UUID{f.runtimeID}
	recovery := &UndeliveredClaimRecovery{RuntimeIDs: ids, HeldTaskIDs: []pgtype.UUID{}}

	claimed, _, err := f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, ids, 10, nil, true, recovery)
	if err != nil {
		t.Fatalf("held recovery claim: %v", err)
	}
	got := idSet(claimed)
	if got[issue] || !got[group] || !got[dm] {
		t.Fatalf("held recovery returned issue=%v group=%v dm=%v; want chat only", got[issue], got[group], got[dm])
	}

	// The issue task was not touched: a released recovery redelivers it.
	claimed, _, err = f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, ids, 10, nil, false, recovery)
	if err != nil {
		t.Fatalf("released recovery claim: %v", err)
	}
	if !idSet(claimed)[issue] {
		t.Fatal("released recovery did not redeliver the issue task that was held back")
	}
}

func TestClaimTasksHoldingNonChat_StaleReclaim(t *testing.T) {
	ctx := context.Background()
	f := newClaimDecisionFixture(t, 5)
	issue := f.insertTask(t, "dispatched")
	group := f.queueDispatchedChatTask(t, "hold-reclaim-group", "group")
	ids := []pgtype.UUID{f.runtimeID}

	claimed, _, err := f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, ids, 10, nil, true, nil)
	if err != nil {
		t.Fatalf("held claim: %v", err)
	}
	got := idSet(claimed)
	if got[issue] || !got[group] {
		t.Fatalf("held stale reclaim returned issue=%v group=%v; want the group chat task only", got[issue], got[group])
	}

	claimed, _, err = f.svc.ClaimTasksForRuntimesHoldingNonChat(ctx, ids, 10, nil, false, nil)
	if err != nil {
		t.Fatalf("released claim: %v", err)
	}
	if !idSet(claimed)[issue] {
		t.Fatal("released claim did not reclaim the issue task that was held back")
	}
}

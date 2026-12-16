package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// TestClaimTasksForRuntimes_PromotesDeferredAndEmitsQueuedEvent is the
// regression test for the PR #5193 review must-fix: the batch promote step must
// replay the singular service method's per-row side effects — emit the
// deferred→queued (`task:queued`) event AND invalidate the empty-claim verdict
// via NotifyTaskEnqueued — so a just-promoted deferred task is claimable in the
// SAME batch call rather than sitting idle until the empty key's TTL.
//
// The empty-claim cache is nil in tests (no Redis), so this asserts the two
// directly observable halves of the fix: (1) the promoted task is claimed this
// round, and (2) a `task:queued` event is published for it.
func TestClaimTasksForRuntimes_PromotesDeferredAndEmitsQueuedEvent(t *testing.T) {
	ctx := context.Background()
	pool := newTaskClaimRacePool(t)
	bus := events.New()

	var mu sync.Mutex
	queuedTaskIDs := map[string]int{}
	bus.Subscribe(protocol.EventTaskQueued, func(e events.Event) {
		if payload, ok := e.Payload.(map[string]any); ok {
			if id, ok := payload["task_id"].(string); ok {
				mu.Lock()
				queuedTaskIDs[id]++
				mu.Unlock()
			}
		}
	})

	svc := NewTaskService(db.New(pool), pool, nil, bus)
	rt, deferredTaskID := deferredBatchFixture(t, ctx, pool)

	got, _, err := svc.ClaimTasksForRuntimes(ctx, []pgtype.UUID{util.MustParseUUID(rt)}, 5)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(got) != 1 || util.UUIDToString(got[0].ID) != deferredTaskID {
		t.Fatalf("expected the promoted deferred task %s to be claimed this round, got %d tasks", deferredTaskID, len(got))
	}

	mu.Lock()
	n := queuedTaskIDs[deferredTaskID]
	mu.Unlock()
	if n != 1 {
		t.Fatalf("expected exactly one task:queued event for the promoted task, got %d", n)
	}
}

// A retry may be scheduled before its issue becomes overdue and fire later.
func TestClaimDeferredRetryRecordsOverdueSignal(t *testing.T) {
	for _, path := range []string{"batch", "single"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			pool := newTaskClaimRacePool(t)
			rt, taskID := deferredBatchFixture(t, ctx, pool)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM activity_log WHERE issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID)
			})
			if _, err := pool.Exec(ctx, `UPDATE issue SET due_date = current_date - 2
		WHERE id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE agent_task_queue SET retry_of_task_id = id WHERE id = $1`, taskID); err != nil {
				t.Fatal(err)
			}
			svc := NewTaskService(db.New(pool), pool, nil, events.New())
			if path == "batch" {
				got, _, err := svc.ClaimTasksForRuntimes(ctx, []pgtype.UUID{util.MustParseUUID(rt)}, 5)
				if err != nil || len(got) != 1 {
					t.Fatalf("claim = %d tasks, %v", len(got), err)
				}
			} else if err := svc.PromoteDueDeferredTasksForRuntime(ctx, util.MustParseUUID(rt)); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM activity_log
		WHERE issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = $1) AND action = 'overdue_run'`, taskID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("overdue signals = %d, want 1", count)
			}
		})
	}
}

func TestDeferredPromotionRollsBackWhenOverdueSignalFails(t *testing.T) {
	ctx := context.Background()
	pool := newTaskClaimRacePool(t)
	rt, taskID := deferredBatchFixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `UPDATE issue SET due_date = current_date - 2
		WHERE id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("fail_overdue_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = '%s') AND NEW.action = 'overdue_run'
		THEN RAISE EXCEPTION 'test signal failure'; END IF; RETURN NEW; END $$`, name, taskID)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP FUNCTION "+name+"() CASCADE") })
	if _, err := pool.Exec(ctx, "CREATE TRIGGER "+name+" BEFORE INSERT ON activity_log FOR EACH ROW EXECUTE FUNCTION "+name+"()"); err != nil {
		t.Fatal(err)
	}
	svc := NewTaskService(db.New(pool), pool, nil, events.New())
	if err := svc.PromoteDueDeferredTasksForRuntime(ctx, util.MustParseUUID(rt)); err == nil {
		t.Fatal("expected signal failure")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "deferred" {
		t.Fatalf("status = %s, want deferred after rollback", status)
	}
}

func TestConcurrentDeferredPromotionRecordsOneOverdueSignal(t *testing.T) {
	ctx := context.Background()
	pool := newTaskClaimRacePool(t)
	rt, taskID := deferredBatchFixture(t, ctx, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM activity_log WHERE issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID)
	})
	if _, err := pool.Exec(ctx, `UPDATE issue SET due_date = current_date - 2
		WHERE id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID); err != nil {
		t.Fatal(err)
	}
	svc := NewTaskService(db.New(pool), pool, nil, events.New())
	start := make(chan struct{})
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			errs <- svc.PromoteDueDeferredTasksForRuntime(ctx, util.MustParseUUID(rt))
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM activity_log
		WHERE issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = $1) AND action = 'overdue_run'`, taskID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("overdue signals = %d, want 1", count)
	}
}

func TestDeferredPromotionRetriesWhenIssueIsLocked(t *testing.T) {
	ctx := context.Background()
	pool := newTaskClaimRacePool(t)
	rt, taskID := deferredBatchFixture(t, ctx, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM activity_log WHERE issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID)
	})
	if _, err := pool.Exec(ctx, `UPDATE issue SET due_date = current_date - 2
		WHERE id = (SELECT issue_id FROM agent_task_queue WHERE id = $1)`, taskID); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM issue WHERE id = (SELECT issue_id FROM agent_task_queue WHERE id = $1) FOR NO KEY UPDATE`, taskID); err != nil {
		t.Fatal(err)
	}
	svc := NewTaskService(db.New(pool), pool, nil, events.New())
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := svc.PromoteDueDeferredTasksForRuntime(limited, util.MustParseUUID(rt)); err != nil || limited.Err() != nil {
		t.Fatalf("expected immediate contention skip, got %v (context %v)", err, limited.Err())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status); err != nil || status != "deferred" {
		t.Fatalf("status after contention = %q, %v", status, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.PromoteDueDeferredTasksForRuntime(ctx, util.MustParseUUID(rt)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM activity_log WHERE issue_id = (SELECT issue_id FROM agent_task_queue WHERE id = $1) AND action = 'overdue_run'`, taskID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("signals after retry = %d, %v", count, err)
	}
}

// deferredBatchFixture provisions one runtime + agent with a single DEFERRED
// task whose fire_at is already due. Returns the runtime id and the task id.
func deferredBatchFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (runtimeID, taskID string) {
	t.Helper()
	suffix := time.Now().UnixNano()

	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ($1,$2) RETURNING id`,
		"Deferred Batch Test", fmt.Sprintf("deferred-batch-%d@multica.ai", suffix)).Scan(&userID); err != nil {
		t.Fatalf("create user: %v", err)
	}
	var workspaceID string
	if err := pool.QueryRow(ctx, `INSERT INTO workspace (name, slug, description, issue_prefix) VALUES ($1,$2,$3,$4) RETURNING id`,
		"Deferred Batch Test", fmt.Sprintf("deferred-batch-%d", suffix), "temp deferred batch test", "DBR").Scan(&workspaceID); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1,$2,'owner')`, workspaceID, userID); err != nil {
		t.Fatalf("create member: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_runtime (workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, last_seen_at, visibility, owner_id)
		VALUES ($1, 'daemon-deferred', 'Deferred RT', 'cloud', 'deferred_provider', 'online', 'x', '{}'::jsonb, now(), 'private', $2)
		RETURNING id`, workspaceID, userID).Scan(&runtimeID); err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	var agentID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, description, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
		VALUES ($1, 'Deferred Agent', '', 'cloud', '{}'::jsonb, $2, 'private', 5, $3)
		RETURNING id`, workspaceID, runtimeID, userID).Scan(&agentID); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	var issueID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO issue (workspace_id, title, status, priority, creator_id, creator_type, number, position)
		VALUES ($1, 'deferred issue', 'in_progress', 'none', $2, 'member', 700001, 0)
		RETURNING id`, workspaceID, userID).Scan(&issueID); err != nil {
		t.Fatalf("create issue: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, issue_id, status, priority, context, runtime_id, fire_at)
		VALUES ($1, $2, 'deferred', 0, '{}'::jsonb, $3, now() - interval '1 minute')
		RETURNING id`, agentID, issueID, runtimeID).Scan(&taskID); err != nil {
		t.Fatalf("create deferred task: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		pool.Exec(c, `DELETE FROM agent_task_queue WHERE agent_id = $1`, agentID)
		pool.Exec(c, `DELETE FROM issue WHERE workspace_id = $1`, workspaceID)
		pool.Exec(c, `DELETE FROM agent WHERE id = $1`, agentID)
		pool.Exec(c, `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
		pool.Exec(c, `DELETE FROM member WHERE workspace_id = $1 AND user_id = $2`, workspaceID, userID)
		pool.Exec(c, `DELETE FROM workspace WHERE id = $1`, workspaceID)
		pool.Exec(c, `DELETE FROM "user" WHERE id = $1`, userID)
	})
	return runtimeID, taskID
}

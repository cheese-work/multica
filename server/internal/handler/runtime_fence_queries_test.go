package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Each case drives one fenced query through its generated Go method, on the
// real query path (no mocks). For every query there are two runs:
//
//   - match:   the agent is bound to the task's runtime, so the task must be
//              returned.
//   - rebound: the agent is moved to a second runtime after the task was
//              created. The task still names the first runtime, so the fence
//              must exclude it.
//
// Each run builds its own runtime, agent and task, because claim and reclaim
// mutate the rows they return. Only the fence differs between the two runs:
// the runtime is online and fresh in both.
//
// Not covered here: PromoteDueDeferredTasksForRuntimes. On main its batch body
// carries no agent fence at all, so a rebound deferred task is promoted. That
// is pre-existing and this change does not alter it.

type rfqFix struct {
	rt, agent, task pgtype.UUID
}

type rfqCase struct {
	name  string
	state testutil.Cols
	// call runs the query for the fixture. It reports whether the task was
	// returned, or for the deferred-fire lookup whether a fire time came back.
	call func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error)
}

var (
	rfqQueued     = testutil.Cols{"status": "queued"}
	rfqDispatched = testutil.Cols{
		"status":        "dispatched",
		"dispatched_at": testutil.Raw("now() - interval '1 hour'"),
	}
	rfqQueuedFuture = testutil.Cols{
		"status":      "queued",
		"eligible_at": testutil.Raw("now() + interval '1 hour'"),
	}
)

func rfqContains(rows []db.AgentTaskQueue, id pgtype.UUID) bool {
	for _, r := range rows {
		if r.ID == id {
			return true
		}
	}
	return false
}

var rfqCases = []rfqCase{
	{
		// agent.sql ClaimAgentTask: the claim fence.
		name:  "ClaimAgentTask",
		state: rfqQueued,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			row, err := q.ClaimAgentTask(ctx, db.ClaimAgentTaskParams{
				AgentID:          f.agent,
				RuntimeID:        f.rt,
				RuntimeStaleSecs: 3600,
				PrepareLeaseSecs: 60,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			return row.ID == f.task, nil
		},
	},
	{
		// agent.sql ListQueuedClaimCandidatesByRuntime.
		name:  "ListQueuedClaimCandidatesByRuntime",
		state: rfqQueued,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			rows, err := q.ListQueuedClaimCandidatesByRuntime(ctx, db.ListQueuedClaimCandidatesByRuntimeParams{
				RuntimeID: f.rt,
			})
			if err != nil {
				return false, err
			}
			return rfqContains(rows, f.task), nil
		},
	},
	{
		// agent.sql ListQueuedClaimCandidatesByRuntimes.
		name:  "ListQueuedClaimCandidatesByRuntimes",
		state: rfqQueued,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			rows, err := q.ListQueuedClaimCandidatesByRuntimes(ctx, db.ListQueuedClaimCandidatesByRuntimesParams{
				RuntimeIds: []pgtype.UUID{f.rt},
			})
			if err != nil {
				return false, err
			}
			return rfqContains(rows, f.task), nil
		},
	},
	{
		// agent.sql ReclaimStaleDispatchedTaskForRuntime: single reclaim.
		name:  "ReclaimStaleDispatchedTaskForRuntime",
		state: rfqDispatched,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			row, err := q.ReclaimStaleDispatchedTaskForRuntime(ctx, db.ReclaimStaleDispatchedTaskForRuntimeParams{
				RuntimeID:          f.rt,
				PrepareLeaseSecs:   60,
				ClaimRecoverySecs:  1,
				DeliveryWindowSecs: 3600,
				RuntimeStaleSecs:   3600,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			return row.ID == f.task, nil
		},
	},
	{
		// agent.sql ReclaimStaleDispatchedTasksForRuntimes: batch reclaim.
		name:  "ReclaimStaleDispatchedTasksForRuntimes",
		state: rfqDispatched,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			rows, err := q.ReclaimStaleDispatchedTasksForRuntimes(ctx, db.ReclaimStaleDispatchedTasksForRuntimesParams{
				RuntimeIds:         []pgtype.UUID{f.rt},
				ExcludeTaskIds:     []pgtype.UUID{},
				ClaimRecoverySecs:  1,
				DeliveryWindowSecs: 3600,
				RuntimeStaleSecs:   3600,
				MaxTasks:           10,
				PrepareLeaseSecs:   60,
			})
			if err != nil {
				return false, err
			}
			for _, r := range rows {
				if r.ID == f.task {
					return true, nil
				}
			}
			return false, nil
		},
	},
	{
		// agent.sql RecoverUndeliveredDispatchedTasks: daemon-driven redelivery.
		name:  "RecoverUndeliveredDispatchedTasks",
		state: rfqDispatched,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			rows, err := q.RecoverUndeliveredDispatchedTasks(ctx, db.RecoverUndeliveredDispatchedTasksParams{
				PrepareLeaseSecs:   60,
				RuntimeIds:         []pgtype.UUID{f.rt},
				HeldTaskIds:        []pgtype.UUID{},
				DeliveryWindowSecs: 3600,
				RuntimeStaleSecs:   3600,
				MaxTasks:           10,
			})
			if err != nil {
				return false, err
			}
			return rfqContains(rows, f.task), nil
		},
	},
	{
		// agent.sql NextDeferredTaskFireAtForRuntimes, queued branch. Its fence
		// is the only one on this lookup. A fenced-out task reports no fire time.
		name:  "NextDeferredTaskFireAtForRuntimes",
		state: rfqQueuedFuture,
		call: func(ctx context.Context, q *db.Queries, f rfqFix) (bool, error) {
			at, err := q.NextDeferredTaskFireAtForRuntimes(ctx, db.NextDeferredTaskFireAtForRuntimesParams{
				RuntimeIds:       []pgtype.UUID{f.rt},
				RuntimeStaleSecs: 3600,
			})
			if err != nil {
				return false, err
			}
			return at.Valid, nil
		},
	},
}

// TestFenceQueriesMatchAndRebound runs every fenced query for a matching agent
// and for an agent rebound to another runtime. It is the caller-level check
// that each site excludes a task whose agent no longer belongs to its runtime.
func TestFenceQueriesMatchAndRebound(t *testing.T) {
	if testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	q := db.New(testPool)

	for _, c := range rfqCases {
		c := c
		t.Run(c.name+"/match", func(t *testing.T) {
			got, err := c.call(ctx, q, rfqFixture(t, c.state, false))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if !got {
				t.Fatalf("%s: task on its agent's own runtime was not returned", c.name)
			}
		})
		t.Run(c.name+"/rebound", func(t *testing.T) {
			got, err := c.call(ctx, q, rfqFixture(t, c.state, true))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if got {
				t.Fatalf("%s: task whose agent was rebound to another runtime was returned", c.name)
			}
		})
	}
}

// rfqFixture builds one runtime, one agent and one task in the requested
// state. When rebound is true the agent moves to a second runtime afterwards,
// so the task still names the first one.
func rfqFixture(t *testing.T, state testutil.Cols, rebound bool) rfqFix {
	t.Helper()
	rtID := dbfx.Runtime(t, "fence-rt-a")
	agentID := dbfx.Agent(t, "fence-agent", rtID)
	cols := testutil.Cols{"agent_id": agentID, "runtime_id": rtID, "priority": 0}
	for k, v := range state {
		cols[k] = v
	}
	taskID := dbfx.Task(t, agentID, cols)
	if rebound {
		other := dbfx.Runtime(t, "fence-rt-b")
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, other, agentID)
	}
	return rfqFix{rt: rfqUUID(t, rtID), agent: rfqUUID(t, agentID), task: rfqUUID(t, taskID)}
}

func rfqUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	var u pgtype.UUID
	if err := u.Scan(s); err != nil {
		t.Fatalf("parse uuid %q: %v", s, err)
	}
	return u
}

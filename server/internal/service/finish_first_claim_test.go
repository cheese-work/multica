package service

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12944 (CHE-12905 PR 2): Finish-First claim order. Settings:
//
//	workspace.settings.wip_cap.finish_first        true turns the order on (default off)
//	workspace.settings.wip_cap.max_wait_minutes    anti-starvation bound, default 120
//
// Tier, highest first: 3 urgent, human chat or waited past max_wait; 2 a warm
// session (the same agent finished a run of the issue with a resumable session
// at most 55 minutes ago); 1 a stamped started issue, oldest wip_started_at
// first; 0 fresh work. Within a tier the existing aged priority, workflow step
// and age order applies. One SQL function computes the tier for all three
// ORDER BYs and the claim bound.

const finishFirstOn = `{"wip_cap": {"finish_first": true}}`

func (f *wipFixture) queue(t *testing.T, title, issueStatus string, age string, prio int) (issue, task string) {
	t.Helper()
	issue = f.owned(t, title, testutil.Cols{"status": issueStatus})
	task = f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issue, "status": "queued", "priority": prio,
		"created_at": testutil.Raw("now() - interval '" + age + "'"),
	})
	return issue, task
}

// warm gives the issue a run the agent finished minutes ago with a session to resume.
func (f *wipFixture) warm(t *testing.T, issue string, minutesAgo int) {
	t.Helper()
	f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": issue, "status": "completed",
		"session_id":   "session-" + issue,
		"completed_at": testutil.Raw("now() - make_interval(mins => " + itoa(minutesAgo) + ")"),
	})
}

func itoa(n int) string { return strconv.Itoa(n) }

func (f *wipFixture) stampedAt(t *testing.T, issue, ago string) {
	t.Helper()
	f.fx.Exec(t, `UPDATE issue SET wip_started_at = now() - $2::interval WHERE id = $1`, issue, ago)
}

// candidateOrder is the order both candidate queries list, which must agree.
func (f *wipFixture) candidateOrder(t *testing.T) []string {
	t.Helper()
	q := db.New(f.pool)
	single, err := q.ListQueuedClaimCandidatesByRuntime(context.Background(), db.ListQueuedClaimCandidatesByRuntimeParams{
		RuntimeID: f.runtimeID, AgingStepSecs: queueAgingStep.Seconds(),
	})
	if err != nil {
		t.Fatal(err)
	}
	batch, err := q.ListQueuedClaimCandidatesByRuntimes(context.Background(), db.ListQueuedClaimCandidatesByRuntimesParams{
		RuntimeIds: []pgtype.UUID{f.runtimeID}, AgingStepSecs: queueAgingStep.Seconds(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(rows []db.AgentTaskQueue) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = util.UUIDToString(row.ID)
		}
		return out
	}
	if !slices.Equal(ids(single), ids(batch)) {
		t.Fatalf("candidate queries disagree:\n single %v\n batch  %v", ids(single), ids(batch))
	}
	return ids(single)
}

func (f *wipFixture) claimsInOrder(t *testing.T, n int) []string {
	t.Helper()
	var got []string
	for i := 0; i < n; i++ {
		got = append(got, f.claim(t))
	}
	return got
}

func TestFinishFirstOffKeepsThePriorityOrder(t *testing.T) {
	f := newWIPFixture(t, `{}`)
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	_, freshTask := f.queue(t, "fresh", "todo", "2 minutes", 3)
	want := []string{freshTask, warmTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	if got := f.claimsInOrder(t, 2); !slices.Equal(got, want) {
		t.Fatalf("claims = %v, want %v", got, want)
	}
}

func TestFinishFirstWarmSessionBeatsOlderFreshTodo(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	_, freshTask := f.queue(t, "fresh", "todo", "50 minutes", 3)
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	want := []string{warmTask, freshTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	if got := f.claimsInOrder(t, 2); !slices.Equal(got, want) {
		t.Fatalf("claims = %v, want %v", got, want)
	}
}

func TestFinishFirstColdSessionIsNotWarm(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	_, freshTask := f.queue(t, "fresh", "todo", "50 minutes", 3)
	coldIssue, coldTask := f.queue(t, "cold", "todo", "1 minute", 1)
	f.warm(t, coldIssue, 56) // past the 55 minute window
	noSession, noSessionTask := f.queue(t, "no session", "todo", "1 minute", 1)
	f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": noSession, "status": "completed",
		"completed_at": testutil.Raw("now() - interval '5 minutes'"),
	})
	got := f.candidateOrder(t)
	if got[0] != freshTask {
		t.Fatalf("candidates = %v, want the higher priority fresh task %s first (cold %s, sessionless %s)", got, freshTask, coldTask, noSessionTask)
	}
}

func TestFinishFirstStampedWIPOldestFirstThenFresh(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	_, freshTask := f.queue(t, "fresh", "todo", "50 minutes", 3)
	newerIssue, newerTask := f.queue(t, "stamped newer", "in_progress", "10 minutes", 3)
	olderIssue, olderTask := f.queue(t, "stamped older", "in_progress", "1 minute", 1)
	f.stampedAt(t, newerIssue, "2 hours")
	f.stampedAt(t, olderIssue, "30 hours")
	want := []string{olderTask, newerTask, freshTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	if got := f.claimsInOrder(t, 3); !slices.Equal(got, want) {
		t.Fatalf("claims = %v, want %v", got, want)
	}
}

func TestFinishFirstWarmBeatsStampedWIP(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	stampedIssue, stampedTask := f.queue(t, "stamped", "in_progress", "10 minutes", 3)
	f.stampedAt(t, stampedIssue, "30 hours")
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	want := []string{warmTask, stampedTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

func TestFinishFirstUrgentAndStarvedBeatWarm(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	_, urgentTask := f.queue(t, "urgent", "todo", "1 minute", 4)
	_, starvedTask := f.queue(t, "starved", "todo", "125 minutes", 0)
	_, waitingTask := f.queue(t, "waiting but not starved", "todo", "100 minutes", 0)
	got := f.candidateOrder(t)
	if len(got) != 4 || got[3] != waitingTask {
		t.Fatalf("candidates = %v, want the unstarved fresh task %s last", got, waitingTask)
	}
	tier3 := []string{urgentTask, starvedTask}
	if !slices.Contains(tier3, got[0]) || !slices.Contains(tier3, got[1]) || got[2] != warmTask {
		t.Fatalf("candidates = %v, want urgent %s and starved %s ahead of warm %s", got, urgentTask, starvedTask, warmTask)
	}
}

func TestFinishFirstMaxWaitIsConfigurable(t *testing.T) {
	f := newWIPFixture(t, `{"wip_cap": {"finish_first": true, "max_wait_minutes": 30}}`)
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	_, starvedTask := f.queue(t, "starved", "todo", "31 minutes", 0)
	want := []string{starvedTask, warmTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

// A fresh assignment from a person is new work, not a conversation: it does not
// outrank a warm session, while a chat run does.
func TestFinishFirstHumanAssignmentIsNotTopTier(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	_, assignedTask := f.queue(t, "assigned by a person", "todo", "10 minutes", 3)
	f.fx.Exec(t, `UPDATE agent_task_queue SET originator_source = 'direct_human' WHERE id = $1`, assignedTask)
	want := []string{warmTask, assignedTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

// The claim itself, not only the candidate lists, takes the starved run first.
func TestFinishFirstClaimTakesTheStarvedRunFirst(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	warmIssue, _ := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	_, starvedTask := f.queue(t, "starved", "todo", "125 minutes", 0)
	if got := f.claim(t); got != starvedTask {
		t.Fatalf("claimed %q, want the starved run %s", got, starvedTask)
	}
}

func TestFinishFirstHumanChatIsTopTier(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	warmIssue, warmTask := f.queue(t, "warm", "in_progress", "1 minute", 1)
	f.warm(t, warmIssue, 5)
	chat := f.fx.ChatSession(t, util.UUIDToString(f.agentID))
	chatTask := f.fx.Task(t, util.UUIDToString(f.agentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "chat_session_id": chat, "status": "queued", "priority": 0,
	})
	want := []string{chatTask, warmTask}
	if got := f.candidateOrder(t); !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

// The claim bound (CHE-10088) compares in the same order: a bound task at tier 2
// excludes a tier 0 task of the claiming agent even when that task outranks it by
// priority.
func TestFinishFirstClaimBoundUsesTheTier(t *testing.T) {
	f := newWIPFixture(t, finishFirstOn)
	otherAgent := f.fx.Agent(t, "other agent", util.UUIDToString(f.runtimeID), testutil.Cols{"max_concurrent_tasks": 5})
	boundIssue := f.fx.Issue(t, "bound issue", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": otherAgent})
	f.fx.Task(t, otherAgent, testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": boundIssue, "status": "completed",
		"session_id": "bound-session", "completed_at": testutil.Raw("now() - interval '5 minutes'"),
	})
	bound := f.fx.Task(t, otherAgent, testutil.Cols{
		"runtime_id": util.UUIDToString(f.runtimeID), "issue_id": boundIssue, "status": "queued", "priority": 1,
	})
	_, freshTask := f.queue(t, "fresh", "todo", "1 minute", 3)

	claim := func() (string, error) {
		var row db.AgentTaskQueue
		bt, err := db.New(f.pool).GetAgentTask(context.Background(), util.MustParseUUID(bound))
		if err != nil {
			t.Fatal(err)
		}
		row, err = db.New(f.pool).ClaimAgentTask(context.Background(), db.ClaimAgentTaskParams{
			AgentID: f.agentID, RuntimeID: f.runtimeID, PrepareLeaseSecs: 60, AgingStepSecs: queueAgingStep.Seconds(),
			UptoPriority: pgtype.Int4{Int32: bt.Priority, Valid: true}, UptoWorkflowStep: bt.WorkflowStep,
			UptoCreatedAt: bt.CreatedAt, UptoID: bt.ID,
		})
		return util.UUIDToString(row.ID), err
	}
	if id, err := claim(); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("claimed %s (err %v) past a higher tier bound, want none", id, err)
	}

	// Without the order on, the same bound lets the higher priority task through.
	f.setSettings(t, `{}`)
	if id, err := claim(); err != nil || id != freshTask {
		t.Fatalf("claimed %q (err %v) with finish_first off, want %s", id, err, freshTask)
	}
}

// A bound task that is gone leaves the supplied priority, step, time and id as
// the bound, in both modes: a run after it cannot jump the other agent.
func TestClaimBoundWithAMissingBoundTaskStillBounds(t *testing.T) {
	for _, settings := range []string{`{}`, finishFirstOn} {
		f := newWIPFixture(t, settings)
		_, later := f.queue(t, "later", "todo", "1 minute", 1)
		_, earlier := f.queue(t, "earlier", "todo", "2 minutes", 3)
		missing := util.MustParseUUID("00000000-0000-4000-8000-000000000001")
		claim := func(priority int32) (string, error) {
			row, err := db.New(f.pool).ClaimAgentTask(context.Background(), db.ClaimAgentTaskParams{
				AgentID: f.agentID, RuntimeID: f.runtimeID, PrepareLeaseSecs: 60, AgingStepSecs: queueAgingStep.Seconds(),
				UptoPriority: pgtype.Int4{Int32: priority, Valid: true}, UptoCreatedAt: pgtype.Timestamptz{Time: time.Now().Add(-90 * time.Second), Valid: true},
				UptoID: missing,
			})
			return util.UUIDToString(row.ID), err
		}
		// Bound at priority 2: only the priority 3 run is at or before it.
		if id, err := claim(2); err != nil || id != earlier {
			t.Fatalf("settings %s: claimed %q (err %v), want %s", settings, id, err, earlier)
		}
		if id, err := claim(2); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("settings %s: claimed %s (err %v) past the bound, want none; the later run was %s", settings, id, err, later)
		}
	}
}

package service

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
)

// Intake and router runs (a backlog release wakeup, a todo ready-check
// that routes away, a blocked unblock that hands to another agent with no owner)
// are not authorship. Runs that really author work stay authors (fail closed).

type intakeFx struct {
	f                principalFixture
	issue, agent, rt string
}

func newIntakeFx(t *testing.T) intakeFx {
	t.Helper()
	f, _, issue, agent := conditionFixture(t)
	x := intakeFx{f: f, issue: util.UUIDToString(issue), agent: agent}
	f.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, agent).Scan(&x.rt)
	return x
}

// task queues a completed run of the agent on the issue; wakeup marks it as a wakeup run.
func (x intakeFx) task(t *testing.T, wakeup bool) string {
	t.Helper()
	id := x.f.Insert(t, "agent_task_queue", map[string]any{
		"issue_id": x.issue, "agent_id": x.agent, "runtime_id": x.rt, "status": "completed",
	})
	if wakeup {
		x.f.Exec(t, `UPDATE agent_task_queue SET context = '{"wakeup_id":"00000000-0000-0000-0000-00000000abcd"}'::jsonb WHERE id = $1`, id)
	}
	return id
}

func (x intakeFx) log(t *testing.T, action, details string) {
	t.Helper()
	x.f.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3, $4, $5::jsonb)`, x.f.WorkspaceID, x.issue, x.agent, action, details)
}

// role records the workflow_role row the enqueue writes for a task at a step.
func (x intakeFx) role(t *testing.T, task, status string) {
	t.Helper()
	x.log(t, "workflow_role", `{"task_id":"`+task+`","agent_id":"`+x.agent+`","role":"agent","status":"`+status+`"}`)
}

// move is a status change the agent made from a run.
func (x intakeFx) move(t *testing.T, from, to string) {
	t.Helper()
	x.log(t, "status_changed", `{"from":"`+from+`","to":"`+to+`"}`)
}

// route is an issue route the agent made with no owner in the details.
func (x intakeFx) route(t *testing.T, from, to string) {
	t.Helper()
	x.log(t, "routed", `{"from_status":"`+from+`","to_status":"`+to+`"}`)
}

func (x intakeFx) chained(t *testing.T, task, step string) {
	t.Helper()
	x.log(t, "chained_run_entered", `{"task_id":"`+task+`","step":"`+step+`"}`)
}

func (x intakeFx) authors(t *testing.T) map[string]bool {
	t.Helper()
	got, err := IssueAuthors(context.Background(), x.f.q, util.MustParseUUID(x.issue), nil)
	if err != nil {
		t.Fatalf("IssueAuthors: %v", err)
	}
	out := map[string]bool{}
	for _, a := range got {
		out[a.TaskID] = true
	}
	return out
}

func TestIssueAuthorIntakeBacklogWakeupPromotionIsNotAuthorship(t *testing.T) {
	x := newIntakeFx(t)
	// The release wakeup queues at backlog, then promotes backlog -> todo.
	task := x.task(t, true)
	x.role(t, task, "backlog")
	x.move(t, "backlog", "todo")
	if x.authors(t)[task] {
		t.Fatalf("backlog release wakeup %s counted as author", task)
	}
}

func TestIssueAuthorIntakeTodoRouterIsNotAuthorship(t *testing.T) {
	for _, tc := range []struct{ name, to string }{
		{"todo to blocked", "blocked"},
		{"todo to in_progress handoff", "in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newIntakeFx(t)
			task := x.task(t, false)
			x.role(t, task, "todo")
			x.move(t, "todo", tc.to)
			if x.authors(t)[task] {
				t.Fatalf("todo ready-check run %s routing todo -> %s counted as author", task, tc.to)
			}
		})
	}
}

func TestIssueAuthorIntakeBlockedUnblockWithoutOwnerIsNotAuthorship(t *testing.T) {
	x := newIntakeFx(t)
	// No workflow_role row: the unblock run has no enqueue evidence, so only the
	// route it made can keep it out of the authors (fail closed otherwise).
	task := x.task(t, false)
	x.route(t, "blocked", "in_progress")
	if x.authors(t)[task] {
		t.Fatalf("blocked unblock run %s with no owner counted as author", task)
	}
}

// Negative controls: real authoring stays counted.

func TestIssueAuthorIntakeKeepsTodoWorkerThatMovesToReview(t *testing.T) {
	x := newIntakeFx(t)
	task := x.task(t, false)
	x.role(t, task, "todo")
	x.move(t, "todo", "agent_review")
	if !x.authors(t)[task] {
		t.Fatalf("todo worker %s that moved todo -> agent_review lost authorship", task)
	}
}

func TestIssueAuthorIntakeKeepsWakeupThatChainsIntoWork(t *testing.T) {
	x := newIntakeFx(t)
	task := x.task(t, true)
	x.role(t, task, "backlog")
	x.move(t, "backlog", "todo")
	x.chained(t, task, "in_progress")
	if !x.authors(t)[task] {
		t.Fatalf("wakeup %s that chained into in_progress lost authorship", task)
	}
}

func TestIssueAuthorIntakeKeepsInProgressAuthor(t *testing.T) {
	x := newIntakeFx(t)
	task := x.task(t, false)
	x.role(t, task, "in_progress")
	x.move(t, "in_progress", "agent_review")
	if !x.authors(t)[task] {
		t.Fatalf("in_progress author %s lost authorship", task)
	}
}

// A same-agent routing event in a later run must not erase an earlier author.
func TestIssueAuthorIntakeLaterRouteDoesNotEraseEarlierAuthor(t *testing.T) {
	x := newIntakeFx(t)
	author := x.task(t, false)
	x.role(t, author, "in_progress")
	// The same agent's next run unblocks the issue to in_progress.
	later := x.task(t, false)
	x.role(t, later, "blocked")
	x.route(t, "blocked", "in_progress")
	got := x.authors(t)
	if !got[author] {
		t.Fatalf("earlier in_progress author %s erased by a later route", author)
	}
	if got[later] {
		t.Fatalf("later unblock run %s counted as author", later)
	}
}

// The real three-lab sequence: google backlog->todo wakeup, anthropic
// todo->blocked->in_progress router with no owner, openai in_progress author.
// Only openai may remain.
func TestIssueAuthorIntakeThreeLabSequenceKeepsOnlyAuthor(t *testing.T) {
	x := newIntakeFx(t)
	labByModel := map[string]string{"gemini": "google", "claude": "anthropic", "gpt": "openai"}
	setModel := func(task, model string) {
		x.f.Exec(t, `UPDATE agent_task_queue SET applied_model = $2 WHERE id = $1`, task, model)
	}

	wakeup := x.task(t, true)
	setModel(wakeup, "gemini")
	x.role(t, wakeup, "backlog")
	x.move(t, "backlog", "todo")

	router := x.task(t, false)
	setModel(router, "claude")
	x.role(t, router, "todo")
	x.move(t, "todo", "blocked")
	x.route(t, "blocked", "in_progress")

	author := x.task(t, false)
	setModel(author, "gpt")
	x.role(t, author, "in_progress")
	x.move(t, "in_progress", "agent_review")

	got, err := IssueAuthors(context.Background(), x.f.q, util.MustParseUUID(x.issue), func(_, m string) string { return labByModel[m] })
	if err != nil {
		t.Fatalf("IssueAuthors: %v", err)
	}
	labs := map[string]bool{}
	for _, a := range got {
		labs[a.Lab] = true
		if a.TaskID != author {
			t.Fatalf("non-author task %s in authors (lab %s)", a.TaskID, a.Lab)
		}
	}
	if len(got) != 1 || !labs["openai"] {
		t.Fatalf("authors = %+v, want only the openai author", got)
	}
}

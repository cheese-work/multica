package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12408 fix 2: an agent that reassigns an issue sitting in an author step
// records the new assignee as the sticky author, so a later return to the
// author step re-dispatches the reassigned author and not the first one.

// ownRuntimeActor is agentActor on the runtime the agent itself is bound to, so
// the run counts toward the agent's lab for review independence.
func ownRuntimeActor(t *testing.T, actor, issueID, step string) (taskID string) {
	t.Helper()
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, actor).Scan(&runtimeID)
	return dbfx.Task(t, actor, testutil.Cols{
		"issue_id": issueID, "runtime_id": runtimeID, "status": "running", "workflow_step": step,
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
}

// agentActor is a running run of actor on issueID, as headers a task token
// would carry.
func agentActor(t *testing.T, actor, issueID, step string) (taskID string) {
	t.Helper()
	return dbfx.Task(t, actor, testutil.Cols{
		"issue_id": issueID, "runtime_id": handlerTestRuntimeID(t), "status": "running", "workflow_step": step,
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
}

func TestAuthorHandler_AgentReassignmentUpdatesTheStickyAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	issueID := c.issue(t)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.authorID {
		t.Fatalf("first author = %s, want the table author %s", id, c.authorID)
	}

	taskID := agentActor(t, c.reviewer, issueID, "in_progress")
	agentUpdateIssue(t, issueID, c.reviewer, taskID, map[string]any{"assignee_type": "agent", "assignee_id": c.person}).Want(http.StatusOK)

	if typ, id, found := authorOf(t, issueID); !found || typ != "agent" || id != c.person {
		t.Fatalf("sticky author after an agent reassignment = (%s, %s, found=%v), want agent %s", typ, id, found, c.person)
	}
	// The review round returns the issue to the author step.
	updateIssueForTest(t, issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.person {
		t.Fatalf("assignee on return = %s, want the reassigned author %s", id, c.person)
	}
}

func TestAuthorHandler_AgentReassignmentToRouterKeepsTheAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	c.setRouter(t, c.person)
	issueID := c.issue(t)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

	taskID := agentActor(t, c.reviewer, issueID, "in_progress")
	agentUpdateIssue(t, issueID, c.reviewer, taskID, map[string]any{"assignee_type": "agent", "assignee_id": c.person}).Want(http.StatusOK)

	if typ, id, found := authorOf(t, issueID); !found || typ != "agent" || id != c.authorID {
		t.Fatalf("sticky author = (%s, %s, found=%v), want the Router never recorded: still %s", typ, id, found, c.authorID)
	}
}

// completeAuthorRun finishes a running run through the completion path.
func completeAuthorRun(t *testing.T, taskID string) {
	t.Helper()
	if _, err := testHandler.TaskService.CompleteTask(context.Background(), parseUUID(taskID), []byte(`{}`), "", "", "", false, "", ""); err != nil {
		t.Fatalf("complete task: %v", err)
	}
}

// An author who holds the issue without a recorded move (the assignee changed
// outside a workflow write) is recorded as the sticky author when its run
// finishes on the author step, so the next review round returns to it.
func TestAuthorHandler_RunCompletionRefreshesTheStickyAuthor(t *testing.T) {
	c := newAuthorCase(t)
	c.route(t, c.authorID)
	issueID := c.issue(t)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, c.person)
	if _, id, _ := authorOf(t, issueID); id != c.authorID {
		t.Fatalf("precondition: sticky author = %s, want the table author %s", id, c.authorID)
	}

	completeAuthorRun(t, agentActor(t, c.person, issueID, "in_progress"))

	if typ, id, found := authorOf(t, issueID); !found || typ != "agent" || id != c.person {
		t.Fatalf("sticky author after the run = (%s, %s, found=%v), want agent %s", typ, id, found, c.person)
	}
	updateIssueForTest(t, issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id != c.person {
		t.Fatalf("assignee on return = %s, want the author who finished the run %s", id, c.person)
	}
}

// CHE-12570 on completion: an override scoped to another workflow does not make
// the finishing author a Router here, so its run still refreshes the author. An
// override for this workflow's own step, or a status-wide one, still excludes it.
func TestAuthorHandler_RunCompletionScopesTheRouterExclusion(t *testing.T) {
	for name, tc := range map[string]struct {
		overrideKey func(workflowID string) string
		refreshed   bool
	}{
		"other workflow": {func(string) string { return "11111111-2222-4333-8444-555555555555:need_decision" }, true},
		"this workflow":  {func(wf string) string { return wf + ":need_decision" }, false},
		"status-wide":    {func(string) string { return "need_decision" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newAuthorCase(t)
			c.route(t, c.authorID)
			c.setRouter(t, c.otherAuthor)
			// need_decision is a routing step here: an override of a step that is
			// not one routes nothing (CHE-12670).
			dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{background_agents,routing,statuses}', '["todo","need_decision"]'::jsonb) WHERE id = $1`, testWorkspaceID)
			issueID := c.issue(t)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{background_agents,routing,overrides}', jsonb_build_object($2::text, $3::text)) WHERE id = $1`,
				testWorkspaceID, tc.overrideKey(projectWorkflowID(t, c.projectID)), c.person)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, c.person)

			completeAuthorRun(t, agentActor(t, c.person, issueID, "in_progress"))

			want := c.authorID
			if tc.refreshed {
				want = c.person
			}
			if _, id, found := authorOf(t, issueID); !found || id != want {
				t.Fatalf("sticky author = (%s, found=%v), want %s", id, found, want)
			}
			if tc.refreshed {
				updateIssueForTest(t, issueID, map[string]any{"status": "todo"}).Want(http.StatusOK)
				updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
				if _, _, id := issueStatusAndAssignee(t, issueID); id != c.person {
					t.Fatalf("assignee on return = %s, want the author who finished %s", id, c.person)
				}
			}
		})
	}
}

func TestAuthorHandler_RunCompletionKeepsTheAuthorWhenItShouldNotMove(t *testing.T) {
	for name, tc := range map[string]struct {
		router   bool   // the finishing agent is the Router
		runAgent string // "person" is the assignee; "reviewer" is not
		status   string // the step the issue sits on when the run finishes
	}{
		"router":        {router: true, runAgent: "person", status: "in_progress"},
		"not assignee":  {runAgent: "reviewer", status: "in_progress"},
		"left the step": {runAgent: "person", status: "blocked"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newAuthorCase(t)
			c.route(t, c.authorID)
			if tc.router {
				c.setRouter(t, c.person)
			}
			issueID := c.issue(t)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2, status = $3 WHERE id = $1`, issueID, c.person, tc.status)
			actor := c.person
			if tc.runAgent == "reviewer" {
				actor = c.reviewer
			}

			completeAuthorRun(t, agentActor(t, actor, issueID, "in_progress"))

			if _, id, found := authorOf(t, issueID); !found || id != c.authorID {
				t.Fatalf("sticky author = (%s, found=%v), want it unchanged: %s", id, found, c.authorID)
			}
		})
	}
}

// reviewShapes are the two review steps that hold the independence rule: a
// reviewer handler and a fixed-agent handler on agent_review (the Design shape).
var reviewShapes = map[string]func(fixed string) map[string]any{
	"fixed agent":      func(fixed string) map[string]any { return handToAgent(fixed, "Review it.") },
	"reviewer handler": func(string) map[string]any { return map[string]any{"handler": map[string]any{"type": "reviewer"}} },
}

// reviewCase sets agent_review to the given shape and routes feat issues to a
// Claude author and a Codex reviewer, which it returns.
func (c authorCase) reviewCase(t *testing.T, shape func(fixed string) map[string]any) (author, reviewer string) {
	t.Helper()
	createTestCustomStatus(t, statusAgentReview, "started")
	author = reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer = reviewerAgent(t, "codex", "gpt-5.5")
	setColumnHandoff(t, c.projectID, statusAgentReview, shape(reviewer)).Want(http.StatusOK)
	table, _ := json.Marshal(map[string]any{"feat": map[string]any{"author": author, "reviewers": []string{reviewer}}})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'capability_routing' WHERE id = $1`, testWorkspaceID)
	})
	return author, reviewer
}

// The author holds the issue without a recorded move (the assignee changed
// outside a workflow write) and moves it to review itself. The move records the
// author, so the review round returns to it.
func TestAuthorHandler_HandoffToReviewRecordsTheMover(t *testing.T) {
	for name, shape := range reviewShapes {
		t.Run(name, func(t *testing.T) {
			c := newAuthorCase(t)
			_, reviewer := c.reviewCase(t, shape)
			person := reviewerAgent(t, "claude", "claude-sonnet-5-5") // not the table author
			issueID := c.issue(t)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, person)
			taskID := ownRuntimeActor(t, person, issueID, "in_progress")

			agentUpdateIssue(t, issueID, person, taskID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
			if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != reviewer {
				t.Fatalf("after the handoff: status %s assignee %s, want %s held by the reviewer %s", status, id, statusAgentReview, reviewer)
			}
			if typ, id, found := authorOf(t, issueID); !found || typ != "agent" || id != person {
				t.Fatalf("sticky author after the handoff = (%s, %s, found=%v), want the mover %s", typ, id, found, person)
			}
			// The review round sends the issue back to the author step.
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			if _, _, id := issueStatusAndAssignee(t, issueID); id != person {
				t.Fatalf("assignee on return = %s, want the author who handed it over %s", id, person)
			}
		})
	}
}

// A run of another agent bound to the author step (the reviewer's comment run)
// can finish during review. It is not the author's work: the author stays.
func TestAuthorHandler_LateObserverRunDoesNotReplaceTheAuthor(t *testing.T) {
	for name, shape := range reviewShapes {
		t.Run(name, func(t *testing.T) {
			c := newAuthorCase(t)
			person, _ := c.reviewCase(t, shape)
			issueID := c.issue(t)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, person)
			observer := ownRuntimeActor(t, reviewerAgent(t, "gemini", "gemini-3"), issueID, "in_progress")
			authorRun := ownRuntimeActor(t, person, issueID, "in_progress")
			agentUpdateIssue(t, issueID, person, authorRun, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)

			completeAuthorRun(t, observer)

			if typ, id, found := authorOf(t, issueID); !found || typ != "agent" || id != person {
				t.Fatalf("sticky author after the observer's run = (%s, %s, found=%v), want the author %s", typ, id, found, person)
			}
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			if _, _, id := issueStatusAndAssignee(t, issueID); id != person {
				t.Fatalf("assignee on return = %s, want the author %s, not the observer", id, person)
			}
		})
	}
}

// A run that finishes after the issue moved on never refreshes the author, even
// when it is the previous assignee's own run: the move records the author.
func TestAuthorHandler_RunCompletionAfterMoveOnKeepsTheAuthor(t *testing.T) {
	for name, shape := range reviewShapes {
		t.Run(name, func(t *testing.T) {
			c := newAuthorCase(t)
			person, _ := c.reviewCase(t, shape)
			issueID := c.issue(t)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, person)
			taskID := ownRuntimeActor(t, person, issueID, "in_progress")
			// A person moves the issue: nothing records the mover.
			updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)

			completeAuthorRun(t, taskID)

			if _, id, found := authorOf(t, issueID); !found || id != person {
				t.Fatalf("sticky author = (%s, found=%v), want the table author %s", id, found, person)
			}
		})
	}
}

// CHE-12408 fix 3: a workflow type with its own workflow (workflow_by_type) and
// no capability_routing entry never falls into the reviewers of unrelated
// types; the pick fails closed and names the missing entry.
func TestPickReviewer_SpecializedTypeDoesNotCrossFallIntoCodeReviewers(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	codeReviewer := reviewerAgent(t, "codex", "gpt-5.5")
	other := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	c := newReviewerCase(t, author, other)
	// The default entry lists only a same-lab reviewer, so it is exhausted; the
	// "build" entry holds an independent one.
	setWorkspaceSettings(t, mustJSON(t, map[string]any{
		"workflow_by_type": map[string]any{"design": "00000000-0000-4000-8000-000000000d51"},
		"capability_routing": map[string]any{
			"default": map[string]any{"author": author, "reviewers": []string{other}},
			"build":   map[string]any{"author": other, "reviewers": []string{codeReviewer}},
		},
	}))

	for title, wantPick := range map[string]bool{
		"design(x): a design issue": false, // specialized: fail closed
		"docs(x): an unlisted type": true,  // not specialized: unchanged cross-entry fallback
	} {
		issueID := dbfx.Issue(t, title, testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
		var runtimeID string
		dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, author).Scan(&runtimeID)
		dbfx.Task(t, author, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": "claude-sonnet-5-5"})
		ctx := context.Background()
		issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
		if err != nil {
			t.Fatal(err)
		}
		guard, err := testHandler.loadReviewerGuard(ctx, testHandler.Queries, issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		picked, found, refusal := testHandler.pickReviewer(ctx, testHandler.Queries, issue.WorkspaceID, issue.Title, issue.ParentIssueID, guard)
		if found != wantPick {
			t.Fatalf("%q: found = %v (picked %s, refusal %v), want %v", title, found, uuidToString(picked), refusal, wantPick)
		}
		if wantPick && uuidToString(picked) != codeReviewer {
			t.Fatalf("%q: picked %s, want %s", title, uuidToString(picked), codeReviewer)
		}
		if !wantPick {
			if refusal == nil || !strings.Contains(refusal.Error(), `"design"`) || !strings.Contains(refusal.Error(), "capability_routing") {
				t.Fatalf("%q: refusal = %v, want a blocker naming the missing capability_routing entry for design", title, refusal)
			}
		}
	}
}

// The "default" entry is no fallback for a specialized type either: an eligible
// default code reviewer is not picked for a type with its own workflow.
func TestPickReviewer_SpecializedTypeDoesNotFallToTheDefaultReviewers(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	codeReviewer := reviewerAgent(t, "codex", "gpt-5.5")
	c := newReviewerCase(t, author, codeReviewer)
	setWorkspaceSettings(t, mustJSON(t, map[string]any{
		"workflow_by_type": map[string]any{"design": "00000000-0000-4000-8000-000000000d51"},
		"capability_routing": map[string]any{
			"default": map[string]any{"author": author, "reviewers": []string{codeReviewer}},
		},
	}))

	for title, wantPick := range map[string]bool{
		"design(x): a design issue": false,
		"docs(x): an unlisted type": true,
	} {
		issueID := dbfx.Issue(t, title, testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
		var runtimeID string
		dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, author).Scan(&runtimeID)
		dbfx.Task(t, author, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": "claude-sonnet-5-5"})
		ctx := context.Background()
		issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
		if err != nil {
			t.Fatal(err)
		}
		guard, err := testHandler.loadReviewerGuard(ctx, testHandler.Queries, issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		picked, found, refusal := testHandler.pickReviewer(ctx, testHandler.Queries, issue.WorkspaceID, issue.Title, issue.ParentIssueID, guard)
		if found != wantPick {
			t.Fatalf("%q: found = %v (picked %s, refusal %v), want %v", title, found, uuidToString(picked), refusal, wantPick)
		}
		if !wantPick && (refusal == nil || !strings.Contains(refusal.Error(), "capability_routing")) {
			t.Fatalf("%q: refusal = %v, want a blocker naming the missing capability_routing entry", title, refusal)
		}
	}
}

// CHE-12408 fix 1: an author mentions the reviewer in a comment, then moves the
// issue to agent_review. The queued comment run (bound to in_progress) is the
// reviewer's only run on the issue: the handoff does not queue a second one.
// When the reviewer claims it, it belongs to the assignee of the step the issue
// sits on, so it is bound to that step and may make the verdict move. A run
// that is not the assignee's, or a step already owned by a direct run, stays
// locked out.

type staleCommentRunCase struct {
	author, reviewer, issueID, commentID string
}

func newStaleCommentRunCase(t *testing.T) staleCommentRunCase {
	t.Helper()
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	reviewer := reviewerAgent(t, "codex", "gpt-5.5")
	c := newFixedAgentReviewCase(t, author, reviewer)
	issueID := c.issue(t, author)
	var commentID string
	dbfx.QueryRow(t, `INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type)
		VALUES ($1, $2, 'agent', $3, 'mention', 'comment') RETURNING id::text`, issueID, testWorkspaceID, author).Scan(&commentID)
	return staleCommentRunCase{author: author, reviewer: reviewer, issueID: issueID, commentID: commentID}
}

// commentRun is the reviewer's queued run from the author's mention, bound to
// the step the issue sat on when it was queued.
func (c staleCommentRunCase) commentRun(t *testing.T, agentID, step string) string {
	t.Helper()
	return dbfx.Task(t, agentID, testutil.Cols{
		"issue_id": c.issueID, "runtime_id": handlerTestRuntimeID(t), "status": "queued",
		"workflow_step": step, "trigger_comment_id": c.commentID,
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
}

func (c staleCommentRunCase) claim(t *testing.T, taskID string) *TaskProjectWorkflowData {
	t.Helper()
	ctx := context.Background()
	// Claiming moves the run from queued to dispatched, after the move.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'dispatched', dispatched_at = now() WHERE id = $1`, taskID)
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	task, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(taskID))
	if err != nil {
		t.Fatal(err)
	}
	got := testHandler.claimProjectWorkflow(ctx, issue, &task, false, false)
	if got == nil {
		t.Fatal("claim carries no workflow")
	}
	return got
}

func TestClaimBindsAssigneeCommentRunToTheCurrentStep(t *testing.T) {
	c := newStaleCommentRunCase(t)
	// The author's move hands the issue to the reviewer; --no-start leaves no handoff run.
	updateIssueForTest(t, c.issueID, map[string]any{"status": statusAgentReview, "suppress_run": true}).Want(http.StatusOK)
	run := c.commentRun(t, c.reviewer, "in_progress") // queued before the move, still bound to the old step
	if status, _, id := issueStatusAndAssignee(t, c.issueID); status != statusAgentReview || id != c.reviewer {
		t.Fatalf("issue = (%s, %s), want agent_review assigned to the reviewer", status, id)
	}

	got := c.claim(t, run)
	if got.stepMoved || strings.Contains(got.Brief, "Do not change") {
		t.Fatalf("the assignee's own comment run must not be locked out:\n%s", got.Brief)
	}
	if step := taskWorkflowStep(t, run); step != statusAgentReview {
		t.Fatalf("run bound to %q, want %q", step, statusAgentReview)
	}
	// The verdict move back to the author is accepted.
	agentUpdateIssue(t, c.issueID, c.reviewer, run, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
}

func TestClaimKeepsStepMovedLockoutWhenTheRunIsNotTheAssignees(t *testing.T) {
	c := newStaleCommentRunCase(t)
	other := reviewerAgent(t, "gemini", "gemini-3")
	updateIssueForTest(t, c.issueID, map[string]any{"status": statusAgentReview, "suppress_run": true}).Want(http.StatusOK)
	run := c.commentRun(t, other, "in_progress")

	got := c.claim(t, run)
	if !got.stepMoved {
		t.Fatalf("a run that is not the assignee's stays locked out:\n%s", got.Brief)
	}
	if step := taskWorkflowStep(t, run); step != "in_progress" {
		t.Fatalf("run rebound to %q", step)
	}
}

func TestClaimKeepsStepMovedLockoutWhenADirectRunOwnsTheStep(t *testing.T) {
	c := newStaleCommentRunCase(t)
	updateIssueForTest(t, c.issueID, map[string]any{"status": statusAgentReview, "suppress_run": true}).Want(http.StatusOK)
	run := c.commentRun(t, c.reviewer, "in_progress")
	dbfx.Task(t, c.reviewer, testutil.Cols{
		"issue_id": c.issueID, "runtime_id": handlerTestRuntimeID(t), "status": "queued", "workflow_step": statusAgentReview,
	})

	got := c.claim(t, run)
	if !got.stepMoved {
		t.Fatalf("a step owned by a direct run keeps the stale comment run locked out:\n%s", got.Brief)
	}
	if step := taskWorkflowStep(t, run); step != "in_progress" {
		t.Fatalf("run rebound to %q", step)
	}
}

// A run that is no comment run, bound to a step the issue has left, stays bound
// (the moved-step explanation of TestClaimExplainsMovedWorkflowStep).
func TestClaimDoesNotRebindDirectRun(t *testing.T) {
	c := newStaleCommentRunCase(t)
	updateIssueForTest(t, c.issueID, map[string]any{"status": statusAgentReview, "suppress_run": true}).Want(http.StatusOK)
	run := dbfx.Task(t, c.reviewer, testutil.Cols{
		"issue_id": c.issueID, "runtime_id": handlerTestRuntimeID(t), "status": "queued", "workflow_step": "in_progress",
	})
	if got := c.claim(t, run); !got.stepMoved {
		t.Fatalf("a direct run stays bound:\n%s", got.Brief)
	}
}

// CHE-12408 fix 3: a named agent_review reviewer that is reachable and
// independent keeps the issue even while it runs at its concurrency limit; the
// handoff queues on it instead of falling back to capability_routing.
func TestFixedAgentReviewHandlerBusyReviewerKeepsTheIssue(t *testing.T) {
	author := reviewerAgent(t, "claude", "claude-sonnet-5-5")
	fixed := reviewerAgent(t, "codex", "gpt-5.5")
	fallback := reviewerAgent(t, "gemini", "gemini-3")
	c := newFixedAgentReviewCase(t, author, fixed, fallback)
	issueID := c.issue(t, author)
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, fixed).Scan(&runtimeID)
	for i := 0; i < 8; i++ {
		busyIssue := dbfx.Issue(t, "chore(x): busy reviewer "+workflowTestSuffix(), testutil.Cols{"status": "todo"})
		dbfx.Task(t, fixed, testutil.Cols{"issue_id": busyIssue, "runtime_id": runtimeID, "status": "running", "started_at": time.Now()})
	}

	updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
	if status, typ, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || typ != "agent" || id != fixed {
		t.Fatalf("issue = (%s, %s, %s), want agent_review kept on the busy reviewer %s", status, typ, id, fixed)
	}
}

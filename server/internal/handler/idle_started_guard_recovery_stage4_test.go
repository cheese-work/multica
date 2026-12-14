package handler

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// stage4Fixture is an agent_review issue whose reviewer run ended. The author
// is a Google-lab agent; the configured reviewer pool lists an Anthropic
// reviewer, an OpenAI reviewer and a Google reviewer (the author's own lab).
type stage4Fixture struct {
	stage2RecoveryFixture
	anthropic string // pool member 1, the assigned reviewer
	openai    string // pool member 2
	google    string // pool member 3, same lab as the author
	leader    string // owner of the blocked step
}

func newStage4Fixture(t *testing.T) stage4Fixture {
	t.Helper()
	seedTestCatalog(t)
	addWorkflowStatuses(t)
	setWatchdogMode(t, "on")
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,after_minutes}', '5') WHERE id = $1`, testWorkspaceID)

	author := reviewerAgent(t, "gemini", "gemini-3")
	f := stage4Fixture{
		anthropic: reviewerAgent(t, "claude", "claude-sonnet-5-5"),
		openai:    reviewerAgent(t, "codex", "gpt-5.5"),
		google:    reviewerAgent(t, "gemini", "gemini-3"),
		leader:    reviewerAgent(t, "codex", "gpt-5.5"),
	}
	table := mustJSON(t, map[string]any{"default": map[string]any{
		"author": author, "reviewers": []string{f.anthropic, f.openai, f.google},
	}})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))

	wf := createTestWorkflowSteps(t, "S4-Rec-"+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "reviewer"}},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": f.leader}},
		{"status_key": "done"},
	})
	projectID := createWorkflowTestProject(t, "Stage 4 Project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID})
	issueID := dbfx.Issue(t, "fix(watchdog): stage4 issue", testutil.Cols{
		"status":        "agent_review",
		"project_id":    projectID,
		"assignee_type": "agent",
		"assignee_id":   f.anthropic,
		"created_at":    time.Now().Add(-30 * time.Minute),
	})
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_handoff_dispatch WHERE issue_id = $1`, issueID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue_step_watchdog_action WHERE issue_id = $1`, issueID)
	})
	f.stage2RecoveryFixture = stage2RecoveryFixture{issueID: issueID, projectID: projectID, authorID: author, reviewer: f.anthropic}
	f.authorRun(t, author)
	return f
}

// authorRun records a finished author run of agent on the issue.
func (f stage4Fixture) authorRun(t *testing.T, agent string) {
	t.Helper()
	var runtimeID, model string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agent).Scan(&runtimeID, &model)
	taskID := dbfx.Task(t, agent, testutil.Cols{"issue_id": f.issueID, "runtime_id": runtimeID, "status": "completed", "applied_model": model})
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '25 minutes', completed_at = now() - interval '25 minutes' WHERE id = $1`, taskID)
}

// reviewerRun records a finished reviewer run (role row included, so it is not
// authorship) with the given terminal status and error text.
func (f stage4Fixture) reviewerRun(t *testing.T, agent, status, errText string) {
	t.Helper()
	var runtimeID, model string
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(model, '') FROM agent WHERE id = $1`, agent).Scan(&runtimeID, &model)
	cols := testutil.Cols{"issue_id": f.issueID, "runtime_id": runtimeID, "status": status, "applied_model": model, "started_at": time.Now().Add(-20 * time.Minute)}
	if errText != "" {
		cols["error"] = errText
	}
	taskID := dbfx.Task(t, agent, cols)
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '20 minutes', completed_at = now() - interval '15 minutes' WHERE id = $1`, taskID)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
		VALUES ($1, $2, 'agent', $3::text::uuid, 'workflow_role', jsonb_build_object('task_id', $4::text, 'agent_id', $3::text, 'role', 'reviewer', 'status', 'agent_review'))`,
		testWorkspaceID, f.issueID, agent, taskID)
}

func (f stage4Fixture) recoverNow(t *testing.T) error {
	t.Helper()
	// Age the issue signals but keep task order: author runs first, then the reviewer run.
	dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '30 minutes' WHERE id = $1`, f.issueID)
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '15 minutes' WHERE issue_id = $1`, f.issueID)
	dbfx.Exec(t, `UPDATE activity_log SET created_at = now() - interval '15 minutes' WHERE issue_id = $1 AND action <> 'workflow_role'`, f.issueID)
	issue := f.reload(t)
	return testHandler.recoverIdleFinding(context.Background(), correctedStepWatchdogFinding{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Status: issue.Status,
		IdleSince: time.Now().Add(-15 * time.Minute), CanMutate: true,
	})
}

func (f stage4Fixture) assignee(t *testing.T) string {
	t.Helper()
	issue := f.reload(t)
	return util.UUIDToString(issue.AssigneeID)
}

func (f stage4Fixture) tasksFor(t *testing.T, agent string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status IN ('queued','dispatched','running')`, f.issueID, agent)
}

func (f stage4Fixture) allTasks(t *testing.T) int { return taskCount(t, f.issueID) }

// nonLeaderTasks counts tasks of everyone but the blocked-step Leader, whom a
// permitted hold starts once by design (CHE-12102).
func (f stage4Fixture) nonLeaderTasks(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id <> $2`, f.issueID, f.leader)
}

func (f stage4Fixture) pr(t *testing.T, state, head, rollup string) string {
	t.Helper()
	return f.addPR(t, state, head, rollup, int(time.Now().UnixNano()%900000)+100000)
}

func (f stage4Fixture) wantHold(t *testing.T, reasonPrefix string) {
	t.Helper()
	rows := f.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1", len(rows))
	}
	det := decodeRecoveryDetails(t, rows[0].Details)
	if rows[0].Outcome != recoveryOutcomeHeld || !strings.HasPrefix(det.Reason, reasonPrefix) {
		t.Fatalf("recover row outcome=%q reason=%q, want held with reason prefix %q", rows[0].Outcome, det.Reason, reasonPrefix)
	}
	if det.Owner == nil || det.Owner.ID == "" {
		t.Fatalf("hold carries no named owner: %+v", det)
	}
}

// V2: fresh FAILURE/ERROR on an open or draft PR returns the issue to its
// recorded author once, naming the PR and head; a second tick does nothing.
func TestStage4_FreshRedChecksReturnToAuthorOncePerHead(t *testing.T) {
	for _, tc := range []struct{ name, state, rollup string }{
		{"open failure", "open", "FAILURE"},
		{"draft error", "draft", "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage4Fixture(t)
			head := "red" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
			f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
			f.pr(t, tc.state, head, tc.rollup)

			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			issue := f.reload(t)
			if issue.Status != "in_progress" || f.assignee(t) != f.authorID {
				t.Fatalf("status=%q assignee=%s, want in_progress returned to author %s", issue.Status, f.assignee(t), f.authorID)
			}
			if n := f.tasksFor(t, f.authorID); n != 1 {
				t.Fatalf("author tasks = %d, want 1", n)
			}
			rows := f.recoverRows(t)
			if len(rows) != 1 {
				t.Fatalf("recover rows = %d, want 1", len(rows))
			}
			if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE '%'||$2||'%'`, f.issueID, head); got != 1 {
				t.Fatalf("explanations naming the failing head = %d, want 1", got)
			}

			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			if n := f.allTasks(t); n != 3 { // author run + reviewer run + the one return
				t.Fatalf("tasks after second tick = %d, want 3 (no second return)", n)
			}
		})
	}
}

// V2: a red PR beats a pending sibling; pending alone is a protected wait.
func TestStage4_PendingProtectedAndRedPriority(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "pend0001", "PENDING")
	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	if issue := f.reload(t); issue.Status != "agent_review" || f.assignee(t) != f.anthropic || len(f.recoverRows(t)) != 0 {
		t.Fatalf("pending checks: status=%q assignee=%s rows=%d, want untouched", issue.Status, f.assignee(t), len(f.recoverRows(t)))
	}
	f.pr(t, "open", "redhead2", "FAILURE")
	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	if issue := f.reload(t); issue.Status != "in_progress" || f.assignee(t) != f.authorID {
		t.Fatalf("red beside pending: status=%q assignee=%s, want returned to author", issue.Status, f.assignee(t))
	}
}

// V2/V8: stale, newer-head or null snapshots never reuse permission; they hold
// with a named reason and start no run.
func TestStage4_StaleNewerNullSnapshotsHoldWithoutPermission(t *testing.T) {
	for _, tc := range []struct{ name, mutate string }{
		{"stale snapshot", `UPDATE github_pull_request SET snapshot_fetched_at = now() - interval '2 hours', pr_updated_at = now() - interval '3 hours' WHERE id = $1`},
		{"newer head", `UPDATE github_pull_request SET head_sha = 'newerhead' WHERE id = $1`},
		{"null fetched", `UPDATE github_pull_request SET snapshot_fetched_at = NULL WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage4Fixture(t)
			f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
			pr := f.pr(t, "open", "oldhead01", "FAILURE")
			dbfx.Exec(t, tc.mutate, pr)
			before := f.nonLeaderTasks(t)

			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			if got := f.assignee(t); got == f.authorID {
				t.Fatalf("stale proof returned the issue to the author")
			}
			f.wantHold(t, recoveryReasonProofUnavailable)
			if n := f.nonLeaderTasks(t); n != before {
				t.Fatalf("recovery tasks = %d, want %d (taskless hold)", n, before)
			}
		})
	}
}

// V4: no recorded author is a named hold, not a takeover by anyone else.
func TestStage4_MissingAuthorHoldsWithoutTakeover(t *testing.T) {
	f := newStage4Fixture(t)
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, f.issueID, f.authorID)
	dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'capability_routing' WHERE id = $1`, testWorkspaceID)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "redhead3", "FAILURE")
	before := f.nonLeaderTasks(t)
	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	f.wantHold(t, recoveryReasonMissingAuthor)
	if n := f.nonLeaderTasks(t); n != before {
		t.Fatalf("tasks = %d, want %d", n, before)
	}
}

// V3: a failed (exit 143) or unhealthy assigned reviewer is replaced by a
// healthy configured reviewer outside the author's lab; never the author lab.
func TestStage4_FailedOrUnhealthyReviewerReplacedByIndependentLab(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f stage4Fixture)
	}{
		{"exit 143", func(t *testing.T, f stage4Fixture) { f.reviewerRun(t, f.anthropic, "failed", "exit status 143") }},
		{"paused", func(t *testing.T, f stage4Fixture) {
			dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.anthropic)
		}},
		{"archived", func(t *testing.T, f stage4Fixture) {
			dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, f.anthropic)
		}},
		{"unreachable runtime", func(t *testing.T, f stage4Fixture) {
			dbfx.Exec(t, `UPDATE agent_runtime SET status = 'offline' WHERE id = (SELECT runtime_id FROM agent WHERE id = $1)`, f.anthropic)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage4Fixture(t)
			f.pr(t, "open", "green001", "SUCCESS")
			tc.setup(t, f)
			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			issue := f.reload(t)
			if issue.Status != "agent_review" || f.assignee(t) != f.openai {
				t.Fatalf("status=%q assignee=%s, want agent_review reassigned to OpenAI reviewer %s (not Anthropic %s, not author-lab %s)",
					issue.Status, f.assignee(t), f.openai, f.anthropic, f.google)
			}
			if n := f.tasksFor(t, f.openai); n != 1 {
				t.Fatalf("replacement reviewer tasks = %d, want 1", n)
			}
			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			if n := f.tasksFor(t, f.openai); n != 1 || len(f.recoverRows(t)) != 1 {
				t.Fatalf("second tick: tasks=%d rows=%d, want 1/1", n, len(f.recoverRows(t)))
			}
		})
	}
}

// V3: contributors A+B leave only C; the author lab and an unknown lab are
// forbidden even when they are first in the pool.
func TestStage4_ContributorUnionAndUnknownLabForbidden(t *testing.T) {
	f := newStage4Fixture(t)
	f.authorRun(t, f.openai) // OpenAI lab also contributed
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "union001", "SUCCESS")
	unknown := reviewerAgent(t, "mystery-cli", "mystery-model-9")
	table := mustJSON(t, map[string]any{"default": map[string]any{
		"author": f.authorID, "reviewers": []string{unknown, f.openai, f.google, f.anthropic},
	}})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))

	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	// Authors: Google (author) and OpenAI. Only Anthropic remains, and it is the
	// reviewer that just failed: it is the single independent lab.
	if got := f.assignee(t); got != f.anthropic {
		t.Fatalf("assignee = %s, want the only independent lab (Anthropic %s); unknown=%s openai=%s google=%s", got, f.anthropic, unknown, f.openai, f.google)
	}
}

// V4: no independent healthy reviewer blocks with the exact diversity prefix,
// a named owner, and no task.
func TestStage4_ExhaustionBlocksWithDiversityReason(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "exh00001", "SUCCESS")
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id IN ($1, $2)`, f.anthropic, f.openai)
	before := f.nonLeaderTasks(t)

	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	f.wantHold(t, reviewGateDiversityNotSatisfiable)
	if n := f.nonLeaderTasks(t); n != before {
		t.Fatalf("tasks = %d, want %d (no task on exhaustion)", n, before)
	}
	if issue := f.reload(t); issue.Status != "blocked" {
		t.Fatalf("status = %q, want blocked", issue.Status)
	}
}

// A healthy reviewer that exited cleanly without a verdict keeps today's
// redispatch to the same reviewer (no reroute, no author return).
func TestStage4_HealthyReviewerExitZeroKeepsRedispatch(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "completed", "")
	f.pr(t, "open", "ok000001", "SUCCESS")
	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	if issue := f.reload(t); issue.Status != "agent_review" || f.assignee(t) != f.anthropic {
		t.Fatalf("status=%q assignee=%s, want unchanged agent_review/anthropic", issue.Status, f.assignee(t))
	}
	if n := f.tasksFor(t, f.anthropic); n != 1 {
		t.Fatalf("redispatch tasks = %d, want 1", n)
	}
}

// V3: with two contributor labs (Google author, OpenAI author) the paused
// reviewer is replaced only by the third lab.
func TestStage4_TwoContributorLabsAllowOnlyTheThird(t *testing.T) {
	f := newStage4Fixture(t)
	f.authorRun(t, f.openai)
	f.pr(t, "open", "twolab001", "SUCCESS")
	table := mustJSON(t, map[string]any{"default": map[string]any{
		"author": f.authorID, "reviewers": []string{f.google, f.openai, f.anthropic},
	}})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))
	// The assigned reviewer is the OpenAI-lab one and is paused.
	dbfx.Exec(t, `UPDATE issue SET assignee_id = $1 WHERE id = $2`, f.openai, f.issueID)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.openai)

	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	if got := f.assignee(t); got != f.anthropic {
		t.Fatalf("assignee = %s, want only the third lab (Anthropic %s)", got, f.anthropic)
	}
}

// V3/V4: an unknown-lab reviewer is never a fallback.
func TestStage4_UnknownLabOnlyPoolBlocksWithDiversityReason(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "unk00001", "SUCCESS")
	unknown := reviewerAgent(t, "mystery-cli", "mystery-model-9")
	table := mustJSON(t, map[string]any{"default": map[string]any{
		"author": f.authorID, "reviewers": []string{unknown},
	}})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))
	before := f.nonLeaderTasks(t)

	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	f.wantHold(t, reviewGateDiversityNotSatisfiable)
	if n := f.nonLeaderTasks(t); n != before || f.tasksFor(t, unknown) != 0 {
		t.Fatalf("recovery tasks = %d (unknown-lab tasks %d), want none", n-before, f.tasksFor(t, unknown))
	}
}

// V7: concurrent ticks on the same red-check orphan produce one claim and one
// author run.
func TestStage4_ConcurrentTicksOneAuthorReturn(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "race0001", "FAILURE")
	f.ageSignals(t, 15*time.Minute)
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '20 minutes', completed_at = now() - interval '15 minutes' WHERE issue_id = $1`, f.issueID)

	issue := f.reload(t)
	finding := correctedStepWatchdogFinding{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Status: issue.Status,
		IdleSince: time.Now().Add(-15 * time.Minute), CanMutate: true,
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = testHandler.recoverIdleFinding(context.Background(), finding)
		}()
	}
	wg.Wait()

	if n := f.tasksFor(t, f.authorID); n != 1 {
		t.Fatalf("author tasks = %d, want exactly 1", n)
	}
	if rows := f.recoverRows(t); len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1", len(rows))
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM issue_handoff_dispatch WHERE issue_id = $1`, f.issueID); n != 1 {
		t.Fatalf("intents = %d, want 1", n)
	}
}

// V3/V7: the chosen reviewer going unhealthy between selection and admission
// never leaves a status-only orphan: the move is refused and the orphan holds.
func TestStage4_ReviewerLostBetweenSelectionAndAdmissionHolds(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	f.pr(t, "open", "adm00001", "SUCCESS")
	recoveryBeforeMoveHook = func() {
		dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, f.openai)
	}
	t.Cleanup(func() { recoveryBeforeMoveHook = func() {} })
	before := f.nonLeaderTasks(t)

	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	if n := f.tasksFor(t, f.openai); n != 0 {
		t.Fatalf("archived reviewer got %d tasks", n)
	}
	if rows := f.recoverRows(t); len(rows) != 1 || rows[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("recover rows = %+v, want one held row", rows)
	}
	if n := f.nonLeaderTasks(t); n != before {
		t.Fatalf("recovery tasks = %d, want none", n-before)
	}
}

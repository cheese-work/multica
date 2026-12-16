package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/reviewindependence"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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
func (f stage4Fixture) reviewerRun(t *testing.T, agent, status, errText string) string {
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
	return taskID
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

// wantClaimTo asserts one recover claim whose new target is agent.
func (f stage4Fixture) wantClaimTo(t *testing.T, agent string) {
	t.Helper()
	rows := f.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1", len(rows))
	}
	det := decodeRecoveryDetails(t, rows[0].Details)
	if det.NewTarget == nil || det.NewTarget.ID != agent || rows[0].Outcome == recoveryOutcomeHeld {
		t.Fatalf("claim outcome=%q new target=%+v, want a dispatched claim to %s", rows[0].Outcome, det.NewTarget, agent)
	}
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
	// capability_routing still configures an author: it is not evidence that the
	// issue ever had one, so returning work to it would be a takeover.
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
	f.wantClaimTo(t, f.anthropic)
	if n := f.tasksFor(t, f.anthropic); n != 1 {
		t.Fatalf("selected reviewer tasks = %d, want 1", n)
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
	f.wantClaimTo(t, f.anthropic)
	if n := f.tasksFor(t, f.anthropic); n != 1 {
		t.Fatalf("selected reviewer tasks = %d, want 1", n)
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
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- testHandler.recoverIdleFinding(context.Background(), finding)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent tick failed: %v", err)
		}
	}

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

func oneShot(fn func()) func() {
	var once sync.Once
	return func() { once.Do(fn) }
}

// P1 stale permission: the PR facts change between classification and the
// locked claim. The prepared author route is rejected under the lock and the
// issue is classified again outside it.
func TestStage4_PRFactsChangeBeforeClaimReclassifies(t *testing.T) {
	for _, tc := range []struct{ name, mutate string }{
		{"red A then green B head", `UPDATE github_pull_request SET head_sha = 'greenB001', snapshot_head_sha = 'greenB001', checks_rollup_state = 'SUCCESS' WHERE id = $1`},
		{"same head rollup flips green", `UPDATE github_pull_request SET checks_rollup_state = 'SUCCESS' WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage4Fixture(t)
			f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
			pr := f.pr(t, "open", "redA0001", "FAILURE")
			recoveryBeforeMoveHook = oneShot(func() { dbfx.Exec(t, tc.mutate, pr) })
			t.Cleanup(func() { recoveryBeforeMoveHook = func() {} })

			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			if got := f.assignee(t); got == f.authorID {
				t.Fatalf("a red route prepared on the old PR facts was committed")
			}
			if n := f.tasksFor(t, f.authorID); n != 0 {
				t.Fatalf("author tasks = %d, want 0", n)
			}
			f.wantClaimTo(t, f.openai)
			if got := f.assignee(t); got != f.openai {
				t.Fatalf("assignee = %s, want the reclassified reviewer replacement %s", got, f.openai)
			}
			if n := f.tasksFor(t, f.openai); n != 1 {
				t.Fatalf("replacement reviewer tasks = %d, want 1", n)
			}
		})
	}
}

// P1 completion: a reviewer run that ends cleanly on a red PR is routed by the
// same planner instead of redispatching the reviewer and spending the claim.
func TestStage4_CompletionRoutesRedAndLeavesUnknownToTheSweep(t *testing.T) {
	complete := func(t *testing.T, f stage4Fixture) {
		taskID := f.reviewerRun(t, f.anthropic, "completed", "")
		task, err := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(taskID))
		if err != nil {
			t.Fatal(err)
		}
		dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '30 minutes' WHERE id = $1`, f.issueID)
		testHandler.maybeRecoverOnCompletion(context.Background(), &task)
	}

	t.Run("red returns to the author", func(t *testing.T) {
		f := newStage4Fixture(t)
		f.pr(t, "open", "cmpred01", "FAILURE")
		complete(t, f)
		if issue := f.reload(t); issue.Status != "in_progress" || f.assignee(t) != f.authorID {
			t.Fatalf("status=%q assignee=%s, want returned to the author", issue.Status, f.assignee(t))
		}
		if n := f.tasksFor(t, f.anthropic); n != 0 {
			t.Fatalf("reviewer was redispatched %d times on a red PR", n)
		}
		f.wantClaimTo(t, f.authorID)
	})

	t.Run("unknown proof waits for the sweep, which holds", func(t *testing.T) {
		f := newStage4Fixture(t)
		pr := f.pr(t, "open", "cmpunk01", "FAILURE")
		dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = NULL WHERE id = $1`, pr)
		var hookCalls atomic.Int32
		testHandler.recoveryPRRefreshHook = func(context.Context, db.ListEdgePullRequestsRow) error { hookCalls.Add(1); return nil }
		t.Cleanup(func() { testHandler.recoveryPRRefreshHook = nil })

		complete(t, f)
		if rows := f.recoverRows(t); len(rows) != 0 || hookCalls.Load() != 0 {
			t.Fatalf("completion with unknown proof: rows=%d refreshes=%d, want untouched and no refresh in the request", len(rows), hookCalls.Load())
		}
		if err := f.recoverNow(t); err != nil {
			t.Fatal(err)
		}
		f.wantHold(t, recoveryReasonProofUnavailable)
		if hookCalls.Load() != 1 {
			t.Fatalf("refreshes = %d, want exactly 1", hookCalls.Load())
		}
	})
}

// P1 CI waits and proof states, through the real candidate query and classifier.
func TestStage4_ProofStatesAndCandidateQuery(t *testing.T) {
	candidates := func(t *testing.T, f stage4Fixture) int {
		issue := f.reload(t)
		rows, err := testHandler.Queries.ListCorrectedIdleStartedGuardIssues(context.Background(), db.ListCorrectedIdleStartedGuardIssuesParams{
			WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Statuses: idleGuardDefaultStatuses, AfterSeconds: 300,
			Episode: pgtype.Bool{Bool: true, Valid: true}, StopPrefix: cheeseStopPrefix + "%",
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	idle := func(t *testing.T, f stage4Fixture) {
		f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
		dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '30 minutes' WHERE id = $1`, f.issueID)
	}

	t.Run("stale PENDING is a candidate in agent_review and holds", func(t *testing.T) {
		f := newStage4Fixture(t)
		idle(t, f)
		pr := f.pr(t, "open", "stalepen1", "PENDING")
		dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = now() - interval '2 hours', pr_updated_at = now() - interval '3 hours' WHERE id = $1`, pr)
		if candidates(t, f) != 1 {
			t.Fatalf("a stale PENDING snapshot must not hide an agent_review issue from the candidate query")
		}
		if err := f.recoverNow(t); err != nil {
			t.Fatal(err)
		}
		f.wantHold(t, recoveryReasonProofUnavailable)
	})

	t.Run("fresh PENDING and EXPECTED stay protected", func(t *testing.T) {
		for _, state := range []string{"PENDING", "EXPECTED"} {
			f := newStage4Fixture(t)
			idle(t, f)
			f.pr(t, "open", "fresh"+strings.ToLower(state), state)
			if candidates(t, f) != 0 {
				t.Fatalf("fresh %s must protect the issue", state)
			}
			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			if rows := f.recoverRows(t); len(rows) != 0 || f.assignee(t) != f.anthropic {
				t.Fatalf("%s: rows=%d assignee=%s, want untouched", state, len(rows), f.assignee(t))
			}
		}
	})

	t.Run("unrecognized state is unknown, never green", func(t *testing.T) {
		f := newStage4Fixture(t)
		idle(t, f)
		f.pr(t, "open", "weird001", "MYSTERY")
		if err := f.recoverNow(t); err != nil {
			t.Fatal(err)
		}
		f.wantHold(t, recoveryReasonProofUnavailable)
	})

	t.Run("red beside PENDING opens agent_review only", func(t *testing.T) {
		f := newStage4Fixture(t)
		idle(t, f)
		f.pr(t, "open", "pendsib01", "PENDING")
		f.pr(t, "open", "redsib001", "FAILURE")
		if candidates(t, f) != 1 {
			t.Fatalf("fresh red beside PENDING must be a candidate in agent_review")
		}
		dbfx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, f.issueID)
		if candidates(t, f) != 0 {
			t.Fatalf("the red exception must not reach other statuses")
		}
	})
}

// P1 eligibility: the shared role-scope and readiness predicates apply to every
// recovery pick, including the routing entry's first choice and a provider hold.
func TestStage4_OutOfScopeAndHeldReviewersAreNeverPicked(t *testing.T) {
	pool := func(t *testing.T, f stage4Fixture, reviewers ...string) {
		table := mustJSON(t, map[string]any{"default": map[string]any{"author": f.authorID, "reviewers": reviewers}})
		dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('capability_routing', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(table))
	}
	t.Run("out-of-scope first choice", func(t *testing.T) {
		f := newStage4Fixture(t)
		dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.anthropic)
		pool(t, f, f.openai, f.anthropic)
		scope := mustJSON(t, map[string]any{"agents": map[string]any{f.openai: []string{"plan", "plan_review"}}})
		dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('agent_role_scope', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(scope))
		f.pr(t, "open", "scope001", "SUCCESS")
		if err := f.recoverNow(t); err != nil {
			t.Fatal(err)
		}
		if n := f.tasksFor(t, f.openai); n != 0 || f.assignee(t) == f.openai {
			t.Fatalf("out-of-scope reviewer was picked (tasks=%d)", n)
		}
		f.wantHold(t, reviewGateDiversityNotSatisfiable)
	})
	t.Run("scope changes after selection", func(t *testing.T) {
		f := newStage4Fixture(t)
		dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.anthropic)
		f.pr(t, "open", "scope002", "SUCCESS")
		recoveryBeforeMoveHook = oneShot(func() {
			scope := mustJSON(t, map[string]any{"agents": map[string]any{f.openai: []string{"plan"}}})
			dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('agent_role_scope', $2::jsonb) WHERE id = $1`, testWorkspaceID, string(scope))
		})
		t.Cleanup(func() { recoveryBeforeMoveHook = func() {} })
		if err := f.recoverNow(t); err != nil {
			t.Fatal(err)
		}
		if n := f.tasksFor(t, f.openai); n != 0 {
			t.Fatalf("a reviewer scoped out before admission got %d tasks", n)
		}
		f.wantHold(t, recoveryReasonReviewerOutOfScope)
	})
	t.Run("provider-held reviewer", func(t *testing.T) {
		f := newStage4Fixture(t)
		dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.anthropic)
		pool(t, f, f.openai, f.anthropic)
		dbfx.Exec(t, `UPDATE workspace SET settings = settings || '{"provider_holds":[{"provider":"openai","text":"held"}]}'::jsonb WHERE id = $1`, testWorkspaceID)
		f.pr(t, "open", "hold0001", "SUCCESS")
		if err := f.recoverNow(t); err != nil {
			t.Fatal(err)
		}
		if n := f.tasksFor(t, f.openai); n != 0 || f.assignee(t) == f.openai {
			t.Fatalf("provider-held reviewer was picked (tasks=%d)", n)
		}
		f.wantHold(t, reviewGateDiversityNotSatisfiable)
	})
}

// Refresh budget: concurrent ticks share one bounded refresh per occurrence and
// head vector, and every tick settles to the same single hold.
func TestStage4_ConcurrentTicksShareOneBoundedRefresh(t *testing.T) {
	f := newStage4Fixture(t)
	f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
	pr := f.pr(t, "open", "budget01", "FAILURE")
	dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_fetched_at = NULL WHERE id = $1`, pr)
	var calls atomic.Int32
	testHandler.recoveryPRRefreshHook = func(context.Context, db.ListEdgePullRequestsRow) error {
		calls.Add(1)
		time.Sleep(150 * time.Millisecond)
		return nil
	}
	t.Cleanup(func() { testHandler.recoveryPRRefreshHook = nil })
	dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '30 minutes' WHERE id = $1`, f.issueID)
	issue := f.reload(t)
	finding := correctedStepWatchdogFinding{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Status: issue.Status, IdleSince: time.Now().Add(-15 * time.Minute), CanMutate: true}

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- testHandler.recoverIdleFinding(context.Background(), finding)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent tick failed: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want exactly 1 for one occurrence and head vector", calls.Load())
	}
	f.wantHold(t, recoveryReasonProofUnavailable)
}

// Round 2 P1 freshness: only the timestamps change. The head and rollup still
// match, but the snapshot is no longer usable, so the prepared author route is
// rejected under the lock and the issue holds on unknown proof.
func TestStage4_SnapshotFreshnessChangeBeforeClaimInvalidatesAuthorRoute(t *testing.T) {
	for _, tc := range []struct{ name, mutate string }{
		{"PR updated after the snapshot", `UPDATE github_pull_request SET pr_updated_at = now() + interval '1 second' WHERE id = $1`},
		{"snapshot ages out", `UPDATE github_pull_request SET snapshot_fetched_at = now() - interval '31 minutes', pr_updated_at = now() - interval '40 minutes' WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStage4Fixture(t)
			f.reviewerRun(t, f.anthropic, "failed", "exit status 143")
			pr := f.pr(t, "open", "fresh001", "FAILURE")
			recoveryBeforeMoveHook = oneShot(func() { dbfx.Exec(t, tc.mutate, pr) })
			t.Cleanup(func() { recoveryBeforeMoveHook = func() {} })

			if err := f.recoverNow(t); err != nil {
				t.Fatal(err)
			}
			if got := f.assignee(t); got == f.authorID {
				t.Fatalf("a red route prepared on a snapshot that is no longer fresh was committed")
			}
			if n := f.tasksFor(t, f.authorID); n != 0 {
				t.Fatalf("stale author dispatches = %d, want 0", n)
			}
			f.wantHold(t, recoveryReasonProofUnavailable)
		})
	}
}

// Round 2 P1 eligibility: a real open provider_breaker (no manual provider hold)
// on the assigned reviewer's provider yields exactly one independent
// replacement task and none for the blocked reviewer.
func TestStage4_OpenProviderBreakerReplacesAssignedReviewer(t *testing.T) {
	f := newStage4Fixture(t)
	f.pr(t, "open", "brk00001", "SUCCESS")
	var model string
	dbfx.QueryRow(t, `SELECT model FROM agent WHERE id = $1`, f.anthropic).Scan(&model)
	provider, ok := service.ResolveBreakerProvider(model)
	if !ok {
		t.Fatalf("model %q has no breaker provider", model)
	}
	dbfx.Exec(t, `INSERT INTO provider_breaker (workspace_id, provider, state, opened_at, next_probe_at) VALUES ($1, $2, 'open', now(), now() + interval '10 minutes')`, testWorkspaceID, provider)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = $2`, testWorkspaceID, provider)
	})

	if err := f.recoverNow(t); err != nil {
		t.Fatal(err)
	}
	if got := f.assignee(t); got != f.openai {
		t.Fatalf("assignee = %s, want the independent replacement %s", got, f.openai)
	}
	if n := f.tasksFor(t, f.openai); n != 1 {
		t.Fatalf("replacement tasks = %d, want 1", n)
	}
	if n := f.tasksFor(t, f.anthropic); n != 0 {
		t.Fatalf("breaker-held reviewer got %d tasks", n)
	}
	f.wantClaimTo(t, f.openai)
}

// Round 2 P2 refresh budget across servers: two independent workers (the
// in-process gate is bypassed) run the refresh once per occurrence and head
// vector, and a later worker sees the durable marker.
func TestStage4_RefreshBudgetIsSharedAcrossServers(t *testing.T) {
	f := newStage4Fixture(t)
	issue := f.reload(t)
	key := util.UUIDToString(issue.ID) + "|created:" + f.issueID + "|pr@head"
	var calls atomic.Int32
	refresh := func() { calls.Add(1); time.Sleep(100 * time.Millisecond) }

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			testHandler.refreshAcrossServers(context.Background(), issue, key, refresh)
		}()
	}
	wg.Wait()
	testHandler.refreshAcrossServers(context.Background(), issue, key, refresh)
	if calls.Load() != 1 {
		t.Fatalf("refresh calls across workers = %d, want 1", calls.Load())
	}
	other := key + "2"
	testHandler.refreshAcrossServers(context.Background(), issue, other, refresh)
	if calls.Load() != 2 {
		t.Fatalf("a new head vector must get its own refresh, calls = %d", calls.Load())
	}
}

// Round 2 P2 default path: with the policy absent, off or shadow, completion
// reads no contributor commits and refreshes nothing even for an unhealthy
// reviewer; mode on is the control that proves the read would otherwise happen.
func TestStage4_CompletionDoesNoExternalReadsUnlessModeOn(t *testing.T) {
	for _, mode := range []string{"absent", "off", "shadow", "on"} {
		t.Run(mode, func(t *testing.T) {
			f := newStage4Fixture(t)
			for k, v := range thirdLabReviewIndependenceSetting {
				dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object($2::text, $3::jsonb) WHERE id = $1`, testWorkspaceID, k, string(mustJSON(t, v)))
			}
			switch mode {
			case "absent":
				dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'step_watchdog' WHERE id = $1`, testWorkspaceID)
			default:
				dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,mode}', to_jsonb($2::text)) WHERE id = $1`, testWorkspaceID, mode)
			}
			f.pr(t, "open", "mode0001", "SUCCESS")
			dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.anthropic)
			taskID := f.reviewerRun(t, f.anthropic, "completed", "")
			task, err := testHandler.Queries.GetAgentTask(context.Background(), parseUUID(taskID))
			if err != nil {
				t.Fatal(err)
			}
			dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '30 minutes' WHERE id = $1`, f.issueID)
			var reads, refreshes atomic.Int32
			testHandler.readPRCommits = func(context.Context, int64, string, string, int32) ([]reviewindependence.PRCommit, error) {
				reads.Add(1)
				return nil, errors.New("not needed")
			}
			testHandler.recoveryPRRefreshHook = func(context.Context, db.ListEdgePullRequestsRow) error { refreshes.Add(1); return nil }
			t.Cleanup(func() { testHandler.readPRCommits = nil; testHandler.recoveryPRRefreshHook = nil })

			testHandler.maybeRecoverOnCompletion(context.Background(), &task)

			if mode == "on" {
				if reads.Load() == 0 {
					t.Fatalf("control: mode on must read the contributor commits")
				}
				return
			}
			if reads.Load() != 0 || refreshes.Load() != 0 {
				t.Fatalf("mode %s made %d commit reads and %d refreshes, want none", mode, reads.Load(), refreshes.Load())
			}
			if rows := f.recoverRows(t); len(rows) != 0 || f.assignee(t) != f.anthropic {
				t.Fatalf("mode %s changed the issue: rows=%d assignee=%s", mode, len(rows), f.assignee(t))
			}
		})
	}
}

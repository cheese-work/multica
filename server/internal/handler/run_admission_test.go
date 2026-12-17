package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// TestWriteRerunIssueError_DuplicatePendingTaskCoalescesWithoutLeakingRawError
// is the C3 acceptance test for the admission-boundary classification:
// writeRerunIssueError must treat service.ErrDuplicatePendingTask as the same
// benign coalesce outcome C1 (issue_trigger.go, CHE-486) and C2 (comment.go,
// CHE-524) already classify at their own admission boundaries — a 409 with a
// stable message, never a raw sentinel/constraint string, and never the
// warn-level treatment reserved for a genuine failure.
//
// This drives the classifier directly with the exact typed error
// TaskService.RerunIssue returns bare (unreconciled) when the zero-arg
// assignee-rerun path exhausts its bounded reclaim loop under sustained
// pending-slot contention (see TestRerunIssue_DuplicatePendingTaskCoalesces
// below for a real-contention probe of that path) — deterministic, no
// flakiness, and it cannot silently skip the assertion in CI.
func TestWriteRerunIssueError_DuplicatePendingTaskCoalescesWithoutLeakingRawError(t *testing.T) {
	w := httptest.NewRecorder()
	writeRerunIssueError(w, "issue-1", service.ErrDuplicatePendingTask)

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusConflict)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode conflict body: %v (body=%s)", err, w.Body.String())
	}
	if body["error"] != "a rerun for this issue and agent is already in progress" {
		t.Errorf("error = %q, want the stable coalesce message", body["error"])
	}
	lower := strings.ToLower(body["error"])
	if strings.Contains(lower, "idx_one_pending_task") || strings.Contains(lower, "constraint") ||
		strings.Contains(lower, service.ErrDuplicatePendingTask.Error()) {
		t.Errorf("duplicate-coalesce response leaked raw sentinel/constraint detail: %q", body["error"])
	}
}

// TestWriteRerunIssueError_GenuineFailureKeepsRawMessage proves the
// classifier does not over-broaden: a real failure (not the typed duplicate
// sentinel) still surfaces as a 400 with its own message, so genuine errors
// stay visible instead of being folded into the coalesce path.
func TestWriteRerunIssueError_GenuineFailureKeepsRawMessage(t *testing.T) {
	w := httptest.NewRecorder()
	writeRerunIssueError(w, "issue-1", context.DeadlineExceeded)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v (body=%s)", err, w.Body.String())
	}
	if body["error"] != context.DeadlineExceeded.Error() {
		t.Errorf("error = %q, want %q", body["error"], context.DeadlineExceeded.Error())
	}
}

// TestRerunIssue_DuplicatePendingTaskCoalesces is a real-contention probe of
// the full handler path (not just the classifier): under sustained
// concurrent writers hammering the same (issue, agent) pending slot, the
// zero-arg assignee-rerun call must end up either winning admission (202) or
// hitting the coalesce classification (409) — never any other status, and
// never a raw constraint leak on the 409 path. Contention timing means this
// run may or may not exhaust RerunIssue's reclaim budget, so it only asserts
// the invariant that holds on EITHER outcome; the deterministic classifier
// coverage above is what CI relies on for the 409 behavior itself.
func TestRerunIssue_DuplicatePendingTaskCoalesces(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createClaimReclaimRuntime(t, ctx, "CHE-525 rerun contention runtime")
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "CHE-525 rerun contention agent")
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, agentID); err != nil {
		t.Fatalf("assign issue: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
	})

	insertCompetingPendingTask := func() {
		testPool.Exec(ctx, `
			INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority)
			VALUES ($1, $2, $3, 'queued', 0)
			ON CONFLICT DO NOTHING
		`, agentID, runtimeID, issueID)
	}
	insertCompetingPendingTask()

	const competingWriters = 12
	stop := make(chan struct{})
	var contending atomic.Bool
	contending.Store(true)
	var wg sync.WaitGroup
	for i := 0; i < competingWriters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if contending.Load() {
					insertCompetingPendingTask()
				}
			}
		}()
	}
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})

	req := newRequest("POST", "/api/issues/"+issueID+"/rerun", map[string]any{"reason": "che-525 forced admission test"})
	req = withURLParam(req, "id", issueID)
	w := httptest.NewRecorder()
	testHandler.RerunIssue(w, req)
	contending.Store(false)

	if w.Code != http.StatusAccepted && w.Code != http.StatusConflict {
		t.Fatalf("RerunIssue under slot contention: expected 202 or 409, got %d: %s", w.Code, w.Body.String())
	}
	if w.Code == http.StatusConflict {
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode conflict body: %v (body=%s)", err, w.Body.String())
		}
		if strings.Contains(strings.ToLower(body["error"]), "idx_one_pending_task") ||
			strings.Contains(strings.ToLower(body["error"]), "constraint") {
			t.Errorf("duplicate-coalesce response leaked raw constraint detail: %q", body["error"])
		}
	}
}

// TestRerunIssueRequest_ReasonIsNotPersisted proves the CLI's optional
// --reason (RerunIssueRequest.Reason) is accepted and does not change
// admission behavior or get written onto the task row — it exists purely for
// the audit log line, not as task state.
func TestRerunIssueRequest_ReasonIsNotPersisted(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	runtimeID := createClaimReclaimRuntime(t, ctx, "CHE-525 reason runtime")
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "CHE-525 reason agent")
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2 WHERE id = $1`, issueID, agentID); err != nil {
		t.Fatalf("assign issue: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
	})

	req := newRequest("POST", "/api/issues/"+issueID+"/rerun", map[string]any{"reason": "authorized force: prior run misclassified"})
	req = withURLParam(req, "id", issueID)
	w := httptest.NewRecorder()
	testHandler.RerunIssue(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("RerunIssue: expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	var row struct {
		Context []byte
	}
	if err := testPool.QueryRow(ctx, `SELECT context FROM agent_task_queue WHERE id = $1`, util.MustParseUUID(resp.ID)).
		Scan(&row.Context); err != nil {
		t.Fatalf("read task context: %v", err)
	}
	if strings.Contains(string(row.Context), "authorized force") {
		t.Errorf("reason text leaked into persisted task context: %s", string(row.Context))
	}
}

// TestChildDoneAgentEnqueueRaceCoalescesWithoutLeaking is the CHE-526
// admission-boundary regression for triggerChildDoneAgent. Before this
// change, its EnqueueTaskForMention branch logged every enqueue failure
// through a bare slog.Warn, unlike every other admission boundary already
// routed through logCommentEnqueueFailure (C1 issue_trigger.go, C2
// comment.go, C3 task_lifecycle.go). HasPendingTaskForIssueAndAgent guards
// the common case, but concurrent dispatch of the SAME wake (two children of
// one batch closing a stage back-to-back) can both pass that check before
// either commits its insert — the loser must coalesce at debug level, not
// surface a raw constraint-name warning.
//
// Mirrors the C1 concurrency pattern (TestEnqueueTaskForIssueConcurrentAssignAdmitsOnce):
// many goroutines call triggerChildDoneAgent for the SAME (parent, trigger
// comment) simultaneously so the check-then-act race is exercised for real
// rather than assumed.
func TestChildDoneAgentEnqueueRaceCoalescesWithoutLeaking(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newChildDoneFixture(t, "in_progress")
	agentID := createHandlerTestAgent(t, "CHE-526 child-done agent race", nil)
	setIssueAssigneeDirect(t, fx.parent.ID, "agent", agentID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, fx.parent.ID)
	})

	ctx := context.Background()
	parent, err := testHandler.Queries.GetIssue(ctx, util.MustParseUUID(fx.parent.ID))
	if err != nil {
		t.Fatalf("load parent: %v", err)
	}
	triggerCommentID := insertDupRaceComment(t, fx.parent.ID, "child-done wake", "1 minute")
	triggerUUID := util.MustParseUUID(triggerCommentID)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const concurrency = 25
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			testHandler.triggerChildDoneAgent(ctx, parent, triggerUUID)
		}()
	}
	wg.Wait()

	if got := countPendingTasksForAgent(t, fx.parent.ID, agentID); got != 1 {
		t.Fatalf("after %d concurrent dispatches: pending tasks = %d, want exactly 1", concurrency, got)
	}
	for _, leak := range []string{"idx_one_pending_task_per_issue_agent", "level=WARN", "level=ERROR"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("benign child-done agent enqueue race leaked %q into logs:\n%s", leak, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "duplicate pending task") {
		t.Fatalf("expected at least one debug-level coalesce log among %d concurrent dispatches, got:\n%s", concurrency, logs.String())
	}
}

// TestChildDoneSquadEnqueueRaceCoalescesWithoutLeaking mirrors
// TestChildDoneAgentEnqueueRaceCoalescesWithoutLeaking for the squad-leader
// path (triggerChildDoneSquad / EnqueueTaskForSquadLeader), which shared the
// same bare slog.Warn defect before this change.
func TestChildDoneSquadEnqueueRaceCoalescesWithoutLeaking(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newChildDoneFixture(t, "in_progress")
	sq := newSquadCommentTriggerFixture(t)
	setIssueAssigneeDirect(t, fx.parent.ID, "squad", sq.SquadID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, fx.parent.ID)
	})

	ctx := context.Background()
	parent, err := testHandler.Queries.GetIssue(ctx, util.MustParseUUID(fx.parent.ID))
	if err != nil {
		t.Fatalf("load parent: %v", err)
	}
	triggerCommentID := insertDupRaceComment(t, fx.parent.ID, "child-done wake", "1 minute")
	triggerUUID := util.MustParseUUID(triggerCommentID)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const concurrency = 25
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			testHandler.triggerChildDoneSquad(ctx, parent, triggerUUID)
		}()
	}
	wg.Wait()

	if got := countPendingTasksForAgent(t, fx.parent.ID, sq.LeaderID); got != 1 {
		t.Fatalf("after %d concurrent dispatches: pending tasks = %d, want exactly 1", concurrency, got)
	}
	for _, leak := range []string{"idx_one_pending_task_per_issue_agent", "level=WARN", "level=ERROR"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("benign child-done squad enqueue race leaked %q into logs:\n%s", leak, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "duplicate pending task") {
		t.Fatalf("expected at least one debug-level coalesce log among %d concurrent dispatches, got:\n%s", concurrency, logs.String())
	}
}

// TestChildDoneAdmissionIdentityDistinctParents proves the child-done wake
// admits exactly the executing agent named by EACH parent's own assignment,
// independent of the duplicate/race handling above — the identity half of
// the admission boundary. Two unrelated parent/child pairs, each with its
// own agent assignee, must not cross-pollinate pending tasks.
func TestChildDoneAdmissionIdentityDistinctParents(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fxA := newChildDoneFixture(t, "in_progress")
	fxB := newChildDoneFixture(t, "in_progress")
	agentA := createHandlerTestAgent(t, "CHE-526 admission identity A", nil)
	agentB := createHandlerTestAgent(t, "CHE-526 admission identity B", nil)
	setIssueAssigneeDirect(t, fxA.parent.ID, "agent", agentA)
	setIssueAssigneeDirect(t, fxB.parent.ID, "agent", agentB)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id IN ($1, $2)`, fxA.parent.ID, fxB.parent.ID)
	})

	updateChildStatus(t, fxA.child.ID, "done")

	if got := countPendingTasksForAgent(t, fxA.parent.ID, agentA); got != 1 {
		t.Fatalf("parent A pending count = %d, want 1", got)
	}
	if got := countPendingTasksForAgent(t, fxB.parent.ID, agentB); got != 0 {
		t.Fatalf("unrelated parent B pending count = %d, want 0 — child-done wake must not cross parents", got)
	}
}

// TestChildDoneRepeatedCompletionOnlyWakesOnce proves a child that is saved
// as "done" more than once (the idempotent no-op transition already covered
// by TestChildDoneNotificationIsIdempotent for the comment side) does not
// accumulate extra pending tasks on the parent either — the wake dispatch
// side of the same guarantee.
func TestChildDoneRepeatedCompletionOnlyWakesOnce(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newChildDoneFixture(t, "in_progress")
	agentID := createHandlerTestAgent(t, "CHE-526 repeated completion", nil)
	setIssueAssigneeDirect(t, fx.parent.ID, "agent", agentID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, fx.parent.ID)
	})

	updateChildStatus(t, fx.child.ID, "done")
	if got := countPendingTasksForAgent(t, fx.parent.ID, agentID); got != 1 {
		t.Fatalf("after first done: pending tasks = %d, want 1", got)
	}

	// Re-saving the already-terminal status is not a transition at all
	// (notifyParentOfChildDone returns before any wake dispatch), so no
	// second task should appear.
	updateChildStatus(t, fx.child.ID, "done")
	if got := countPendingTasksForAgent(t, fx.parent.ID, agentID); got != 1 {
		t.Fatalf("after second (repeated) done: pending tasks = %d, want still 1", got)
	}
}

// TestChildDoneStageGatePreservedAcrossOpenLaterStage checks that closing a
// stage wakes the parent to promote a later stage waiting in backlog.
func TestChildDoneStageGatePreservedAcrossOpenLaterStage(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	fx := newChildDoneFixture(t, "in_progress")
	agentID := createHandlerTestAgent(t, "CHE-526 stage gate", nil)
	setIssueAssigneeDirect(t, fx.parent.ID, "agent", agentID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, fx.parent.ID)
	})

	// fx.child becomes stage 1; stage 2 waits for promotion in backlog.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE issue SET stage = 1 WHERE id = $1`, fx.child.ID,
	); err != nil {
		t.Fatalf("stage child: %v", err)
	}
	var laterStageChildID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO issue (workspace_id, creator_type, creator_id, title, status, priority, number, position, parent_issue_id, stage)
		VALUES ($1, 'member', $2, 'CHE-526 later stage sibling', 'backlog', 'none',
		        (SELECT COALESCE(MAX(number), 0) + 1 FROM issue WHERE workspace_id = $1), 0, $3, 2)
		RETURNING id
	`, testWorkspaceID, testUserID, fx.parent.ID).Scan(&laterStageChildID); err != nil {
		t.Fatalf("create later-stage sibling: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1`, laterStageChildID) })

	updateChildStatus(t, fx.child.ID, "done")

	if got := countSystemCommentsOn(t, fx.parent.ID); got != 1 {
		t.Fatalf("stage 1 closing (only stage) should still fire once, got %d comments", got)
	}
	if got := countPendingTasksForAgent(t, fx.parent.ID, agentID); got != 1 {
		t.Fatalf("stage 1 close should wake the parent once, got %d pending tasks", got)
	}

	// Completing the later-stage sibling closes stage 2 too — a second,
	// legitimate wake, not a leak from the first.
	updateChildStatus(t, laterStageChildID, "done")
	if got := countSystemCommentsOn(t, fx.parent.ID); got != 2 {
		t.Fatalf("stage 2 closing should add a second comment, got %d", got)
	}
}

// CHE-11873: when an in-flight run completes and the issue's status has
// transitioned past a queued or deferred duplicate task's workflow_step, the
// completion transaction must atomically cancel those superseded tasks for the
// same (issue, agent) with failure_reason = "superseded_by_completed_step",
// while preserving:
//   - newer human comments arriving after the transition or completion,
//   - different-agent handoff runs (e.g. agent_review reviewer),
//   - same-step follow-up runs when the issue did not transition.
func TestCompleteTaskCancelsSupersededQueuedAndDeferredRuns_CHE11873(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	t.Run("cancels queued and deferred duplicates on advance to agent_review and preserves reviewer run", func(t *testing.T) {
		authorAgent := reviewerAgent(t, "claude", "claude-sonnet-5-5")
		reviewer := reviewerAgent(t, "codex", "gpt-5.5")
		c := newFixedAgentReviewCase(t, authorAgent, reviewer, reviewer)

		var runtimeID string
		dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, authorAgent).Scan(&runtimeID)
		dbfx.Exec(t, `UPDATE agent SET permission_mode = 'public_to' WHERE id IN ($1, $2)`, authorAgent, reviewer)
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, authorAgent, testWorkspaceID)
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, reviewer, testWorkspaceID)

		issueID := dbfx.Issue(t, "feat(queue): che11873 advance issue "+workflowTestSuffix(), testutil.Cols{
			"project_id": c.projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '2 minutes'"),
		})
		queuedDupID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "queued", "workflow_step": "in_progress",
		})
		deferredDupID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "deferred", "workflow_step": "in_progress",
			"fire_at": testutil.Raw("now() + interval '5 minutes'"),
		})

		var mu sync.Mutex
		listening := true
		cancelledReasons := map[string]string{}
		testHandler.Bus.Subscribe(protocol.EventTaskCancelled, func(e events.Event) {
			mu.Lock()
			defer mu.Unlock()
			if !listening {
				return
			}
			if payload, ok := e.Payload.(map[string]any); ok {
				if reason, ok := payload["failure_reason"].(string); ok {
					cancelledReasons[e.TaskID] = reason
					return
				}
			}
			cancelledReasons[e.TaskID] = ""
		})
		t.Cleanup(func() {
			mu.Lock()
			listening = false
			mu.Unlock()
		})

		// Author transitions the issue to agent_review, triggering reviewer.
		agentUpdateIssue(t, issueID, authorAgent, runningID, map[string]any{"status": "agent_review"}).Want(http.StatusOK)

		var reviewerTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, reviewer).Scan(&reviewerTaskID); err != nil {
			t.Fatalf("expected queued reviewer handoff task: %v", err)
		}

		// Author run completes.
		if w := completeTaskViaHandler(t, runningID, "ready for review"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		// (a) Both queued and deferred duplicates for authorAgent must be cancelled with clear reason.
		for _, dupID := range []string{queuedDupID, deferredDupID} {
			var status, reason, cancelledByType string
			if err := testPool.QueryRow(context.Background(), `
				SELECT status, COALESCE(failure_reason, ''), COALESCE(cancelled_by_type, '')
				FROM agent_task_queue WHERE id = $1
			`, dupID).Scan(&status, &reason, &cancelledByType); err != nil {
				t.Fatalf("query duplicate task %s: %v", dupID, err)
			}
			if status != "cancelled" {
				t.Fatalf("duplicate task %s status = %q, want cancelled", dupID, status)
			}
			if reason != "superseded_by_completed_step" {
				t.Fatalf("duplicate task %s failure_reason = %q, want superseded_by_completed_step", dupID, reason)
			}
			if cancelledByType != "system" {
				t.Fatalf("duplicate task %s cancelled_by_type = %q, want system", dupID, cancelledByType)
			}
			mu.Lock()
			gotEventReason, ok := cancelledReasons[dupID]
			mu.Unlock()
			if !ok || gotEventReason != "superseded_by_completed_step" {
				t.Fatalf("EventTaskCancelled for %s = (%v, %q), want (true, superseded_by_completed_step)", dupID, ok, gotEventReason)
			}
		}

		// (c) Different-agent reviewer handoff task must remain queued.
		if got := taskStatus(t, reviewerTaskID); got != "queued" {
			t.Fatalf("reviewer task %s status = %q, want queued", reviewerTaskID, got)
		}
	})

	t.Run("preserves new human comments arriving after transition and after completion", func(t *testing.T) {
		seedTestCatalog(t)
		runtimeID := dbfx.Runtime(t, "che11873 comment runtime")
		authorAgent := dbfx.Agent(t, "che11873 comment author", runtimeID, testutil.Cols{
			"visibility": "workspace", "permission_mode": "public_to",
			"max_concurrent_tasks": 8,
		})
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, authorAgent, testWorkspaceID)

		projectID := deliveryProject(t, "che11873 comment project", authorAgent)
		issueID := dbfx.Issue(t, "che11873 comment issue", testutil.Cols{
			"project_id": projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '2 minutes'"),
		})
		supersededDupID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "queued", "workflow_step": "in_progress",
		})

		// Author transitions issue to in_review (human review step, no agent handoff).
		agentUpdateIssue(t, issueID, authorAgent, runningID, map[string]any{"status": "in_review"}).Want(http.StatusOK)

		// Human posts a comment mentioning authorAgent AFTER the transition to in_review (while runningID is still finishing).
		mention := "[@author](mention://agent/" + authorAgent + ")"
		postCommentID := postIssueComment(t, issueID, mention+" please also check edge case", "")

		// Author run completes.
		if w := completeTaskViaHandler(t, runningID, "moved to in_review"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		if got := taskStatus(t, supersededDupID); got != "cancelled" {
			t.Fatalf("superseded duplicate %s status = %q, want cancelled", supersededDupID, got)
		}

		var postTransitionTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND trigger_comment_id = $3 AND status = 'queued' AND workflow_step = 'in_review'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, authorAgent, postCommentID).Scan(&postTransitionTaskID); err != nil {
			t.Fatalf("expected queued post-transition comment task: %v", err)
		}
		if got := taskStatus(t, postTransitionTaskID); got != "queued" {
			t.Fatalf("post-transition human comment task %s status = %q, want queued", postTransitionTaskID, got)
		}

		// Clear the post-transition task to simulate it finishing, then post a brand-new human comment AFTER completion.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, postTransitionTaskID)
		afterCommentID := postIssueComment(t, issueID, mention+" new human question after completion", "")

		var afterCompletionTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND trigger_comment_id = $3 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, authorAgent, afterCommentID).Scan(&afterCompletionTaskID); err != nil {
			t.Fatalf("expected queued task for post-completion human comment: %v", err)
		}
		if got := taskStatus(t, afterCompletionTaskID); got != "queued" {
			t.Fatalf("post-completion human comment task %s status = %q, want queued", afterCompletionTaskID, got)
		}
	})

	t.Run("preserves queued follow-up when issue status did not transition", func(t *testing.T) {
		seedTestCatalog(t)
		runtimeID := dbfx.Runtime(t, "che11873 same-step runtime")
		authorAgent := dbfx.Agent(t, "che11873 same-step author", runtimeID, testutil.Cols{
			"visibility": "workspace", "permission_mode": "public_to",
			"max_concurrent_tasks": 8,
		})
		projectID := deliveryProject(t, "che11873 same-step project", authorAgent)
		issueID := dbfx.Issue(t, "che11873 same-step issue", testutil.Cols{
			"project_id": projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '1 minute'"),
		})
		sameStepFollowUpID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"status": "queued", "workflow_step": "in_progress",
			"created_at": time.Now(),
		})

		if w := completeTaskViaHandler(t, runningID, "still in progress"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		if got := taskStatus(t, sameStepFollowUpID); got != "queued" {
			t.Fatalf("same-step follow-up %s status = %q, want queued", sameStepFollowUpID, got)
		}
	})

	t.Run("preserves human comment arriving during run before status transition", func(t *testing.T) {
		seedTestCatalog(t)
		runtimeID := dbfx.Runtime(t, "che11873 pre-transition comment runtime")
		authorAgent := dbfx.Agent(t, "che11873 pre-transition comment author", runtimeID, testutil.Cols{
			"visibility": "workspace", "permission_mode": "public_to",
			"max_concurrent_tasks": 8,
		})
		dbfx.Exec(t, `INSERT INTO agent_invocation_target (agent_id, target_type, target_id) VALUES ($1, 'workspace', $2) ON CONFLICT DO NOTHING`, authorAgent, testWorkspaceID)

		projectID := deliveryProject(t, "che11873 pre-transition comment project", authorAgent)
		issueID := dbfx.Issue(t, "che11873 pre-transition comment issue", testutil.Cols{
			"project_id": projectID, "status": "in_progress",
			"assignee_type": "agent", "assignee_id": authorAgent,
		})
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID) })

		runningID := dbfx.Task(t, authorAgent, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID,
			"originator_user_id": testUserID, "accountable_user_id": testUserID,
			"status": "running", "workflow_step": "in_progress",
			"started_at": testutil.Raw("now() - interval '2 minutes'"),
		})

		// Human posts an @mention comment DURING the in_progress run, BEFORE the transition.
		mention := "[@author](mention://agent/" + authorAgent + ")"
		preTransitionCommentID := postIssueComment(t, issueID, mention+" question before status move", "")

		var preTransitionTaskID string
		if err := testPool.QueryRow(context.Background(), `
			SELECT id::text FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND trigger_comment_id = $3 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1
		`, issueID, authorAgent, preTransitionCommentID).Scan(&preTransitionTaskID); err != nil {
			t.Fatalf("expected queued pre-transition comment task: %v", err)
		}

		// Author transitions issue to in_review, then completes runningID.
		agentUpdateIssue(t, issueID, authorAgent, runningID, map[string]any{"status": "in_review"}).Want(http.StatusOK)
		if w := completeTaskViaHandler(t, runningID, "moved to in_review"); w.Code != http.StatusOK {
			t.Fatalf("CompleteTask: expected 200, got %d: %s", w.Code, w.Body.String())
		}

		if got := taskStatus(t, preTransitionTaskID); got != "queued" {
			t.Fatalf("pre-transition comment task %s status = %q, want queued", preTransitionTaskID, got)
		}
	})
}

// CHE-12367: with step_watchdog.mode=on and no after_minutes, the silent-step
// threshold is 30 minutes (was 24 h). The fixture pins after_minutes to 5, so
// these tests clear it and run on the real default.

func TestStepWatchdogDefaultThresholdIs30Minutes(t *testing.T) {
	if stepWatchdogDefaultMinutes != 30 {
		t.Fatalf("stepWatchdogDefaultMinutes = %d, want 30", stepWatchdogDefaultMinutes)
	}
	p := stepWatchdogPolicyFromSettings([]byte(`{"step_watchdog":{"mode":"on"}}`))
	if p.AfterMinutes != 30 || p.Threshold() != 30*time.Minute || !p.CanMutate() {
		t.Fatalf("policy = %+v, want mode on, 30 minutes", p)
	}
	// An explicit value still wins; an invalid one falls back to 30.
	if p := stepWatchdogPolicyFromSettings([]byte(`{"step_watchdog":{"mode":"on","after_minutes":120}}`)); p.AfterMinutes != 120 {
		t.Fatalf("explicit after_minutes = %d, want 120", p.AfterMinutes)
	}
	if p := stepWatchdogPolicyFromSettings([]byte(`{"step_watchdog":{"mode":"on","after_minutes":4}}`)); p.AfterMinutes != 30 {
		t.Fatalf("invalid after_minutes = %d, want fallback 30", p.AfterMinutes)
	}
	// The mode default is unchanged: no setting means shadow, which never mutates.
	if p := stepWatchdogPolicyFromSettings([]byte(`{}`)); p.Mode != stepWatchdogShadow || p.CanMutate() {
		t.Fatalf("absent setting = %+v, want shadow without mutation", p)
	}
}

// useDefaultWatchdogThreshold removes the fixture's 5-minute override.
func useDefaultWatchdogThreshold(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `UPDATE workspace SET settings = settings #- '{step_watchdog,after_minutes}' WHERE id = $1`, testWorkspaceID)
}

func TestStepWatchdogDefaultThreshold_RedispatchesOnceAfter30Minutes(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	useDefaultWatchdogThreshold(t)

	f.ageSignals(t, 20*time.Minute)
	sweep(t)
	if n := len(f.recoverRows(t)); n != 0 || f.activeTasks(t) != 0 {
		t.Fatalf("20 minutes silent: recover rows = %d, active tasks = %d, want 0 and 0", n, f.activeTasks(t))
	}

	f.ageSignals(t, 45*time.Minute)
	sweep(t)
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("45 minutes silent: recover rows = %d, want 1", n)
	}
	if n := f.activeTasksFor(t, f.authorID); n != 1 {
		t.Fatalf("45 minutes silent: author tasks = %d, want 1 re-dispatch", n)
	}

	// Duplicate: the same step entry gets no second re-dispatch, even once the
	// recovery run is gone and the step is silent again.
	f.settleTasks(t)
	for i := 0; i < 3; i++ {
		f.ageSignals(t, 45*time.Minute)
		sweep(t)
	}
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("after repeat sweeps: recover rows = %d, want 1", n)
	}
	if n := f.activeTasks(t); n != 0 {
		t.Fatalf("after repeat sweeps: active tasks = %d, want 0 new tasks", n)
	}
}

func TestStepWatchdogDefaultThreshold_IneligibleStepsAreLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f stage2RecoveryFixture)
	}{
		{"queued run", func(t *testing.T, f stage2RecoveryFixture) {
			dbfx.Task(t, f.authorID, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "queued"})
		}},
		{"running run", func(t *testing.T, f stage2RecoveryFixture) {
			dbfx.Task(t, f.authorID, testutil.Cols{"issue_id": f.issueID, "runtime_id": f.runtimeID, "status": "running", "started_at": testutil.Raw("now()")})
		}},
		{"enabled wakeup", func(t *testing.T, f stage2RecoveryFixture) {
			dbfx.Insert(t, "issue_wakeup", testutil.Cols{
				"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issueID,
				"agent_id": f.authorID, "created_by": testUserID, "instruction": "later",
				"kind": "at", "mode": "once", "next_fire_at": testutil.Raw("now() + interval '1 hour'"),
			})
		}},
		{"non-agent step", func(t *testing.T, f stage2RecoveryFixture) {
			wf := createTestWorkflowSteps(t, "S2-Human-"+workflowTestSuffix(), []map[string]any{
				{"status_key": "backlog"},
				{"status_key": "todo"},
				{"status_key": "in_progress", "handler": map[string]any{"type": "human_in_charge"}},
				{"status_key": "done"},
			})
			setProjectWorkflow(t, f.projectID, map[string]any{"workflow_id": wf.ID})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupStage2RecoveryFixture(t, true)
			useDefaultWatchdogThreshold(t)
			tc.setup(t, f)
			before := taskCount(t, f.issueID)
			// ageSignals also ages the task rows, so the queued or running run stays
			// the only reason the step is not eligible.
			f.ageSignals(t, 45*time.Minute)
			sweep(t)
			if n := len(f.recoverRows(t)); n != 0 {
				t.Fatalf("recover rows = %d, want 0", n)
			}
			if n := taskCount(t, f.issueID); n != before {
				t.Fatalf("task rows = %d, want %d (no re-dispatch)", n, before)
			}
		})
	}
}

// A step that cannot be re-dispatched is routed with a named reason, not left
// silent and not retried.
func TestStepWatchdogDefaultThreshold_FallbackCarriesNamedReason(t *testing.T) {
	f := setupStage2RecoveryFixture(t, true)
	useDefaultWatchdogThreshold(t)
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, f.authorID)
	f.ageSignals(t, 45*time.Minute)
	sweep(t)

	rows := f.recoverRows(t)
	if len(rows) != 1 {
		t.Fatalf("recover rows = %d, want 1 held row", len(rows))
	}
	if rows[0].Outcome != recoveryOutcomeHeld {
		t.Fatalf("outcome = %q, want %q", rows[0].Outcome, recoveryOutcomeHeld)
	}
	const wantReason = "recovery-admission-refused:agent is archived"
	if reason := decodeRecoveryDetails(t, rows[0].Details).Reason; reason != wantReason {
		t.Fatalf("hold reason = %q, want %q", reason, wantReason)
	}
	// The reason is visible on the issue: the terminal comment names it and the
	// step is routed to its blocked status.
	var holdComments int
	dbfx.QueryRow(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE '%reason=' || $2 || '%'`, f.issueID, wantReason).Scan(&holdComments)
	if holdComments != 1 {
		t.Fatalf("system comments naming %q = %d, want 1", wantReason, holdComments)
	}
	if status := f.reload(t).Status; status != "blocked" {
		t.Fatalf("status after hold = %q, want blocked", status)
	}
	if n := f.activeTasksFor(t, f.authorID); n != 0 {
		t.Fatalf("archived author tasks = %d, want 0", n)
	}
	total := taskCount(t, f.issueID)
	for i := 0; i < 3; i++ {
		f.ageSignals(t, 45*time.Minute)
		sweep(t)
	}
	if n := len(f.recoverRows(t)); n != 1 {
		t.Fatalf("recover rows after repeat sweeps = %d, want 1", n)
	}
	if n := taskCount(t, f.issueID); n != total {
		t.Fatalf("task rows after repeat sweeps = %d, want %d", n, total)
	}
}

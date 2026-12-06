package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-11109: while Run 1 is running for (issue, agent) at a PR head, a burst
// of a direct status-transition enqueue plus two root comment threads (Thread A
// and Thread B) at the same head must coalesce into at most 1 queued follow-up
// task without dropping any thread's obligation or losing TEN-356 head isolation.

func claimNextWithCaps(t *testing.T, runtimeID, caps string) *daemon.Task {
	t.Helper()
	request := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
	if caps != "" {
		request.Header.Set("X-Client-Capabilities", caps)
	}
	var response struct {
		Task *AgentTaskResponse `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, request).Want(http.StatusOK).JSON(&response)
	if response.Task == nil {
		return nil
	}
	raw, err := json.Marshal(response.Task)
	if err != nil {
		t.Fatal(err)
	}
	var task daemon.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatal(err)
	}
	return &task
}

func TestBurstDirectAndCrossThreadCommentsCoalesceBehindActiveRun_CHE11109(t *testing.T) {
	const stepCaps = protocol.DaemonCapabilityCoalescedCommentsV1 + "," + protocol.DaemonCapabilityStepCoalescedCommentsV1

	for _, order := range []string{"direct_then_threads", "threads_then_direct"} {
		t.Run(order, func(t *testing.T) {
			s := newStepProject(t, "che11109 "+order)
			prNum := int32(1110901)
			if order == "threads_then_direct" {
				prNum = 1110902
			}
			linkPR(t, s.issueID, prNum, "che11109-head-same")

			// Seed Run 1 as currently running for (issue, agent) at the same PR head.
			runningRoot := dbfx.Comment(t, s.issueID, "initial running thread")
			runningID := dbfx.Task(t, s.agentID, testutil.Cols{
				"runtime_id":            s.runtime,
				"issue_id":              s.issueID,
				"trigger_comment_id":    runningRoot,
				"delivered_comment_ids": testutil.Raw("ARRAY['" + runningRoot + "'::uuid]"),
				"status":                "running",
				"started_at":            testutil.Raw("now()"),
				"context":               testutil.Raw(`'{"head_sha":"che11109-head-same"}'::jsonb`),
			})

			var rootA, rootB string
			switch order {
			case "direct_then_threads":
				s.moveIn(t, false)
				rootA = postIssueComment(t, s.issueID, s.mention("thread A obligation"), "")
				rootB = postIssueComment(t, s.issueID, s.mention("thread B obligation"), "")
			case "threads_then_direct":
				rootA = postIssueComment(t, s.issueID, s.mention("thread A obligation"), "")
				rootB = postIssueComment(t, s.issueID, s.mention("thread B obligation"), "")
				s.moveIn(t, false)
			}

			// Exactly 1 queued follow-up task must exist behind the running task.
			queued := s.tasks(t, "queued")
			if len(queued) != 1 {
				t.Fatalf("queued follow-up tasks = %d, want 1", len(queued))
			}
			followUp := queued[0]
			if uuidToString(followUp.ID) != s.stepID {
				t.Fatalf("surviving queued task = %s, want step task %s", uuidToString(followUp.ID), s.stepID)
			}
			if followUp.TriggerCommentID.Valid {
				t.Fatalf("step run trigger_comment_id was overwritten with %s", uuidToString(followUp.TriggerCommentID))
			}
			planned := coalescedIDs(followUp)
			if !slices.Contains(planned, rootA) || !slices.Contains(planned, rootB) {
				t.Fatalf("queued step run coalesced_comment_ids = %v, want both rootA (%s) and rootB (%s)", planned, rootA, rootB)
			}

			// Finish Run 1 and claim the single coalesced follow-up with step-coalesced capability.
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, runningID)
			claimed := claimNextWithCaps(t, s.runtime, stepCaps)
			if claimed == nil {
				t.Fatal("expected to claim the coalesced follow-up step run")
			}
			if claimed.ID != s.stepID {
				t.Fatalf("claimed task = %s, want %s", claimed.ID, s.stepID)
			}

			// delivered_comment_ids must receipt both Thread A and Thread B.
			delivered := uuidsToStrings(s.task(t, s.stepID).DeliveredCommentIds)
			if !slices.Contains(delivered, rootA) || !slices.Contains(delivered, rootB) {
				t.Fatalf("delivered_comment_ids = %v, want both rootA (%s) and rootB (%s)", delivered, rootA, rootB)
			}

			// Prompt must keep the step workflow block AND include both threads with reply targets.
			prompt := daemon.BuildPrompt(*claimed, "codex")
			for _, want := range []string{
				"[Project workflow]",
				"thread A obligation",
				"thread B obligation",
				"--parent " + rootA,
				"--parent " + rootB,
			} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("claimed follow-up prompt missing %q:\n%s", want, prompt)
				}
			}

			// Complete the follow-up; no second queued run should exist.
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, s.stepID)
			if extra := claimNextWithCaps(t, s.runtime, stepCaps); extra != nil {
				t.Fatalf("unexpected second follow-up run claimed: %+v", extra)
			}
		})
	}
}

func TestStepCoalescedLegacyDaemonDefersToReconcile_CHE11109(t *testing.T) {
	s := newStepProject(t, "che11109 legacy daemon")
	s.moveIn(t, false)
	rootA := postIssueComment(t, s.issueID, s.mention("legacy thread A"), "")
	rootB := postIssueComment(t, s.issueID, s.mention("legacy thread B"), "")

	// Still only 1 queued task while waiting.
	if queued := s.tasks(t, "queued"); len(queued) != 1 {
		t.Fatalf("queued tasks = %d, want 1", len(queued))
	}

	// Legacy daemon claims WITHOUT step-coalesced-comments-v1: coalesced comments
	// must NOT be marked delivered so completion reconcile replays them safely.
	step := claimNextWithCaps(t, s.runtime, "coalesced-comments-v1")
	if step == nil || step.ID != s.stepID {
		t.Fatalf("claimed = %+v, want step %s", step, s.stepID)
	}
	if len(step.CoalescedComments) != 0 {
		t.Fatalf("legacy daemon received %d coalesced comments on step run, want 0", len(step.CoalescedComments))
	}
	delivered := uuidsToStrings(s.task(t, s.stepID).DeliveredCommentIds)
	if slices.Contains(delivered, rootA) || slices.Contains(delivered, rootB) {
		t.Fatalf("legacy claim receipted coalesced comments as delivered: %v", delivered)
	}

	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1`, s.stepID)
	completed := s.task(t, s.stepID)
	testHandler.reconcileCommentsOnCompletion(context.Background(), &completed)

	queued := s.tasks(t, "queued")
	if len(queued) != 1 {
		t.Fatalf("after legacy completion reconcile, queued tasks = %d, want 1 coalesced replay", len(queued))
	}
	covered := append(coalescedIDs(queued[0]), uuidToString(queued[0].TriggerCommentID))
	if !slices.Contains(covered, rootA) || !slices.Contains(covered, rootB) {
		t.Fatalf("replayed follow-up covered %v, want both %s and %s", covered, rootA, rootB)
	}
}

func TestDifferentHeadReviewRemainsIsolated_TEN356_CHE11109(t *testing.T) {
	s := newStepProject(t, "che11109 ten356")
	linkPR(t, s.issueID, 1110903, "che11109-head-v1")

	s.moveIn(t, false)
	beforeStep := s.task(t, s.stepID)
	if len(beforeStep.CoalescedCommentIds) != 0 {
		t.Fatalf("initial step coalesced = %v, want empty", coalescedIDs(beforeStep))
	}

	// Advance PR head to v2 (TEN-356).
	dbfx.Exec(t, `
		UPDATE github_pull_request SET head_sha = 'che11109-head-v2'
		WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)
	`, s.issueID)

	rootV2 := postIssueComment(t, s.issueID, s.mention("review new head v2"), "")

	// New-head comment must NOT fold into old-head step run.
	afterStep := s.task(t, s.stepID)
	if slices.Contains(coalescedIDs(afterStep), rootV2) {
		t.Fatalf("old-head step run absorbed new-head comment %s (TEN-356 violation)", rootV2)
	}
	if queued := s.tasks(t, "queued"); len(queued) != 2 {
		t.Fatalf("queued tasks across two distinct heads = %d, want 2 (1 per head)", len(queued))
	}
}

func TestDeleteCoalescedSideCommentPreservesQueuedStepRun_CHE11109(t *testing.T) {
	s := newStepProject(t, "che11109 delete side comment")
	s.moveIn(t, false)
	rootA := postIssueComment(t, s.issueID, s.mention("keep this thread"), "")
	rootB := postIssueComment(t, s.issueID, s.mention("delete this thread"), "")

	delReq := withURLParam(newRequest(http.MethodDelete, "/api/comments/"+rootB, nil), "commentId", rootB)
	testutil.Call(t, testHandler.DeleteComment, delReq).Want(http.StatusNoContent)

	step := s.task(t, s.stepID)
	if step.Status != "queued" {
		t.Fatalf("step run status after deleting coalesced side comment = %s, want queued", step.Status)
	}
	planned := coalescedIDs(step)
	if !slices.Contains(planned, rootA) || slices.Contains(planned, rootB) {
		t.Fatalf("step run coalesced_comment_ids = %v, want [%s] without deleted %s", planned, rootA, rootB)
	}
}

func TestEditAndDeleteCoalescedSideCommentPreservesClaimedStepRun_CHE11109(t *testing.T) {
	const stepCaps = protocol.DaemonCapabilityCoalescedCommentsV1 + "," + protocol.DaemonCapabilityStepCoalescedCommentsV1

	for _, withHandoff := range []bool{false, true} {
		name := "assignment"
		if withHandoff {
			name = "status_handoff"
		}
		t.Run(name, func(t *testing.T) {
			s := newStepProject(t, "che11109 running side comment "+name)
			s.moveIn(t, withHandoff)
			rootA := postIssueComment(t, s.issueID, s.mention("side comment to edit"), "")
			rootB := postIssueComment(t, s.issueID, s.mention("side comment to delete"), "")

			claimed := claimNextWithCaps(t, s.runtime, stepCaps)
			if claimed == nil || claimed.ID != s.stepID {
				t.Fatalf("claimed = %+v, want step run %s", claimed, s.stepID)
			}
			if _, err := testHandler.TaskService.StartTask(context.Background(), parseUUID(s.stepID)); err != nil {
				t.Fatalf("start claimed step run: %v", err)
			}

			editReq := withURLParam(newRequest(http.MethodPut, "/api/comments/"+rootA, map[string]any{
				"content": s.mention("edited side comment"),
			}), "commentId", rootA)
			testutil.Call(t, testHandler.UpdateComment, editReq).Want(http.StatusOK)

			if got := s.task(t, s.stepID).Status; got != "running" {
				t.Fatalf("step run status after editing coalesced side comment = %s, want running", got)
			}

			delReq := withURLParam(newRequest(http.MethodDelete, "/api/comments/"+rootB, nil), "commentId", rootB)
			testutil.Call(t, testHandler.DeleteComment, delReq).Want(http.StatusNoContent)

			if got := s.task(t, s.stepID).Status; got != "running" {
				t.Fatalf("step run status after deleting coalesced side comment = %s, want running", got)
			}
		})
	}
}

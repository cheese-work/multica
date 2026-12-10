package service

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// strandProviderFailureReasons are the terminal provider failures a fallback
// could not take over. The run died on its provider, not on the work, so the
// step must wait for a handler instead of ending with no run (CHE-12184).
var strandProviderFailureReasons = map[string]bool{
	string(taskfailure.ReasonAgentProviderPolicyRefusal): true,
	string(taskfailure.ReasonAgentProviderQuotaLimit):    true,
	string(taskfailure.ReasonAgentProviderAuthOrAccess):  true,
}

// strandActiveStatuses are the agent-work steps an issue must not leave with
// no run. Routing steps are handled by failOverRoutingTask.
var strandActiveStatuses = map[string]bool{
	"agent_review":  true,
	"in_progress":   true,
	"investigating": true,
	"todo":          true,
}

// strandProviderFailureToBlocked moves an issue to the workflow's blocked step
// when its agent's run failed terminally on a provider failure that no failover
// took over. It runs after failOverTask: if a fallback already owns the step, the
// assignee no longer matches the failed agent and nothing happens. The blocked
// handler gets a run unless it is the failed agent itself. Best effort: on any
// doubt the failure stays visible on the issue as before.
func (s *TaskService) strandProviderFailureToBlocked(ctx context.Context, failed db.AgentTaskQueue, failureReason string) {
	if !strandProviderFailureReasons[failureReason] || !failed.IssueID.Valid || !failed.AgentID.Valid || failed.ChatSessionID.Valid {
		return
	}
	issue, err := s.Queries.GetIssue(ctx, failed.IssueID)
	if err != nil || !issue.AssigneeID.Valid || issue.AssigneeID != failed.AgentID || !strandActiveStatuses[issue.Status] {
		return
	}
	// A runnable successor already exists: the issue is not stranded.
	if active, err := s.Queries.HasActiveTaskForIssue(ctx, failed.IssueID); err != nil || active {
		return
	}
	def, project, err := issueworkflow.ForIssue(ctx, s.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil {
		return
	}
	step, ok := def.Step("blocked")
	if !ok || !step.HandsOff() {
		return
	}
	handlerType, handlerID, ok := issueworkflow.ResolveHandler(step, project, issue.CreatorType, issue.CreatorID, issueworkflow.Humans{})
	if !ok || !handlerID.Valid {
		// No blocked handler resolves: park the step in blocked with the failed
		// agent as assignee and queue no run (CHE-12184 review).
		slog.Warn("provider failure strand: no blocked handler resolves; parking in blocked without a run",
			"issue_id", util.UUIDToString(issue.ID), "failed_agent_id", util.UUIDToString(failed.AgentID), "reason", failureReason)
		s.parkStrandedIssue(ctx, issue, failed, failureReason, issueworkflow.HandlerAgent, failed.AgentID)
		return
	}
	// Any agent handler on the failed provider would retry that provider: the
	// failed agent itself, or another agent on the same provider (CHE-12184
	// review). Route to an eligible different-provider fallback instead, else park.
	if handlerType == issueworkflow.HandlerAgent && s.onFailedProvider(ctx, issue, failed, handlerID) {
		fallback, ok := s.differentProviderFallback(ctx, issue, failed)
		if !ok {
			slog.Warn("provider failure strand: blocked handler is on the failed provider and no different-provider fallback is eligible; parking in blocked without a run",
				"issue_id", util.UUIDToString(issue.ID), "failed_agent_id", util.UUIDToString(failed.AgentID), "reason", failureReason)
			s.parkStrandedIssue(ctx, issue, failed, failureReason, handlerType, handlerID)
			return
		}
		handlerID = fallback
	}
	if err := s.moveStrandedIssueToBlocked(ctx, issue, failed, handlerType, handlerID, true); err != nil {
		slog.Warn("provider failure strand: move to blocked failed; the issue keeps its assignee",
			"issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	}
	s.createAgentComment(ctx, issue.ID, failed.AgentID,
		"Moved to blocked: the run failed on a provider error ("+failureReason+", task "+util.UUIDToString(failed.ID)+") and no fallback took over. The blocked handler now owns this step.",
		"system", pgtype.UUID{}, failed.ID)
}

// parkStrandedIssue moves the issue to blocked and records the failure without
// queuing a run, so the failed provider is never retried and the issue never
// sits in its failed step with 0 runs.
func (s *TaskService) parkStrandedIssue(ctx context.Context, issue db.Issue, failed db.AgentTaskQueue, failureReason, handlerType string, handlerID pgtype.UUID) {
	if err := s.moveStrandedIssueToBlocked(ctx, issue, failed, handlerType, handlerID, false); err != nil {
		slog.Warn("provider failure strand: park in blocked failed; the issue keeps its assignee",
			"issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	}
	s.createAgentComment(ctx, issue.ID, failed.AgentID,
		"Moved to blocked: the run failed on a provider error ("+failureReason+", task "+util.UUIDToString(failed.ID)+") and no different-provider handler could take over. No run was queued; the blocked step waits for an eligible handler or a person.",
		"system", pgtype.UUID{}, failed.ID)
}

// onFailedProvider reports whether the agent runs on the failed run's provider.
// True on any lookup error: the conservative answer parks instead of retrying.
func (s *TaskService) onFailedProvider(ctx context.Context, issue db.Issue, failed db.AgentTaskQueue, agentID pgtype.UUID) bool {
	if agentID == failed.AgentID {
		return true
	}
	agent, err := s.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return true
	}
	failedRuntime, err := s.Queries.GetAgentRuntime(ctx, failed.RuntimeID)
	if err != nil {
		return true
	}
	rt, err := s.Queries.GetAgentRuntime(ctx, agent.RuntimeID)
	if err != nil {
		return true
	}
	return rt.Provider == failedRuntime.Provider
}

// differentProviderFallback returns the workspace's routing fallback agent when
// it is a different agent, runs on a different provider than the failed agent,
// is not archived, and the failed run's originator may invoke it. Judged by the
// same invocation policy as routing failover; false on any doubt.
func (s *TaskService) differentProviderFallback(ctx context.Context, issue db.Issue, failed db.AgentTaskQueue) (pgtype.UUID, bool) {
	ws, err := s.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return pgtype.UUID{}, false
	}
	var settings map[string]any
	_ = json.Unmarshal(ws.Settings, &settings)
	fallbackID, err := util.ParseUUID(RoutingAgentFromSettings(settings).FallbackAgentID)
	if err != nil || fallbackID == failed.AgentID {
		return pgtype.UUID{}, false
	}
	agent, err := s.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: fallbackID, WorkspaceID: issue.WorkspaceID})
	if err != nil || agent.ArchivedAt.Valid {
		return pgtype.UUID{}, false
	}
	failedRuntime, err := s.Queries.GetAgentRuntime(ctx, failed.RuntimeID)
	if err != nil {
		return pgtype.UUID{}, false
	}
	fallbackRuntime, err := s.Queries.GetAgentRuntime(ctx, agent.RuntimeID)
	if err != nil || fallbackRuntime.Provider == failedRuntime.Provider {
		return pgtype.UUID{}, false
	}
	if !CanMemberInvokeAgent(ctx, s.Queries, agent, failed.OriginatorUserID, issue.WorkspaceID) {
		return pgtype.UUID{}, false
	}
	return fallbackID, true
}

// moveStrandedIssueToBlocked writes the blocked status and the handler in one
// transaction and queues the handler's run. The locked row must still match the
// snapshot: a status or assignee change in between skips the move.
func (s *TaskService) moveStrandedIssueToBlocked(ctx context.Context, snapshot db.Issue, failed db.AgentTaskQueue, handlerType string, handlerID pgtype.UUID, wakeHandler bool) error {
	next := snapshot
	next.Status = "blocked"
	next.AssigneeType = pgtype.Text{String: handlerType, Valid: true}
	next.AssigneeID = handlerID
	var owned db.Issue
	var task db.AgentTaskQueue
	queueRun := wakeHandler && handlerType == issueworkflow.HandlerAgent
	var params db.CreateAgentTaskParams
	if queueRun {
		p, _, err := s.prepareIssueTaskWithQueriesAndOverlay(readOnlyRunBudget(ctx), s.Queries, next, pgtype.UUID{}, nil, false, "", failed.OriginatorUserID, pgtype.UUID{}, pgtype.Timestamptz{}, OriginDerived, nil)
		if err != nil {
			return err
		}
		p.FreshRerun = pgtype.Bool{Bool: false, Valid: true}
		params = p
	}
	txCtx, notifyAfterCommit := deferEnqueuedTaskHook(ctx)
	err := s.runInTx(ctx, func(q *db.Queries) error {
		locked, err := q.LockIssueForDescriptionUpdate(txCtx, db.LockIssueForDescriptionUpdateParams{ID: snapshot.ID, WorkspaceID: snapshot.WorkspaceID})
		if err != nil {
			return err
		}
		if locked.AssigneeID != failed.AgentID || locked.Status != snapshot.Status || locked.ProjectID != snapshot.ProjectID {
			return errRoutingStepMoved
		}
		owned, err = q.UpdateIssue(txCtx, db.UpdateIssueParams{
			ID:                 locked.ID,
			SourceTaskID:       failed.ID,
			Status:             pgtype.Text{String: "blocked", Valid: true},
			AssigneeType:       next.AssigneeType,
			AssigneeID:         handlerID,
			StartDate:          locked.StartDate,
			DueDate:            locked.DueDate,
			ParentIssueID:      locked.ParentIssueID,
			PreserveProject:    pgtype.Bool{Bool: true, Valid: true},
			Stage:              locked.Stage,
			DuplicateOfIssueID: locked.DuplicateOfIssueID,
		})
		if err != nil {
			return err
		}
		if queueRun {
			task, err = s.insertPreparedIssueTask(txCtx, q, owned, params, pgtype.Timestamptz{}, OriginDerived)
		}
		return err
	})
	if err != nil {
		return err
	}
	notifyAfterCommit()
	if queueRun {
		s.PublishTaskEnqueued(ctx, task)
	}
	if s.Bus != nil {
		s.broadcastIssueUpdated(ctx, owned, snapshot.Status)
	}
	return nil
}

// refusalOnSameProvider reports whether a provider policy refusal would be
// retried on the refused provider: the fallback agent runs on the failed run's
// provider and would be refused the same prompt (CHE-12184). Only refusals are
// judged here; other provider failures keep their existing fallback rule. True
// on any lookup error: the conservative answer does not retry.
func (s *TaskService) refusalOnSameProvider(ctx context.Context, failed db.AgentTaskQueue, failureReason string, workspaceID pgtype.UUID, agentID string) bool {
	if failureReason != string(taskfailure.ReasonAgentProviderPolicyRefusal) {
		return false
	}
	id, err := util.ParseUUID(agentID)
	if err != nil {
		return true
	}
	agent, err := s.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: workspaceID})
	if err != nil || !agent.RuntimeID.Valid {
		return true
	}
	failedRuntime, err := s.Queries.GetAgentRuntime(ctx, failed.RuntimeID)
	if err != nil {
		return true
	}
	rt, err := s.Queries.GetAgentRuntime(ctx, agent.RuntimeID)
	if err != nil {
		return true
	}
	return rt.Provider == failedRuntime.Provider
}

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// TxScoped is a TaskService whose reads and writes go through q, the queries
// of a transaction the caller holds open. A read through the pool would wait
// for a second connection while the caller holds one, and enough concurrent
// callers exhaust the pool. Configuration is shared; the locks and caches are
// not copied, so the copy is for one transaction's preparation and insert. The
// func a *InTx method returns runs on the original service, after the commit.
// Composio is absent, as in createDeferredChannelIssueTaskWithQueries: building
// its overlay is a network call and reads through the pool, neither of which
// can run under the caller's locks. A run inserted this way has the overlay
// the caller prepared before its transaction, or none.
func (s *TaskService) TxScoped(q *db.Queries) *TaskService {
	return &TaskService{
		RecordMemberActivity: s.RecordMemberActivity,
		Queries:              q,
		TxStarter:            s.TxStarter,
		Hub:                  s.Hub,
		Bus:                  s.Bus,
		Analytics:            s.Analytics,
		Metrics:              s.Metrics,
		Wakeup:               s.Wakeup,
		PRSnapshotsEnabled:   s.PRSnapshotsEnabled,
		PRSnapshotReconcile:  s.PRSnapshotReconcile,
		WorkflowEdges:        s.WorkflowEdges,
		PRMergeOwed:          s.PRMergeOwed,
		PRMergeOwe:           s.PRMergeOwe,
		SourceContextStorage: s.SourceContextStorage,
		FeatureFlags:         s.FeatureFlags,
		EmptyClaim:           s.EmptyClaim,
		ReclaimCheck:         s.ReclaimCheck,
		QuickActions:         s.QuickActions,
		ProviderFailureProbe: s.ProviderFailureProbe,
		committed:            s.afterCommit(),
	}
}

// afterCommit is the service that runs the work following a commit.
func (s *TaskService) afterCommit() *TaskService {
	if s.committed != nil {
		return s.committed
	}
	return s
}

// CancelStaleStepRunsInTx is CancelStaleStepRuns with the caller's queries: the
// agent's pending runs stamped for a step the issue has left are cancelled in
// the caller's transaction, so the run for the step it entered can take the
// pending-run slot in the same commit. The returned func publishes the
// cancellations and runs after commit.
func (s *TaskService) CancelStaleStepRunsInTx(ctx context.Context, q *db.Queries, issue db.Issue, agentID pgtype.UUID) (afterCommit func(), err error) {
	cancelled, err := cancelStalePendingStepRunsInTx(ctx, q, issue, agentID, false)
	if err != nil {
		return nil, err
	}
	return func() { s.afterCommit().publishStaleStepCancelled(ctx, cancelled) }, nil
}

// cancelStalePendingStepRunsInTx cancels the agent's pending runs stamped for a
// step the issue has left. deferredOnly keeps a claimed run alive: only a run
// parked behind channel media is cancelled, since it holds the pending-run slot
// without having started.
func cancelStalePendingStepRunsInTx(ctx context.Context, q *db.Queries, issue db.Issue, agentID pgtype.UUID, deferredOnly bool) ([]db.AgentTaskQueue, error) {
	stale, err := q.ListStalePendingStepTasks(ctx, db.ListStalePendingStepTasksParams{IssueID: issue.ID, AgentID: agentID, Step: issue.Status})
	if err != nil {
		return nil, fmt.Errorf("list stale step runs: %w", err)
	}
	var cancelled []db.AgentTaskQueue
	for _, task := range stale {
		if deferredOnly && task.Status != "deferred" {
			continue
		}
		// Conditional at the statement: a run that started after the selection
		// is in flight and stays.
		done, err := q.CancelStalePendingStepTask(ctx, db.CancelStalePendingStepTaskParams{ID: task.ID, Step: issue.Status})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cancel stale step run: %w", err)
		}
		if err := q.MarkPiTaskProcessCleanupPending(ctx, done.ID); err != nil {
			return nil, fmt.Errorf("mark cancelled runtime cleanup pending: %w", err)
		}
		if err := SettleTerminalTaskState(ctx, q, done); err != nil {
			return nil, err
		}
		cancelled = append(cancelled, done)
	}
	return cancelled, nil
}

// publishStaleStepCancelled announces runs cancelled as stale, after commit.
func (s *TaskService) publishStaleStepCancelled(ctx context.Context, cancelled []db.AgentTaskQueue) {
	for _, task := range cancelled {
		slog.Info("task cancelled", "task_id", util.UUIDToString(task.ID), "issue_id", util.UUIDToString(task.IssueID))
		s.captureTaskCancelled(ctx, task)
		s.ReconcileAgentStatus(ctx, task.AgentID)
		s.broadcastTaskEvent(ctx, protocol.EventTaskCancelled, task)
		s.NotifyTaskFinished(task)
	}
}

// EnqueueIssueRunInTx inserts the run an assignment to the issue's agent
// starts, with the caller's queries: the run commits or rolls back with the
// caller's transaction. A pending assignment-level run of the agent
// is checked under the caller's issue row lock, so the insert never trips the
// pending-run unique index, whose violation would abort the transaction; it is
// ErrDuplicatePendingTask. The admission refusals (run budget, triage, a
// recovery-caused run) are returned as they are, with nothing inserted. The
// returned func publishes the run after commit. overlay is the run's Composio
// overlay, built before the transaction opened (PrepareIssueRunOverlay); a run
// inserted without one has none. taskID is the run inserted, or the pending run
// that held the slot when the error is ErrDuplicatePendingTask.
func (s *TaskService) EnqueueIssueRunInTx(ctx context.Context, q *db.Queries, issue db.Issue, triggerCommentID, actorUserID pgtype.UUID, overlay *PreparedRuntimeMCPOverlay) (taskID pgtype.UUID, afterCommit func(), err error) {
	survivor, err := q.PendingAssignmentTaskForAgent(ctx, db.PendingAssignmentTaskForAgentParams{IssueID: issue.ID, AgentID: issue.AssigneeID})
	if err == nil {
		return survivor, nil, ErrDuplicatePendingTask
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, nil, fmt.Errorf("check pending run: %w", err)
	}
	txCtx, notifyAfterCommit := deferEnqueuedTaskHook(ctx)
	txCtx, absorbedCancelled := withAbsorbedCancelledCollector(txCtx)
	task, attr, err := s.enqueueIssueTaskWithQueriesAndOverlay(txCtx, q, issue, triggerCommentID, nil, false, "", actorUserID, pgtype.UUID{}, pgtype.Timestamptz{}, OriginDerived, overlay)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	after := s.afterCommit()
	return task.ID, func() {
		notifyAfterCommit()
		after.RecordHumanDelegation(ctx, attr)
		if len(absorbedCancelled.tasks) > 0 {
			after.BroadcastCancelledTasks(ctx, util.UUIDToString(issue.WorkspaceID), absorbedCancelled.tasks)
		}
		after.PublishTaskEnqueued(ctx, task)
	}, nil
}

// EnqueueWorkflowHandoffRunInTx is EnqueueIssueRunInTx for a workflow handoff
// into a step the agent handles (MUL-10597), in the caller's transaction. The
// agent's runs that no daemon has claimed move to the entered step and one of
// them covers the handoff; otherwise the step queues its own run behind a
// claimed one instead of being refused for it. A covering run, or a run an
// earlier attempt of the same write already made, is returned with
// ErrDuplicatePendingTask. taskID is zero when a newer write overtook this
// one, which decided the issue's run.
func (s *TaskService) EnqueueWorkflowHandoffRunInTx(ctx context.Context, q *db.Queries, issue db.Issue, actorUserID pgtype.UUID, overlay *PreparedRuntimeMCPOverlay) (taskID pgtype.UUID, afterCommit func(), err error) {
	txCtx, notifyAfterCommit := deferEnqueuedTaskHook(ctx)
	txCtx, absorbedCancelled := withAbsorbedCancelledCollector(txCtx)
	params, attr, err := s.prepareIssueTaskWithQueriesAndOverlay(txCtx, q, issue, pgtype.UUID{}, nil, false, "", actorUserID, pgtype.UUID{}, pgtype.Timestamptz{}, OriginDerived, overlay)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	params.FreshRerun = pgtype.Bool{Bool: false, Valid: true}
	task, reused, stale, err := s.createDirectWorkflowHandoffTaskInTx(txCtx, q, issue, params)
	if err != nil {
		return task.ID, nil, err
	}
	after := s.afterCommit()
	if reused {
		return task.ID, func() { after.publishStaleStepCancelled(ctx, stale) }, ErrDuplicatePendingTask
	}
	return task.ID, func() {
		after.publishStaleStepCancelled(ctx, stale)
		notifyAfterCommit()
		after.RecordHumanDelegation(ctx, attr)
		if len(absorbedCancelled.tasks) > 0 {
			after.BroadcastCancelledTasks(ctx, util.UUIDToString(issue.WorkspaceID), absorbedCancelled.tasks)
		}
		after.publishDeferredWorkflowHandoff(ctx, task)
	}, nil
}

// PrepareStatusHandoffRunOverlay builds, outside any transaction, the Composio
// overlay of the run a status handoff to agentID inserts: the agent is the
// issue's assignee, or the leader of the squad it is assigned to. The
// attribution is the one the insert will compute: the status handoff rule when
// ctx carries a handoff comment, else the issue's provenance, so the insert
// accepts the overlay. Nil means there is nothing to prepare, or that the
// insert will refuse and report why.
func (s *TaskService) PrepareStatusHandoffRunOverlay(ctx context.Context, issue db.Issue, agentID, actorUserID pgtype.UUID) *PreparedRuntimeMCPOverlay {
	if s.Composio == nil || !featureflags.ComposioMCPAppsEnabled(ctx, s.FeatureFlags) || !agentID.Valid {
		return nil
	}
	agent, err := s.Queries.GetAgent(ctx, agentID)
	if err != nil || agent.ArchivedAt.Valid || !agent.RuntimeID.Valid {
		return nil
	}
	// The insert attributes by the handoff comment: with one, the status
	// handoff rule; without, the issue's own provenance. Match it, or the
	// insert finds an overlay built for another originator and drops it.
	var attr attribution.Result
	if statusHandoffFor(ctx, pgtype.UUID{}).Valid {
		if attr, err = s.statusHandoffAttribution(ctx, s.Queries, issue, actorUserID); err != nil {
			return nil
		}
	} else {
		attr = s.attributionForIssueTask(ctx, issue, pgtype.UUID{}, attribution.SourceCommentSource, actorUserID)
	}
	if attr, err = s.applyAttributionFallback(ctx, attr, agent); err != nil {
		return nil
	}
	overlay, err := s.buildRuntimeMCPOverlay(ctx, attr.UserID, agent)
	if err != nil {
		return nil
	}
	return &preparedRuntimeMCPOverlay{
		agentID:          agent.ID,
		originatorUserID: attr.UserID,
		data:             overlay,
	}
}

// EnqueueSquadLeaderRunInTx inserts the squad leader's run an assignment to a
// squad starts, with the caller's queries. A pending run of the leader on the
// reviewed head is ErrDuplicatePendingTask, checked under the caller's issue
// row lock so the insert never trips the unique index. The returned func
// publishes the run after commit. taskID is as for EnqueueIssueRunInTx.
func (s *TaskService) EnqueueSquadLeaderRunInTx(ctx context.Context, q *db.Queries, issue db.Issue, leaderID, squadID, triggerCommentID, actorUserID pgtype.UUID, overlay *PreparedRuntimeMCPOverlay) (taskID pgtype.UUID, afterCommit func(), err error) {
	survivor, err := q.PendingTaskForIssueAndAgent(ctx, db.PendingTaskForIssueAndAgentParams{
		IssueID: issue.ID,
		AgentID: leaderID,
		HeadSha: s.ResolveIssueReviewSHAParam(ctx, issue.ID),
	})
	if err == nil {
		return survivor, nil, ErrDuplicatePendingTask
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, nil, fmt.Errorf("check pending leader run: %w", err)
	}
	params, attr, err := s.prepareMentionTaskWithQueriesAndOverlay(ctx, q, issue, leaderID, triggerCommentID, nil, true, squadID, false, "", actorUserID, pgtype.UUID{}, OriginDerived, overlay)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	params.FreshRerun = pgtype.Bool{Bool: false, Valid: true}
	txCtx, absorbedCancelled := withAbsorbedCancelledCollector(ctx)
	task, err := s.enqueuePreparedInTx(txCtx, q, issue, params, OriginDerived, "squad leader callback")
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	after := s.afterCommit()
	return task.ID, func() {
		notifyTaskEnqueued(ctx, task)
		after.RecordHumanDelegation(ctx, attr)
		if len(absorbedCancelled.tasks) > 0 {
			after.BroadcastCancelledTasks(ctx, util.UUIDToString(issue.WorkspaceID), absorbedCancelled.tasks)
		}
		after.PublishTaskEnqueued(ctx, task)
	}, nil
}

// EnqueueWorkflowSquadLeaderRunInTx inserts a workflow stage handoff for a
// squad's leader inside the caller's transaction. Like
// EnqueueTaskForWorkflowSquadLeader, each stage handoff starts as a due
// deferred row stamped with the issue's workflow_handoff_revision so an
// occupied pending slot from an earlier stage is preserved rather than
// coalesced or overwritten, while replays of the same status write coalesce on
// (issue_id, agent_id, squad_id, workflow_handoff_revision). The returned func
// publishes and promotes the row after commit.
func (s *TaskService) EnqueueWorkflowSquadLeaderRunInTx(ctx context.Context, q *db.Queries, issue db.Issue, leaderID, squadID, triggerCommentID, actorUserID pgtype.UUID, overlay *PreparedRuntimeMCPOverlay) (taskID pgtype.UUID, afterCommit func(), err error) {
	if _, err := q.LockIssueRunBudget(ctx, issue.ID); err != nil {
		return pgtype.UUID{}, nil, err
	}
	lockedAt, err := q.LockWorkflowSquadHandoff(ctx, issue.ID)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	survivor, err := q.GetWorkflowSquadHandoffTask(ctx, db.GetWorkflowSquadHandoffTaskParams{
		IssueID: issue.ID, AgentID: leaderID, SquadID: squadID,
		IssueRevision: issue.Revision,
	})
	if err == nil {
		return survivor, nil, ErrDuplicatePendingTask
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, nil, fmt.Errorf("check workflow squad handoff run: %w", err)
	}
	txSvc := s.TxScoped(q)
	params, attr, err := txSvc.prepareMentionTaskWithQueriesAndOverlay(readOnlyRunBudget(ctx), q, issue, leaderID, triggerCommentID, nil, true, squadID, false, "", actorUserID, pgtype.UUID{}, OriginDerived, overlay)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	params.FreshRerun = pgtype.Bool{Bool: false, Valid: true}
	params.WorkflowStep = pgtype.Text{String: issue.Status, Valid: true}
	params.WorkflowHandoffRevision = pgtype.Int8{Int64: issue.Revision, Valid: true}
	params.FireAt = lockedAt
	task, err := txSvc.enqueuePreparedInTx(ctx, q, issue, params, OriginDerived, "squad leader callback")
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	after := s.afterCommit()
	return task.ID, func() {
		notifyTaskEnqueued(ctx, task)
		after.RecordHumanDelegation(ctx, attr)
		after.PublishTaskEnqueued(ctx, task)
		if err := after.PromoteDueDeferredTasksForRuntime(ctx, task.RuntimeID); err != nil {
			slog.Warn("promote workflow squad handoff failed", "task_id", util.UUIDToString(task.ID), "error", err)
		}
	}, nil
}

type absorbedCancelledCollector struct {
	tasks []db.AgentTaskQueue
}

type absorbedCancelledKey struct{}

func withAbsorbedCancelledCollector(ctx context.Context) (context.Context, *absorbedCancelledCollector) {
	c := &absorbedCancelledCollector{}
	return context.WithValue(ctx, absorbedCancelledKey{}, c), c
}

func recordAbsorbedCancelledTasks(ctx context.Context, tasks []db.AgentTaskQueue) {
	if len(tasks) == 0 {
		return
	}
	if c, ok := ctx.Value(absorbedCancelledKey{}).(*absorbedCancelledCollector); ok {
		c.tasks = append(c.tasks, tasks...)
	}
}

func isStepTask(task db.AgentTaskQueue) bool {
	return !task.TriggerCommentID.Valid || task.TriggerKind.String == TriggerKindStatusHandoff
}

// absorbQueuedCommentSiblingsInTx cancels any queued same-head, same-squad-role
// comment runs for (issue_id, agent_id) and folds their trigger and coalesced
// comment IDs into the newly inserted queued step/direct task in the same
// transaction (CHE-11109).
func absorbQueuedCommentSiblingsInTx(ctx context.Context, q *db.Queries, stepTask db.AgentTaskQueue) (db.AgentTaskQueue, []db.AgentTaskQueue, error) {
	if stepTask.Status != "queued" || !stepTask.IssueID.Valid || !stepTask.AgentID.Valid || !isStepTask(stepTask) {
		return stepTask, nil, nil
	}
	cancelled, err := q.CancelQueuedCommentSiblingsForStepTask(ctx, stepTask.ID)
	if err != nil {
		return stepTask, nil, fmt.Errorf("cancel queued comment siblings: %w", err)
	}
	if len(cancelled) == 0 {
		return stepTask, nil, nil
	}
	if err := SettleTerminalTaskState(ctx, q, cancelled...); err != nil {
		return stepTask, nil, err
	}
	var absorbed []pgtype.UUID
	for _, c := range cancelled {
		if c.TriggerCommentID.Valid {
			absorbed = append(absorbed, c.TriggerCommentID)
		}
		for _, cid := range c.CoalescedCommentIds {
			if cid.Valid {
				absorbed = append(absorbed, cid)
			}
		}
	}
	if len(absorbed) > 0 {
		updated, err := q.AppendCoalescedCommentsToTask(ctx, db.AppendCoalescedCommentsToTaskParams{
			TaskID:     stepTask.ID,
			CommentIds: absorbed,
		})
		if err != nil {
			return stepTask, nil, fmt.Errorf("append absorbed comments to step task: %w", err)
		}
		stepTask = updated
	}
	return stepTask, cancelled, nil
}

// CancelQueuedPriorAssigneeRunsInTx cancels the still-queued assignment-level
// runs of the agent that owned the issue before a reassignment (CHE-12369), in
// the caller's transaction. A queued run of the previous owner is a slot nobody
// wants any more: it would start, read an issue it no longer owns, and burn a
// runtime slot. Only prevAssigneeType "agent" is handled.
//
// What it never touches: a dispatched or running run (work in flight), a run
// for the new owner (including a squad's leader), a run that carries a wakeup
// or a person's comment, and any run when the issue is back with the previous
// agent by the time the statement runs. The returned func publishes the
// cancellations and runs after commit.
func (s *TaskService) CancelQueuedPriorAssigneeRunsInTx(ctx context.Context, q *db.Queries, issue db.Issue, prevAssigneeType string, prevAssigneeID pgtype.UUID) (afterCommit func(), err error) {
	if prevAssigneeType != "agent" || !prevAssigneeID.Valid {
		return nil, nil
	}
	if newAgent, ok := s.runOwnerAgent(ctx, q, issue); !ok || newAgent == prevAssigneeID {
		// The new owner is the previous agent, or its agent cannot be told (a
		// squad that no longer resolves): leave every run alone.
		return nil, nil
	}
	cancelled, err := q.CancelQueuedPriorAssigneeTasks(ctx, db.CancelQueuedPriorAssigneeTasksParams{IssueID: issue.ID, AgentID: prevAssigneeID})
	if err != nil {
		return nil, fmt.Errorf("cancel queued prior assignee runs: %w", err)
	}
	for _, task := range cancelled {
		if err := q.MarkPiTaskProcessCleanupPending(ctx, task.ID); err != nil {
			return nil, fmt.Errorf("mark cancelled runtime cleanup pending: %w", err)
		}
	}
	if err := SettleTerminalTaskState(ctx, q, cancelled...); err != nil {
		return nil, err
	}
	if len(cancelled) == 0 {
		return nil, nil
	}
	after := s.afterCommit()
	return func() {
		for _, task := range cancelled {
			slog.Info("task cancelled: issue reassigned", "task_id", util.UUIDToString(task.ID), "issue_id", util.UUIDToString(task.IssueID))
			after.captureTaskCancelled(ctx, task)
			after.ReconcileAgentStatus(ctx, task.AgentID)
			after.broadcastTaskEvent(ctx, protocol.EventTaskCancelled, task)
			after.NotifyTaskFinished(task)
		}
	}, nil
}

// CancelQueuedPriorAssigneeRuns is CancelQueuedPriorAssigneeRunsInTx for a
// writer that has already committed the reassignment: the cancellation gets its
// own transaction. A failure is logged and never fails the reassignment.
func (s *TaskService) CancelQueuedPriorAssigneeRuns(ctx context.Context, issue db.Issue, prevAssigneeType string, prevAssigneeID pgtype.UUID) {
	var after func()
	if err := s.runInTx(ctx, func(qtx *db.Queries) (err error) {
		after, err = s.CancelQueuedPriorAssigneeRunsInTx(ctx, qtx, issue, prevAssigneeType, prevAssigneeID)
		return err
	}); err != nil {
		slog.Warn("workflow: cancel queued prior assignee runs failed", "issue_id", util.UUIDToString(issue.ID), "error", err)
		return
	}
	if after != nil {
		after()
	}
}

// runOwnerAgent is the agent whose runs belong to the issue's current owner: the
// assignee agent, or a squad's leader. ok is false for a member, no owner, or a
// squad that does not resolve.
func (s *TaskService) runOwnerAgent(ctx context.Context, q *db.Queries, issue db.Issue) (pgtype.UUID, bool) {
	if !issue.AssigneeID.Valid {
		return pgtype.UUID{}, true
	}
	switch issue.AssigneeType.String {
	case "agent":
		return issue.AssigneeID, true
	case "squad":
		squad, err := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return pgtype.UUID{}, false
		}
		return squad.LeaderID, true
	}
	// A member or any other owner runs nothing; no run of theirs to protect.
	return pgtype.UUID{}, true
}

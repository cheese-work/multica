package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// maxPreviewTriggerIssues caps a single preview request so a pathological
// selection cannot fan out into thousands of readiness probes.
const maxPreviewTriggerIssues = 500

// issueTriggerWriteProbe builds the probe the write paths feed to
// WillEnqueueRun. It enforces the same canInvokeAgent gate as preview and
// validateAssigneePair so promoting an issue out of backlog cannot start a
// private or restricted agent the caller is not allowed to invoke. The
// self-loop check needs the request's X-Task-ID header.
func (h *Handler) issueTriggerWriteProbe(r *http.Request, actorType, actorID, workspaceID string, issue db.Issue) service.IssueTriggerProbe {
	originatorUserID := h.invokeOriginatorFromRequest(r, actorType, actorID)
	return service.IssueTriggerProbe{
		CanResumeBlockedIssue: func(agent db.Agent) bool {
			return actorType == "member" && h.canInvokeAgent(r.Context(), agent, actorType, actorID, actorID, uuidToString(issue.WorkspaceID))
		},
		CanAccessAgent: func(agent db.Agent) bool {
			return h.canInvokeAgent(r.Context(), agent, actorType, actorID, originatorUserID, workspaceID)
		},
		IsSelfLoop: func(targetAgentID pgtype.UUID) bool {
			return h.isAgentRunningOnIssue(r, actorType, issue, targetAgentID)
		},
		SuppressActiveSelfAssignment: func(agentID pgtype.UUID) bool {
			suppress := h.shouldSuppressActiveSelfAssignment(r.Context(), actorType, actorID, issue.ID, agentID)
			if suppress {
				slog.Info("suppressing duplicate self-assignment enqueue",
					"issue_id", uuidToString(issue.ID),
					"agent_id", uuidToString(agentID),
				)
			}
			return suppress
		},
	}
}

// issueTriggerPreviewProbe mirrors the real write-time gates for the read-only
// preview: the private-agent gate (so preview never leaks a private agent's
// readiness to a member who cannot see it — matching validateAssigneePair /
// canEnqueueSquadLeader) and the same self-loop guard.
func (h *Handler) issueTriggerPreviewProbe(r *http.Request, actorType, actorID, workspaceID string, issue db.Issue) service.IssueTriggerProbe {
	originatorUserID := h.invokeOriginatorFromRequest(r, actorType, actorID)
	return service.IssueTriggerProbe{
		CanResumeBlockedIssue: func(agent db.Agent) bool {
			return actorType == "member" && h.canInvokeAgent(r.Context(), agent, actorType, actorID, actorID, workspaceID)
		},
		CanAccessAgent: func(agent db.Agent) bool {
			return h.canInvokeAgent(r.Context(), agent, actorType, actorID, originatorUserID, workspaceID)
		},
		IsSelfLoop: func(targetAgentID pgtype.UUID) bool {
			return h.isAgentRunningOnIssue(r, actorType, issue, targetAgentID)
		},
		SuppressActiveSelfAssignment: func(agentID pgtype.UUID) bool {
			return h.shouldSuppressActiveSelfAssignment(r.Context(), actorType, actorID, issue.ID, agentID)
		},
	}
}

// shouldSuppressActiveSelfAssignment prevents a trusted task-scoped agent
// actor from creating another run for the target pair merely to claim issue
// ownership. It intentionally checks the TARGET pair, not whether the actor is
// busy anywhere: cross-issue self handoffs are a supported workflow and must
// still enqueue when the target has no active run. Query errors fail closed
// against the external enqueue side effect while leaving the ownership write
// itself intact. The API still returns success for that ownership write; only
// the server log exposes the failed advisory lookup, because enqueue is the
// optional side effect and suppressing it is safer than risking duplicate work.
func (h *Handler) shouldSuppressActiveSelfAssignment(ctx context.Context, actorType, actorID string, issueID, targetAgentID pgtype.UUID) bool {
	if actorType != "agent" || actorID == "" || actorID != uuidToString(targetAgentID) {
		return false
	}
	active, err := h.Queries.HasActiveTaskForIssueAndAgent(ctx, db.HasActiveTaskForIssueAndAgentParams{IssueID: issueID, AgentID: targetAgentID})
	return active || err != nil
}

// logDeclinedIssueRun records why an issue write that could have started a run
// did not (#10845). The precise cause goes to server logs, not the write
// response (see admission.go). Parking an assignment in backlog is routine, so
// it logs at debug.
func logDeclinedIssueRun(ctx context.Context, issue db.Issue, trigger service.IssueRunTrigger) {
	if trigger.DeclineReason == "" {
		return
	}
	level := slog.LevelInfo
	if trigger.DeclineReason == ReasonDeferred {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "issue write did not start a run",
		"issue_id", uuidToString(issue.ID),
		"assignee_type", issue.AssigneeType.String,
		"assignee_id", uuidToString(issue.AssigneeID),
		"reason", trigger.DeclineReason,
	)
}

// IssueRunOutcome tells the caller of an issue write what happened to the run
// it could have started (#10845). It has the shape of CommentTriggerOutcome:
// target_id is the assignee the issue names (the squad id for a squad) and
// reason_code a stable dispatch code. Like trigger_outcomes it goes to the
// caller only, never into the issue:updated broadcast.
type IssueRunOutcome struct {
	TargetType string             `json:"target_type"` // "agent" | "squad"
	TargetID   string             `json:"target_id"`
	Status     DispatchStatus     `json:"status"` // queued | coalesced | deferred | blocked
	ReasonCode DispatchReasonCode `json:"reason_code"`
}

// resolveIssueRunCtx starts the run an issue write decided on and reports the
// result. willRun is the predicate's decision before suppress_run; a write
// that could not have started a run (no reason either) reports nothing. It runs
// under the context the run starts under, which carries the workflow handoff
// intent and the status handoff comments.
//
// When the caller cannot invoke the assigned agent (for example, promoting a
// backlog issue assigned to someone else's private agent), the write probe
// declines the run. The caller then gets invocation_not_allowed whatever the
// underlying cause, so the response never reveals the agent's readiness, and
// the issue gets a system notice so the status change is not read as a run
// that silently failed to start.
// started reports whether an executable run now carries the write (see
// dispatchIssueRunOutcome); it is true even when the caller gets no outcome.
func (h *Handler) resolveIssueRunCtx(dispatchCtx context.Context, r *http.Request, issue db.Issue, trigger service.IssueRunTrigger, willRun, suppressRun bool, actorType, actorID, workspaceID, handoffNote string) (outcome *IssueRunOutcome, started bool) {
	if issue.AssigneeType.String != "agent" && issue.AssigneeType.String != "squad" {
		return nil, false
	}
	var status DispatchStatus
	var reason DispatchReasonCode
	switch {
	case willRun && suppressRun:
		status, reason = DispatchDeferred, ReasonRunSuppressed
		// Otherwise the dependency rule starts on its next pass the run this
		// write declined.
		if err := h.Queries.DismissIssueBlockerRelease(r.Context(), issue.ID); err != nil {
			slog.Warn("dismiss blocker release failed", "issue_id", uuidToString(issue.ID), "error", err)
		}
	case willRun:
		status, reason, started = h.dispatchIssueRunOutcome(dispatchCtx, issue, trigger, actorType, actorID, handoffNote)
		if reason == ReasonInvocationNotAllowed {
			if err := h.Queries.DismissIssueBlockerRelease(r.Context(), issue.ID); err != nil {
				slog.Warn("dismiss blocker release failed", "issue_id", uuidToString(issue.ID), "error", err)
			}
		}
	case trigger.DeclineReason != "":
		status, reason = declinedRunStatus(trigger.DeclineReason), trigger.DeclineReason
		if trigger.DeclineReason == ReasonInvocationNotAllowed {
			if err := h.Queries.DismissIssueBlockerRelease(r.Context(), issue.ID); err != nil {
				slog.Warn("dismiss blocker release failed", "issue_id", uuidToString(issue.ID), "error", err)
			}
		}
	default:
		return nil, false
	}
	if reason == ReasonInvocationNotAllowed && !suppressRun {
		h.noteTriggerFailure(r.Context(), issue, issueRunInvocationDeniedNotice, pgtype.UUID{})
	}
	if !h.callerCanInvokeIssueAssignee(r, issue, actorType, actorID, workspaceID) {
		status, reason = DispatchBlocked, ReasonInvocationNotAllowed
	}
	return &IssueRunOutcome{
		TargetType: issue.AssigneeType.String,
		TargetID:   uuidToString(issue.AssigneeID),
		Status:     status,
		ReasonCode: reason,
	}, started
}

// issueRunInvocationDeniedNotice names neither the mover nor the agent's access
// settings, so every member who can read the issue may see it.
const issueRunInvocationDeniedNotice = "This change did not start the assignee: whoever made it is not allowed to invoke it, and it will not start on its own when blockers finish. Someone allowed to invoke it can start it, for example by mentioning it in a comment."

// declinedRunStatus maps a decline reason to its status, matching the comment
// path: a run already pending or active covers the write, backlog parks it,
// and anything else is blocked.
func declinedRunStatus(reason DispatchReasonCode) DispatchStatus {
	switch reason {
	case ReasonCoalesced:
		return DispatchCoalesced
	case ReasonDeferred, ReasonAlreadyActive:
		return DispatchDeferred
	}
	return DispatchBlocked
}

// callerCanInvokeIssueAssignee applies the preview probe's gate to the agent
// that runs: the assignee, or a squad's leader. A target that no longer
// resolves has no readiness to expose.
func (h *Handler) callerCanInvokeIssueAssignee(r *http.Request, issue db.Issue, actorType, actorID, workspaceID string) bool {
	agentID := issue.AssigneeID
	if issue.AssigneeType.String == "squad" {
		squad, err := h.Queries.GetSquadInWorkspace(r.Context(), db.GetSquadInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return true
		}
		agentID = squad.LeaderID
	}
	agent, err := h.Queries.GetAgent(r.Context(), agentID)
	if err != nil {
		return true
	}
	// A failed lookup counts as not-a-member, as in canInvokeAgent.
	allowed, _ := h.invokeAgentDecision(r.Context(), agent, actorType, actorID, h.invokeOriginatorFromRequest(r, actorType, actorID), workspaceID)
	return allowed
}

// dispatchIssueRun is dispatchIssueRunOutcome for callers that only need to
// know whether an executable run now carries the write.
func (h *Handler) dispatchIssueRun(ctx context.Context, issue db.Issue, trigger service.IssueRunTrigger, actorType, actorID, handoffNote string) (started bool) {
	_, _, started = h.dispatchIssueRunOutcome(ctx, issue, trigger, actorType, actorID, handoffNote)
	return started
}

// dispatchIssueRun executes the enqueue side effect for a decision produced by
// WillEnqueueRun and reports what happened. handoffNote is a legacy API input
// retained for installed clients and travels only with a run that actually
// starts. The squad path still flows through enqueueSquadLeaderTask so the
// leader access gate and pending dedup stay in one place.
//
// started reports whether an executable run now carries the write: a run it
// started, or an unstarted one that held the slot.
func (h *Handler) dispatchIssueRunOutcome(ctx context.Context, issue db.Issue, trigger service.IssueRunTrigger, actorType, actorID, handoffNote string) (status DispatchStatus, reason DispatchReasonCode, started bool) {
	intentID := handoffIntentFrom(ctx)
	if trigger.BlockedEntry {
		lastTask, skip, err := h.TaskService.SkipBlockedDispatch(ctx, issue, trigger.AgentID, actorType)
		if err != nil {
			slog.Warn("blocked dispatch comparison failed; starting run", "issue_id", uuidToString(issue.ID), "error", err)
		} else if skip {
			h.TaskService.RecordBlockedDispatchSkipped(ctx, issue, lastTask, actorType, actorID)
			h.skipHandoffIntent(ctx, intentID, "blocked_unchanged_inputs")
			return DispatchDeferred, ReasonDeferred, false
		}
	}
	// Checked here as well as at the queue door so the activity names the actor
	// whose status move or assignment was refused; the door has no actor.
	var notConfirmed *service.StopNotConfirmedError
	if err := service.StopGate(ctx, h.Queries, issue.ID); errors.As(err, &notConfirmed) {
		h.recordStopNotConfirmed(ctx, issue, actorType, actorID, notConfirmed)
		h.skipHandoffIntent(ctx, intentID, "stop_not_confirmed")
		return DispatchBlocked, ReasonAlreadyActive, false
	}
	if trigger.BlockedEntry {
		skip, after := h.blockedEntryOnDispatch(ctx, issue, trigger.AgentID, intentID)
		if skip {
			return DispatchDeferred, ReasonDeferred, false
		}
		if after != nil {
			defer func() { after(started) }()
		}
	}
	if entersAutoCloseStep(issue.Status) {
		closed, after := h.autoCloseOnEntry(ctx, issue, intentID)
		if closed {
			return DispatchDeferred, ReasonDeferred, false
		}
		if after != nil {
			defer func() { after(started, trigger.AgentID) }()
		}
	}
	if reason := h.skipRedundantRoutingDispatch(ctx, issue, trigger.AgentID, intentID); reason != "" {
		return DispatchDeferred, ReasonDeferred, false
	}
	if intentID.Valid {
		intent, err := h.dispatchHandoffIntent(ctx, intentID)
		if err != nil {
			// The intent stays pending: the run is still owed, and the recovery
			// sweep (CHE-2299 S1c) finds it.
			slog.Error("dispatch handoff intent failed", "issue_id", uuidToString(issue.ID), "intent_id", uuidToString(intentID), "error", err)
			return DispatchBlocked, ReasonInternalError, false
		}
		started = intent.State == handoffDispatched
		if started {
			return DispatchQueued, ReasonQueued, true
		}
		return DispatchDeferred, ReasonDeferred, false
	}
	switch trigger.AssigneeType {
	case "agent":
		// The member who performed this assign/promote is the accountable human
		// for the run (MUL-4302 §4). An agent actor is not a human, so only a
		// member actor is threaded; otherwise attribution falls back to the chain.
		_, err := h.TaskService.EnqueueTaskForIssueWithHandoff(ctx, issue, handoffNote, memberActorUserID(actorType, actorID))
		if err == nil {
			return DispatchQueued, ReasonQueued, true
		}
		if errors.Is(err, service.ErrDuplicatePendingTask) {
			// A sibling run holds the slot. It delivers this write only if it
			// is queued and is the assignment-level run for the step the issue
			// is in now; see HasQueuedRunCarryingIssueWrite.
			status, reason := issueEnqueueFailure(issue, issue.AssigneeID, err)
			return status, reason, h.queuedRunCarriesWrite(ctx, issue, trigger.AgentID)
		}
		// Anything else is a real enqueue failure that was previously
		// discarded silently (CHE-486).
		status, reason := issueEnqueueFailure(issue, issue.AssigneeID, err)
		return status, reason, false
	case "squad":
		// Delivery only when the leader's run was queued.
		if h.enqueueSquadLeaderTaskOutcome(ctx, issue, pgtype.UUID{}, actorType, actorID, handoffNote, trigger.WorkflowHandoff) == squadEnqueueLeader {
			return DispatchQueued, ReasonQueued, true
		}
		return DispatchBlocked, ReasonTargetUnavailable, false
	}
	return DispatchBlocked, ReasonTargetUnavailable, false
}

// withIssueWriteTaint reads the taint of the task making this assignment or
// handoff and puts it on the write's context. updateIssueStoppingWakeups gives
// it to every run pending on the issue in the same transaction as the write, so
// no claim can read the committed write and miss it. If the requesting task's
// taint cannot be read, the write does not happen.
func (h *Handler) withIssueWriteTaint(w http.ResponseWriter, r *http.Request, ctx context.Context) (context.Context, bool) {
	taint, err := service.ActingTaskTaint(h.actingTaskContext(r), h.Queries)
	if err != nil {
		slog.Error("could not read requesting task taint", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to update issue")
		return ctx, false
	}
	if len(taint) == 0 {
		return ctx, true
	}
	return context.WithValue(ctx, issueWriteTaintKey{}, taint), true
}

type issueWriteTaintKey struct{}

type issueWriteExternalReadKey struct{}

// withIssueWriteExternalRead puts the external_read mark of the task making a
// description write on the write's context, so the description stores it in
// the same transaction (CHE-2216 plan 3.7). If the requesting task cannot be
// read, the write does not happen.
func (h *Handler) withIssueWriteExternalRead(w http.ResponseWriter, r *http.Request, ctx context.Context) (context.Context, bool) {
	actor, ok, err := service.ActingTask(h.actingTaskContext(r), h.Queries)
	if err != nil {
		slog.Error("could not read requesting task", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to update issue")
		return ctx, false
	}
	if !ok || !(actor.ExternalRead || len(actor.TaintIds) > 0) {
		return ctx, true
	}
	return context.WithValue(ctx, issueWriteExternalReadKey{}, true), true
}

func issueWriteTaint(ctx context.Context) []string {
	taint, _ := ctx.Value(issueWriteTaintKey{}).([]string)
	return taint
}

// queuedRunCarriesWrite reports whether a queued run of the agent can stand in
// for the run a write lost to the pending-task unique index.
func (h *Handler) queuedRunCarriesWrite(ctx context.Context, issue db.Issue, agentID pgtype.UUID) bool {
	stepHandsOff := false
	if def, _, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID); err == nil && def != nil {
		step, ok := def.Step(issue.Status)
		stepHandsOff = ok && step.HandsOff()
	}
	head := h.TaskService.ResolveIssueReviewSHAParam(ctx, issue.ID)
	// A tainted writer passes its taint to the run that stands in for it.
	// Fail closed: if the writer's taint cannot be read, nothing carries it.
	taint, err := service.ActingTaskTaint(ctx, h.Queries)
	if err != nil {
		return false
	}
	if len(taint) > 0 {
		n, err := h.taintQueuedRunCarryingWrite(ctx, db.TaintQueuedRunCarryingIssueWriteParams{
			TaintIds:     taint,
			IssueID:      issue.ID,
			AgentID:      agentID,
			HeadSha:      head,
			StepHandsOff: stepHandsOff,
			Step:         issue.Status,
		})
		return err == nil && n > 0
	}
	carries, err := h.Queries.HasQueuedRunCarryingIssueWrite(ctx, db.HasQueuedRunCarryingIssueWriteParams{
		IssueID:      issue.ID,
		AgentID:      agentID,
		HeadSha:      head,
		StepHandsOff: stepHandsOff,
		Step:         issue.Status,
	})
	return err == nil && carries
}

// underIssueLock runs fn in one transaction that holds the issue row lock
// first. A write to a run's taint-bearing columns fires the run's taint
// trigger, which locks the issue; every other path that touches the runs of an
// issue takes the issue first, so such a write takes it first too. A missing
// issue (a chat run has none) is tolerated: the trigger does not lock then.
func (h *Handler) underIssueLock(ctx context.Context, issueID pgtype.UUID, fn func(q *db.Queries) error) error {
	if h.TxStarter == nil {
		return errors.New("transaction starter is not configured")
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	qtx := h.Queries.WithTx(tx)
	if _, err := qtx.LockIssueRunBudget(ctx, issueID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := fn(qtx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// taintQueuedRunCarryingWrite updates the queued run under the issue lock.
func (h *Handler) taintQueuedRunCarryingWrite(ctx context.Context, arg db.TaintQueuedRunCarryingIssueWriteParams) (n int64, err error) {
	err = h.underIssueLock(ctx, arg.IssueID, func(q *db.Queries) error {
		n, err = q.TaintQueuedRunCarryingIssueWrite(ctx, arg)
		return err
	})
	return n, err
}

// issueEnqueueFailure types an enqueue error on the issue write path. A
// pending task that won the slot already covers the write; the service logs
// that coalesce at debug. Anything else is logged here.
func issueEnqueueFailure(issue db.Issue, agentID pgtype.UUID, err error) (DispatchStatus, DispatchReasonCode) {
	if errors.Is(err, service.ErrDuplicatePendingTask) {
		return DispatchCoalesced, ReasonCoalesced
	}
	log := slog.Default()
	if issue.AssigneeType.String == "squad" {
		log = log.With("squad_id", uuidToString(issue.AssigneeID))
	}
	log.Warn("issue write: run enqueue failed",
		"issue_id", uuidToString(issue.ID),
		"agent_id", uuidToString(agentID),
		"error", err,
	)
	if errors.Is(err, service.ErrIssueInTriage) {
		return DispatchBlocked, ReasonIssueInTriage
	}
	return DispatchBlocked, commentEnqueueFailureReason(err)
}

// memberActorUserID returns the acting member's user id as a pgtype.UUID when the
// actor is a member, and an invalid UUID otherwise (an agent actor id is not a
// human and must never become an accountable human). Used to thread the
// assign/promote actor into the attribution resolver (MUL-4302 §4).
func memberActorUserID(actorType, actorID string) pgtype.UUID {
	if actorType != "member" {
		return pgtype.UUID{}
	}
	uid, err := util.ParseUUID(actorID)
	if err != nil {
		return pgtype.UUID{}
	}
	return uid
}

// IssueTriggerPreviewRequest asks "if I apply this assignee and/or status to
// these issues (or create one), which runs will start". All fields are
// optional; a nil prospective field means "leave unchanged".
type IssueTriggerPreviewRequest struct {
	// IssueIDs are existing issues to evaluate (single assign, single status,
	// or a batch). Empty with IsCreate=true evaluates a candidate new issue.
	IssueIDs []string `json:"issue_ids"`
	// IsCreate previews a not-yet-persisted issue from AssigneeType/ID/Status.
	IsCreate     bool    `json:"is_create"`
	AssigneeType *string `json:"assignee_type"`
	AssigneeID   *string `json:"assignee_id"`
	Status       *string `json:"status"`
	// ProjectID places a create preview in a project, so its workflow's
	// starting status and starting-step handoff apply. (MUL-7420)
	ProjectID *string `json:"project_id,omitempty"`
}

// IssueTriggerPreviewItem is one issue that WILL start a run under the
// prospective write. AgentID is the runnable agent (squad leader for squads).
type IssueTriggerPreviewItem struct {
	IssueID string `json:"issue_id"`
	AgentID string `json:"agent_id"`
	Source  string `json:"source"`
}

// IssueTriggerPreviewResponse lists every issue that will enqueue plus a total
// the UI can show directly ("将启动 N 个"). Issues that will NOT start a run are
// simply absent, so total_count == len(triggers).
type IssueTriggerPreviewResponse struct {
	Triggers   []IssueTriggerPreviewItem `json:"triggers"`
	TotalCount int                       `json:"total_count"`
}

// PreviewIssueTrigger dry-runs WillEnqueueRun for a prospective issue write and
// returns the runs that would start, without any side effect. It is the single
// authority the four entry points (create / single assign / single status /
// batch) consult so the frontend never re-implements the enqueue rule
// (MUL-3375). Mirrors PreviewCommentTriggers.
func (h *Handler) PreviewIssueTrigger(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	workspaceID := h.resolveWorkspaceID(r)
	if workspaceID == "" {
		writeError(w, http.StatusBadRequest, "workspace is required")
		return
	}

	var req IssueTriggerPreviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.IssueIDs) > maxPreviewTriggerIssues {
		writeError(w, http.StatusBadRequest, "too many issue_ids")
		return
	}
	// MUL-8472: an issue or project the caller cannot see previews like an
	// unknown one.
	hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}

	// Resolve the prospective assignee once — a malformed id is a deterministic
	// 400, never a silent miscount.
	var (
		newAssigneeType pgtype.Text
		newAssigneeID   pgtype.UUID
		hasNewAssignee  bool
	)
	if req.AssigneeType != nil && *req.AssigneeType != "" && req.AssigneeID != nil && *req.AssigneeID != "" {
		id, parseOK := parseUUIDOrBadRequest(w, *req.AssigneeID, "assignee_id")
		if !parseOK {
			return
		}
		newAssigneeType = pgtype.Text{String: *req.AssigneeType, Valid: true}
		newAssigneeID = id
		hasNewAssignee = true
	}

	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	resp := IssueTriggerPreviewResponse{Triggers: make([]IssueTriggerPreviewItem, 0)}

	appendTrigger := func(issue db.Issue, in service.IssueTriggerInput) {
		probe := h.issueTriggerPreviewProbe(r, actorType, actorID, workspaceID, issue)
		if trigger, ok := h.IssueService.WillEnqueueRun(r.Context(), in, probe); ok {
			resp.Triggers = append(resp.Triggers, IssueTriggerPreviewItem{
				IssueID: uuidToString(trigger.IssueID),
				AgentID: uuidToString(trigger.AgentID),
				Source:  string(trigger.Source),
			})
		}
	}

	if req.IsCreate {
		wsUUID, err := util.ParseUUID(workspaceID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid workspace")
			return
		}
		status := "todo"
		if req.Status != nil && *req.Status != "" {
			status = *req.Status
		}
		candidate := db.Issue{
			WorkspaceID:  wsUUID,
			Status:       status,
			AssigneeType: newAssigneeType,
			AssigneeID:   newAssigneeID,
		}
		// Mirror CreateIssue's workflow handling: the starting column's
		// handoff when no assignee was picked. (MUL-7420)
		if req.ProjectID != nil && *req.ProjectID != "" {
			if projectUUID, err := util.ParseUUID(*req.ProjectID); err == nil && hidden.CanSeeProject(projectUUID) {
				if def, project, err := issueworkflow.ForProject(r.Context(), h.Queries, wsUUID, projectUUID); err == nil && def != nil {
					if step, ok := def.Step(candidate.Status); ok && step.HandsOff() && !hasNewAssignee {
						humans, err := h.workflowHumans(r.Context(), h.Queries, step, project, wsUUID, previewRequester(actorType, actorID), workflowSubject{})
						if err != nil {
							writeError(w, http.StatusInternalServerError, "failed to resolve workflow handler")
							return
						}
						if t, id, ok := issueworkflow.ResolveHandler(step, project, actorType, parseUUID(actorID), humans); ok {
							candidate.AssigneeType = pgtype.Text{String: t, Valid: true}
							candidate.AssigneeID = id
						}
					}
				}
			}
		}
		appendTrigger(candidate, service.IssueTriggerInput{Issue: candidate, IsCreate: true})
		resp.TotalCount = len(resp.Triggers)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	for _, rawID := range req.IssueIDs {
		issueUUID, err := util.ParseUUID(rawID)
		if err != nil {
			continue // malformed id contributes no trigger; deterministic
		}
		loaded, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{
			ID:          issueUUID,
			WorkspaceID: parseUUID(workspaceID),
		})
		if err != nil || !hidden.CanSeeProject(loaded.ProjectID) {
			continue // cross-workspace / unknown / hidden id contributes no trigger
		}

		post := loaded
		in := service.IssueTriggerInput{PrevStatus: loaded.Status}
		if hasNewAssignee {
			post.AssigneeType = newAssigneeType
			post.AssigneeID = newAssigneeID
			in.AssigneeChanged = loaded.AssigneeType.String != newAssigneeType.String ||
				uuidToString(loaded.AssigneeID) != uuidToString(newAssigneeID)
		}
		if req.Status != nil && *req.Status != "" {
			post.Status = *req.Status
			in.StatusChanged = loaded.Status != *req.Status
			// A status that enters a workflow handoff step reassigns the
			// issue, exactly as UpdateIssue will. (MUL-7420)
			if !hasNewAssignee {
				params := db.UpdateIssueParams{
					ProjectID:    loaded.ProjectID,
					Status:       pgtype.Text{String: *req.Status, Valid: true},
					AssigneeType: loaded.AssigneeType,
					AssigneeID:   loaded.AssigneeID,
				}
				if hand, err := h.applyIssueWorkflow(r.Context(), h.Queries, loaded, &params, true, false, false, workflowCaller{}); err == nil && hand != nil {
					post.AssigneeType = params.AssigneeType
					post.AssigneeID = params.AssigneeID
					in.AssigneeChanged = true
					in.EnteredHandoffStep = true
				}
			}
		}
		in.Issue = post
		appendTrigger(post, in)
	}

	resp.TotalCount = len(resp.Triggers)
	writeJSON(w, http.StatusOK, resp)
}

// recordStopNotConfirmed leaves the reason a run did not start where people
// read the issue: the gate is closed until the old run's daemon acks.
func (h *Handler) recordStopNotConfirmed(ctx context.Context, issue db.Issue, actorType, actorID string, e *service.StopNotConfirmedError) {
	h.recordIssueActivity(ctx, issue.WorkspaceID, issue.ID, actorType, actorID, "stop_not_confirmed",
		map[string]string{"message": e.Error(), "task_id": uuidToString(e.TaskID)})
}

// recordIssueActivity writes one timeline entry on the issue and publishes it.
func (h *Handler) recordIssueActivity(ctx context.Context, workspaceID, issueID pgtype.UUID, actorType, actorID, action string, detail map[string]string) {
	details, _ := json.Marshal(detail)
	activity, err := h.Queries.CreateActivity(ctx, db.CreateActivityParams{
		ID:          dbid.NewV7(),
		WorkspaceID: workspaceID,
		IssueID:     issueID,
		ActorType:   strToText(actorType),
		ActorID:     optionalActorUUID(actorID),
		Action:      action,
		Details:     details,
	})
	if err != nil {
		slog.Warn("record issue activity failed", "err", err, "action", action, "issue_id", uuidToString(issueID))
		return
	}
	h.publish(protocol.EventActivityCreated, uuidToString(workspaceID), actorType, actorID, map[string]any{
		"issue_id": uuidToString(issueID),
		"entry": map[string]any{
			"type": "activity", "id": uuidToString(activity.ID), "action": activity.Action,
			"actor_type": actorType, "actor_id": actorID, "details": json.RawMessage(details),
			"created_at": timestampToString(activity.CreatedAt),
		},
	})
}

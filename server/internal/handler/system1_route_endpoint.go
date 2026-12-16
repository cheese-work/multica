package handler

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"log/slog"
	"net/http"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-4551 (S3 of CHE-4439): POST /api/issues/{id}/route moves an issue's
// status, records why, and writes the System 1 route label in one transaction.
// CHE-4552 (S4): an explicit owner (owner_type + owner_id) replaces the
// workflow's handler, and a route may keep the status and change only the owner.

const routeReasonMaxChars = 500

type routeIssueRequest struct {
	Status           string   `json:"status"`
	OwnerType        string   `json:"owner_type"`
	OwnerID          string   `json:"owner_id"`
	Reason           string   `json:"reason"`
	Confidence       *float64 `json:"confidence"`
	ExpectedRevision *int64   `json:"expected_revision"`
	SuppressRun      bool     `json:"suppress_run"`
	// HandoffAssignee hands this move to the named assignee instead of the
	// step's handler. Not with owner_type and owner_id. (CHE-5487)
	HandoffAssignee *HandoffAssigneeRequest `json:"handoff_assignee,omitempty"`
	// KeepForStep keeps HandoffAssignee for the target step on this issue.
	// Needs HandoffAssignee. (CHE-5490)
	KeepForStep bool `json:"keep_for_step,omitempty"`
	// StopPreviousAssigneeRuns cancels the previous assignee's unfinished runs
	// when this move changes the assignee. Omitted means true; an explicit
	// false keeps them. (CHE-12534)
	StopPreviousAssigneeRuns *bool `json:"stop_previous_assignee_runs,omitempty"`
}

type routeRunOutcome struct {
	Started bool   `json:"started"`
	Refused string `json:"refused,omitempty"`
	// StoppedRunIDs lists the previous assignee's runs this move cancelled.
	StoppedRunIDs []string `json:"stopped_run_ids,omitempty"`
}

// routeRefusal names the enqueue errors that leave the move and its label
// committed with no run. Any other enqueue error rolls the call back.
// errAgentNotInvocable is why an assigned agent got no run: the caller may not
// invoke it.
var errAgentNotInvocable = errors.New("agent run not admitted")

func routeRefusal(err error) (string, bool) {
	switch {
	case errors.Is(err, service.ErrDuplicatePendingTask):
		return "duplicate_pending_task", true
	case errors.Is(err, service.ErrRunBudgetExhausted):
		return "run_budget_exhausted", true
	case errors.Is(err, service.ErrStageQueueFull):
		return "stage_queue_full", true
	case errors.Is(err, service.ErrIssueInTriage):
		return "issue_in_triage", true
	case errors.Is(err, service.ErrIntakeHold):
		return "intake_hold", true
	case errors.Is(err, service.ErrAgentPaused):
		return "agent_paused", true
	case errors.Is(err, service.ErrRecoveryCaused):
		return "recovery_caused", true
	case errors.Is(err, errSquadLeaderNotAdmitted):
		return "squad_leader_not_admitted", true
	case errors.Is(err, errAgentNotInvocable):
		return "invocation_not_allowed", true
	}
	return "", false
}

// routeLockGapHook runs inside the write transaction before the issue row is
// locked, after the handler read its snapshot. A test lands a concurrent edit
// here.
var routeLockGapHook = func() {}

func (h *Handler) RouteIssue(w http.ResponseWriter, r *http.Request) {
	r = h.withWakeupActor(r)
	prev, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var req routeIssueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if n := utf8.RuneCountInString(req.Reason); req.Reason == "" || n > routeReasonMaxChars {
		writeError(w, http.StatusBadRequest, "reason must be 1 to 500 characters")
		return
	}
	if req.Confidence == nil || !(*req.Confidence >= 0 && *req.Confidence <= 1) {
		writeError(w, http.StatusBadRequest, "confidence is required and must be between 0 and 1")
		return
	}
	if req.Status == "" {
		writeError(w, http.StatusBadRequest, "status is required")
		return
	}
	statusKey, _, ok := h.resolveIssueStatusKeyKind(w, r, prev.WorkspaceID, req.Status)
	if !ok {
		return
	}
	ownerGiven := req.OwnerType != "" || req.OwnerID != ""
	owner := pgtype.UUID{}
	if ownerGiven {
		var ok bool
		if owner, ok = parseRouteOwner(w, req); !ok {
			return
		}
	}
	params := db.UpdateIssueParams{
		SourceTaskID:  h.wakeupSourceTaskID(r),
		ID:            prev.ID,
		Status:        pgtype.Text{String: statusKey, Valid: true},
		AssigneeType:  prev.AssigneeType,
		AssigneeID:    prev.AssigneeID,
		StartDate:     prev.StartDate,
		DueDate:       prev.DueDate,
		ParentIssueID: prev.ParentIssueID,
		ProjectID:     prev.ProjectID,
		Stage:         prev.Stage,
	}
	if ownerGiven {
		params.AssigneeType, params.AssigneeID = pgtype.Text{String: req.OwnerType, Valid: true}, owner
	}
	if req.ExpectedRevision != nil {
		if *req.ExpectedRevision < 1 {
			writeError(w, http.StatusBadRequest, "expected_revision must be a positive integer")
			return
		}
		if prev.Revision != *req.ExpectedRevision {
			writeRevisionConflict(w, "issue", prev.ID, *req.ExpectedRevision, prev.Revision)
			return
		}
		params.ExpectedRevision = pgtype.Int8{Int64: *req.ExpectedRevision, Valid: true}
	}
	if prev.TriageState.Valid {
		writeIssueInTriage(w, "status")
		return
	}

	workspaceID := uuidToString(prev.WorkspaceID)
	actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
	callerRun := h.agentRunOnIssue(r, actorType, prev)
	handoffAssignee, ok := parseHandoffAssignee(w, req.HandoffAssignee)
	if !ok {
		return
	}
	caller := workflowCaller{run: callerRun, agent: actorType == "agent", handoffAssignee: handoffAssignee, keepForStep: req.KeepForStep}
	handoff, workflowWrite, err := h.decideIssueWorkflow(r.Context(), prev, &params, true, ownerGiven, false, caller)
	if err != nil {
		if writeIssueWorkflowError(r.Context(), w, err) {
			return
		}
		slog.Error("route issue: resolve project workflow", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to resolve project workflow")
		return
	}
	// A project move can remap the status; the write below is what happened.
	statusKey = params.Status.String
	statusMoved := statusKey != prev.Status
	if !statusMoved && !routeOwnerChanges(prev, params) {
		writeErrorCode(w, http.StatusConflict, "status_unchanged", "the issue is already in "+statusKey+" with this owner")
		return
	}
	if workflowWrite != nil {
		workflowWrite.entry = entryWrite{actorType: actorType, actorID: actorID, human: actorType == "member" && !isMachineCredentialActor(r)}
		workflowWrite.stopPrevious = stopPreviousRequested(req.StopPreviousAssigneeRuns)
	}
	if ownerGiven || handoff != nil {
		if status, msg := h.validateAssigneePair(r.Context(), r, workspaceID, params.AssigneeType, params.AssigneeID); status != 0 {
			writeHandoffAssigneeRefusal(w, handoff, status, msg)
			return
		}
	}

	suppress, noStartReason := h.noStartForHandoff(r.Context(), callerRun, prev, params, handoff, req.SuppressRun)
	writeCtx, handed := withWakeupHandedTo(h.actingTaskContext(r), h.handedToAgentIfRun(r, actorType, actorID, prev, params, ownerGiven, handoff != nil, suppress))
	writeCtx = withBudgetActor(writeCtx, r)
	if ownerGiven || handoff != nil {
		if writeCtx, ok = h.withIssueWriteTaint(w, r, writeCtx); !ok {
			return
		}
	}
	release := func() {}
	if statusMoved {
		var ok bool
		if release, ok = h.beginRunBudgetMove(w, r, actorType, prev, statusKey); !ok {
			return
		}
	}
	defer release()

	trigger := statusTriggerFromRequest(r, actorType, actorID)
	trigger.Version = service.StatusTriggerVersion
	rec := &statusRecord{workspaceID: prev.WorkspaceID, trigger: trigger}
	if handoff != nil {
		rec.enterHandoff(handoff)
	}
	writeCtx = withStatusRecord(writeCtx, rec)

	next := prev
	next.AssigneeType, next.AssigneeID = params.AssigneeType, params.AssigneeID
	var overlay *service.PreparedRuntimeMCPOverlay
	if !suppress && (handoff != nil || ownerGiven) && params.AssigneeType.String == "agent" {
		next.Status = statusKey
		overlay = h.TaskService.PrepareIssueRunOverlay(writeCtx, next, memberActorUserID(actorType, actorID))
	}

	var (
		updated          db.Issue
		cancelledWakeups []db.AgentTaskQueue
		outcome          routeRunOutcome
		eventID          pgtype.UUID
		runAfter         func()
		cancelAfter      func()
		duplicateRun     bool
		runTrigger       service.IssueRunTrigger
	)
	err = h.runWithIssueStatusGuard(writeCtx, prev.WorkspaceID, statusKey, true, func(q *db.Queries) error {
		th := h.onQueries(q)
		var err error
		routeLockGapHook()
		// Lock order: the project first, then the issue row.
		if err := workflowWrite.lockProject(writeCtx, q); err != nil {
			return err
		}
		// Status is the only field this call owns. Take every other field from
		// the locked row so an edit that landed after the snapshot survives.
		locked, err := q.LockIssueForDescriptionUpdate(writeCtx, db.LockIssueForDescriptionUpdateParams{ID: prev.ID, WorkspaceID: prev.WorkspaceID})
		if err != nil {
			return err
		}
		keepLockedFields(&params, locked, handoff != nil || ownerGiven)
		// keepLockedFields already copied the untouched fields from the locked row;
		// an owner or handoff assignee is an intended write (workflowAssignee).
		if updated, _, cancelledWakeups, err = h.writeIssueLocked(writeCtx, q, prev.WorkspaceID, params, workflowWrite, nil, handoff != nil || ownerGiven); err != nil {
			return err
		}
		// The record spends its pre-assigned id; the status_changed row carries it.
		// An owner-only route moves no status, so it has no event.
		if statusMoved {
			if rec.activity == nil {
				return errors.New("route: the status write recorded no change")
			}
			eventID = rec.activity.ID
		}
		if statusMoved && actorType != "member" {
			if err := service.GrantRunBudgetStep(writeCtx, q, updated, prev.Status, dispatch.BudgetRecoveryCaller(writeCtx)); err != nil {
				return err
			}
		}
		assigneeChanged := prev.AssigneeType.String != updated.AssigneeType.String || uuidToString(prev.AssigneeID) != uuidToString(updated.AssigneeID)
		var willRun bool
		runTrigger, willRun = th.IssueService.WillEnqueueRun(writeCtx, service.IssueTriggerInput{
			Issue: updated, PrevStatus: prev.Status, AssigneeChanged: assigneeChanged || handoff != nil, StatusChanged: statusMoved, EnteredHandoffStep: handoff != nil,
		}, h.issueTriggerWriteProbe(r, actorType, actorID, uuidToString(updated.WorkspaceID), updated))
		if !willRun && !suppress && (handoff == nil || !handoff.suppressRun) && runTrigger.DeclineReason == dispatch.ReasonInvocationNotAllowed {
			if updated.AssigneeType.String == "squad" {
				outcome.Refused = "squad_leader_not_admitted"
			} else {
				outcome.Refused = "invocation_not_allowed"
			}
		}
		// The previous owner's still-queued runs go with the reassignment, whether
		// or not the new owner gets a run (CHE-12369).
		if assigneeChanged {
			if cancelAfter, err = th.TaskService.CancelQueuedPriorAssigneeRunsInTx(writeCtx, q, updated, prev.AssigneeType.String, prev.AssigneeID); err != nil {
				return err
			}
		}
		if willRun && !suppress && (handoff == nil || !handoff.suppressRun) {
			var notConfirmed *service.StopNotConfirmedError
			if err := service.StopGate(writeCtx, q, updated.ID); errors.As(err, &notConfirmed) {
				return err
			}
			// An agent step run is inserted by EnqueueIssueRunInTx, which a stale run
			// would block; only a squad stage handoff keeps its earlier runs.
			if runTrigger.AssigneeType == "agent" || !runTrigger.WorkflowHandoff {
				staleAfter, err := th.TaskService.CancelStaleStepRunsInTx(writeCtx, q, updated, runTrigger.AgentID)
				if err != nil {
					return err
				}
				cancelAfter = chainAfterCommit(cancelAfter, staleAfter)
			}
			if runTrigger.AssigneeType == "agent" && !th.canInvokeAssignedAgent(writeCtx, r, updated, actorType, actorID) {
				err = errAgentNotInvocable
			} else if runTrigger.AssigneeType == "agent" {
				_, runAfter, err = th.TaskService.EnqueueIssueRunInTx(writeCtx, q, updated, pgtype.UUID{}, memberActorUserID(actorType, actorID), overlay)
			} else if runTrigger.WorkflowHandoff {
				_, runAfter, err = th.enqueueWorkflowSquadLeaderRunAsInTx(writeCtx, q, updated, pgtype.UUID{}, actorType, actorID)
			} else {
				_, runAfter, err = th.enqueueSquadLeaderRunAsInTx(writeCtx, q, updated, pgtype.UUID{}, actorType, actorID)
			}
			duplicateRun = errors.Is(err, service.ErrDuplicatePendingTask)
			if refused, isRefusal := routeRefusal(err); isRefusal {
				outcome.Refused = refused
			} else if err != nil {
				return err
			}
		}
		detail := map[string]any{
			"from_status": prev.Status, "to_status": updated.Status,
			"reason": req.Reason, "confidence": *req.Confidence,
			"event_id": uuidToString(eventID),
		}
		if ownerGiven {
			detail["owner_type"], detail["owner_id"] = req.OwnerType, req.OwnerID
		}
		details, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		if _, err := q.CreateActivity(writeCtx, db.CreateActivityParams{
			ID: dbid.NewV7(), WorkspaceID: updated.WorkspaceID, IssueID: updated.ID,
			ActorType: strToText(actorType), ActorID: parseUUID(actorID), Action: "routed", Details: details,
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		var notConfirmed *service.StopNotConfirmedError
		switch {
		case writeAgentIssueStatusError(w, err) || writeWIPFullError(w, err) || writeIssueStatusRaceError(w, err) || writeIssueWorkflowError(r.Context(), w, err) || writeBudgetRebindingError(w, err):
		case errors.As(err, &notConfirmed):
			writeErrorCode(w, http.StatusConflict, "stop_not_confirmed", notConfirmed.Error())
		case errors.Is(err, pgx.ErrNoRows) && req.ExpectedRevision != nil:
			h.writeRouteRevisionConflict(w, r, prev, *req.ExpectedRevision)
		default:
			slog.Warn("route issue failed", append(logger.RequestAttrs(r), "error", err, "issue_id", uuidToString(prev.ID))...)
			writeError(w, http.StatusInternalServerError, "failed to route issue")
		}
		return
	}

	if err := h.advanceRunStep(r.Context(), callerRun, prev, updated, false); err != nil {
		slog.Error("route: run not stopped after failed workflow role write", append(logger.RequestAttrs(r), "error", err, "issue_id", uuidToString(prev.ID))...)
		writeErrorCode(w, http.StatusInternalServerError, "workflow_role_unrecorded", "the issue changed but the run's role evidence was not recorded and the run could not be stopped")
		return
	}
	h.advanceSourceTaskWakeupStep(r.Context(), callerRun, prev, updated)
	h.broadcastCancelledWakeups(r.Context(), prev.WorkspaceID, cancelledWakeups)
	// The new handler's run is already enqueued. A queued run of the previous
	// assignee's that is also the new handler's keeps standing for it.
	if updated.AssigneeType.String == "agent" && workflowWrite != nil {
		kept := workflowWrite.stopRuns[:0:0]
		for _, task := range workflowWrite.stopRuns {
			if task.AgentID != updated.AssigneeID {
				kept = append(kept, task)
			}
		}
		workflowWrite.stopRuns = kept
	}
	outcome.StoppedRunIDs = h.stopPreviousAssigneeRuns(r.Context(), workflowWrite, updated, actorType, actorID)
	var handoffDetails map[string]string
	if handoff != nil {
		reason := noStartReason
		if handoff.reviewHeadAnswered != nil {
			reason = "review_head_answered"
		}
		handoffDetails = workflowHandoffPayload(updated, handoff, h.workflowHandoffBrief(r.Context(), updated, handoff), runAfter != nil, reason)
		h.finishRecordedHandoff(r.Context(), rec, handoffDetails)
	}
	payload := map[string]any{
		"issue":            h.issueResponseWithCategory(r.Context(), updated),
		"assignee_changed": prev.AssigneeType.String != updated.AssigneeType.String || uuidToString(prev.AssigneeID) != uuidToString(updated.AssigneeID),
		"status_changed":   statusMoved,
		"prev_status":      prev.Status,
		"creator_type":     prev.CreatorType,
		"creator_id":       uuidToString(prev.CreatorID),
	}
	if handoffDetails != nil {
		payload["workflow_handoff"] = handoffDetails
	}
	if rec.activity != nil {
		payload["activity_id"] = uuidToString(rec.activity.ID)
	}
	h.publish(protocol.EventIssueUpdated, workspaceID, actorType, actorID, payload)
	h.publishRecordedStatusActivity(rec, actorType, actorID)
	if cancelAfter != nil {
		cancelAfter()
	}
	switch {
	case runAfter != nil:
		runAfter()
		outcome.Started = true
	case duplicateRun:
		outcome.Started = h.queuedRunCarriesWrite(r.Context(), updated, runTrigger.AgentID)
	}
	if outcome.Started {
		h.consumeHandedWakeups(r.Context(), updated.ID, handed)
	}
	if actorType == "member" {
		h.openRunBudgetWindowForMove(r.Context(), updated)
	}
	release()
	if updated.ParentIssueID.Valid || prev.ParentIssueID.Valid {
		h.processChildEvents(r.Context(), updated.ParentIssueID, prev.ParentIssueID)
	}

	resp := issueToResponse(updated, h.getIssuePrefix(r.Context(), updated.WorkspaceID))
	h.fillStatusCategory(r.Context(), updated.WorkspaceID, projectaccess.Hidden{}, &resp)
	h.newReadFilter(r).stubDescription(h, updated, &resp)
	writeJSON(w, http.StatusOK, map[string]any{
		"issue":          resp,
		"observation_id": "",
		"event_id":       util.UUIDToString(eventID),
		"run":            outcome,
	})
}

// keepLockedFields copies the fields a status route does not change from the
// locked row. A handoff or an explicit owner sets the assignee, so it keeps
// that choice.
func keepLockedFields(params *db.UpdateIssueParams, locked db.Issue, ownerSet bool) {
	if !ownerSet {
		params.AssigneeType, params.AssigneeID = locked.AssigneeType, locked.AssigneeID
	}
	params.StartDate, params.DueDate = locked.StartDate, locked.DueDate
	params.ParentIssueID, params.ProjectID, params.Stage = locked.ParentIssueID, locked.ProjectID, locked.Stage
}

func (h *Handler) writeRouteRevisionConflict(w http.ResponseWriter, r *http.Request, prev db.Issue, expected int64) {
	current, err := h.Queries.GetIssueInWorkspace(context.WithoutCancel(r.Context()), db.GetIssueInWorkspaceParams{ID: prev.ID, WorkspaceID: prev.WorkspaceID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to route issue")
		return
	}
	writeRevisionConflict(w, "issue", current.ID, expected, current.Revision)
}

// canInvokeAssignedAgent is the invoke gate for a run the move starts on the
// issue's agent assignee. A handoff validated the pair before the write; a move
// that starts a run without one (promotion out of backlog or blocked) did not,
// so the gate is judged here for every run, on the caller and its originator.
func (h *Handler) canInvokeAssignedAgent(ctx context.Context, r *http.Request, issue db.Issue, actorType, actorID string) bool {
	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return false
	}
	return h.canInvokeAgent(ctx, agent, actorType, actorID, h.invokeOriginatorFromRequest(r, actorType, actorID), uuidToString(issue.WorkspaceID))
}

// parseRouteOwner reads the explicit owner: a type and an id, always together.
// Whether the caller may assign to it is validateAssigneePair's call.
func parseRouteOwner(w http.ResponseWriter, req routeIssueRequest) (pgtype.UUID, bool) {
	if req.OwnerType == "" || req.OwnerID == "" {
		writeError(w, http.StatusBadRequest, "owner_type and owner_id must be provided together")
		return pgtype.UUID{}, false
	}
	switch req.OwnerType {
	case "agent", "squad", "member":
	default:
		writeError(w, http.StatusBadRequest, "owner_type must be agent, squad or member")
		return pgtype.UUID{}, false
	}
	id, err := util.ParseUUID(req.OwnerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "owner_id must be a UUID")
		return pgtype.UUID{}, false
	}
	return id, true
}

// routeOwnerChanges reports whether the write's owner differs from the issue's.
func routeOwnerChanges(prev db.Issue, params db.UpdateIssueParams) bool {
	return prev.AssigneeType.String != params.AssigneeType.String || prev.AssigneeID != params.AssigneeID
}

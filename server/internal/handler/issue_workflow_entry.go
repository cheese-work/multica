package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/intakehold"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Project workflows on the issue write paths (MUL-7420).
//
// Two rules apply to an issue in a project:
//   - when the project uses a named workflow, its status must be one the
//     workflow lists; a move into such a project keeps an equivalent status
//     instead of failing. Default accepts every status;
//   - entering a column the project hands off, through an ordinary status
//     change of an issue that stays in its project, assigns the issue to that
//     handler and starts its run with the step's instructions. A write that
//     sets the assignee itself keeps its explicit choice. A project move
//     enters the column it lands on only when the caller asks for it.
//
// Handoffs reuse assignment wholesale: the resolved handler goes through the
// same permission gate as a hand-picked assignee (a handler archived or gone
// since the step was set hands off to nobody), and the run starts through
// the same WillEnqueueRun predicate, with the step's brief as its handoff note.

// workflowHandoff is a handoff an issue write triggers.
type workflowHandoff struct {
	def     issueworkflow.Definition
	step    issueworkflow.Step
	project db.Project
	// stepHandler is who the step alone hands the issue to. override is true
	// when the move named another assignee, which the write assigns instead.
	stepHandler issueworkflow.StepAssignee
	override    bool
	// kept is true when the issue's sticky assignee for the step won over the
	// step handler (CHE-5490).
	kept bool
	// signerMissing is set when the step landed in blocked for want of a PASS
	// signer (CHE-9318): the reason to record with the move.
	signerMissing string
	// reviewHeadAnswered records an invalidated same-head PASS hold. Repeated
	// attempts on that verdict return to the configured owner without starting
	// another reconciliation run.
	reviewHeadAnswered *invalidatedPass
	diversityBlocked   *ReviewIndependenceError
	allLabsContributed *ReviewIndependenceError
	suppressRun        bool
	// failover is the selector decision behind the final assignee, persisted
	// atomically with the write (CHE-11539).
	failover *failoverOutcome
}

// redirectedToBlocked is true when a workflow recovery moved the issue into
// blocked instead of the status the caller asked for. The status is then the
// workflow's choice, so no waiting-on declaration can be asked of the caller.
func (h *workflowHandoff) redirectedToBlocked() bool {
	return h != nil && (h.signerMissing != "" || h.reviewHeadAnswered != nil || h.diversityBlocked != nil || h.allLabsContributed != nil)
}

// errHandoffAssigneeIsNotPassSigner refuses a handoff_assignee other than the
// PASS signer on a step that hands to the signer.
var errHandoffAssigneeIsNotPassSigner = errors.New("handoff_assignee cannot replace the agent that signed the PASS")

// errHandoffAssigneeNotApplicable refuses a handoff_assignee on a write that
// is not a status move into a step that hands off, or that also sets the
// assignee itself.
var errHandoffAssigneeNotApplicable = errors.New("handoff_assignee needs a status change into a step that hands off, and no assignee_id")

// errRouterHasNoAuthor refuses a move into an author step when the only
// resolvable assignee is the workspace Router (CHE-12075): the Router routes,
// it does not implement, so the issue stays where it was until an author exists.
// It is the sentinel; routerHasNoAuthorError carries the agent and the setting.
var errRouterHasNoAuthor = errors.New("the routing agent cannot implement; no author resolves for this step, so the move is refused and the issue keeps its status (change the routing setting that makes it a Router, or name an author in handoff_assignee)")

// errKeepForStepNeedsAssignee refuses keep_for_step without the handoff_assignee
// it would keep.
var errKeepForStepNeedsAssignee = errors.New("keep_for_step needs handoff_assignee")

// applyIssueWorkflow enforces prev's (possibly new) project workflow on one
// prospective update and may rewrite params: the status of an issue moving
// into the project, and the assignee when the write enters a handoff step.
// enterOnMove makes a project move enter the step the issue lands on.
// caller is who writes: a run on this issue may only move the issue from the
// step it works on, and an agent only along its step's exits. It returns the
// handoff that write triggers, or nil.
func (h *Handler) applyIssueWorkflow(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit, assigneeTouched, enterOnMove bool, caller workflowCaller) (*workflowHandoff, error) {
	if caller.keepForStep && caller.handoffAssignee == nil {
		return nil, errKeepForStepNeedsAssignee
	}
	hand, err := h.decideWorkflowHandoff(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller)
	if err == nil && hand == nil && caller.handoffAssignee != nil {
		return nil, errHandoffAssigneeNotApplicable
	}
	return hand, err
}

func (h *Handler) decideWorkflowHandoff(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit, assigneeTouched, enterOnMove bool, caller workflowCaller) (*workflowHandoff, error) {
	run := caller.run
	// A review superseded by a newer head has no say on the status, in any
	// workflow (CHE-2307).
	if oldHead, stale := staleVerdictRun(ctx, q, run); stale && statusExplicit && params.Status.Valid && params.Status.String != prev.Status {
		h.recordReviewActivity(ctx, prev.ID, "agent", uuidToString(run.AgentID), "review_verdict_stale", map[string]string{
			"message": "verdict for " + oldHead + " is stale", "task_id": uuidToString(run.ID), "head_sha": oldHead,
		})
		return nil, &issueworkflow.StaleVerdictError{
			IssueIdentifier: h.getIssuePrefix(ctx, prev.WorkspaceID) + "-" + strconv.Itoa(int(prev.Number)),
			ReviewedSHA:     oldHead,
		}
	}
	if err := h.checkAgentMove(ctx, q, prev, params, statusExplicit, caller); err != nil {
		return nil, err
	}
	def, project, err := issueworkflow.ForIssue(ctx, q, prev.WorkspaceID, prev.WorkflowID, params.ProjectID)
	if err != nil {
		return nil, err
	}
	// Keeping the current status is never a rejected write, even when the
	// workflow no longer lists it.
	statusChanging := params.Status.Valid && params.Status.String != prev.Status
	if def == nil {
		if !statusChanging {
			return nil, nil
		}
		outside, err := issueworkflow.OutsideProject(ctx, q, prev.WorkspaceID)
		if err != nil {
			return nil, err
		}
		return nil, issueworkflow.CheckStatusOutsideProject(outside, params.Status.String)
	}
	projectMoving := params.ProjectID != prev.ProjectID
	if projectMoving && !statusExplicit && !def.IsDefault && !def.Has(prev.Status) {
		target := issueworkflow.MoveTarget(*def, prev.Status, func(key string) string {
			return issuestatus.Category(ctx, q, prev.WorkspaceID, key)
		})
		params.Status = pgtype.Text{String: target, Valid: true}
	}
	// A move into a Default project keeps the issue's status, as it is never
	// mapped; a named workflow must list the status the issue lands on.
	if params.Status.Valid && (statusChanging || (projectMoving && !def.IsDefault)) {
		if err := issueworkflow.CheckStatus(def, params.Status.String); err != nil {
			return nil, err
		}
	}
	if statusExplicit {
		if err := h.guardChangesVerdict(ctx, q, prev, params, def, caller); err != nil {
			return nil, err
		}
	}
	// Someone else moved the issue while the run worked: the run's decision was
	// made for a step the issue has left, and applying it would undo that move.
	// Default without handoffs keeps the pre-workflow behavior, so workspaces
	// that never adopt workflows see no change.
	if workflowStepMoved(def, prev.Status, run) &&
		statusExplicit && params.Status.Valid && params.Status.String != prev.Status {
		return nil, h.stepMovedError(ctx, prev, run.WorkflowStep.String)
	}
	if skip, err := h.shouldSkipTodoOnPromotion(ctx, q, prev, params, *def, project, statusExplicit, assigneeTouched, projectMoving, caller); err != nil {
		return nil, err
	} else if skip {
		params.Status = pgtype.Text{String: issuestatus.InProgress, Valid: true}
	}
	if assigneeTouched || prev.TriageState.Valid {
		// A move that names the assignee itself still enters the step: a
		// reviewer step holds that assignee to the independence rule.
		if assigneeTouched && statusExplicit && statusChanging && !prev.TriageState.Valid {
			if err := h.checkTouchedReviewer(ctx, q, prev, params, def, caller); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	// A manual park keeps the assignee: no handoff (CHE-6460 D1c).
	if park, err := manualParkMove(ctx, q, prev, params, statusExplicit, assigneeTouched, caller); err != nil || park {
		return nil, err
	}
	entering := ""
	switch {
	case projectMoving && enterOnMove:
		entering = prev.Status
		if params.Status.Valid {
			entering = params.Status.String
		}
		// The override is defined for one status move: a move that keeps
		// the status names no assignee (CHE-6074).
		if caller.handoffAssignee != nil && entering == prev.Status {
			return nil, errHandoffAssigneeNotApplicable
		}
	// A project move is administrative unless the caller opted in, and
	// re-selecting the current status is a no-op: neither hands the issue off.
	case !projectMoving && statusExplicit && params.Status.Valid && params.Status.String != prev.Status:
		entering = params.Status.String
	case !projectMoving && caller.enterCurrent && statusExplicit && params.Status.Valid:
		entering = params.Status.String
	default:
		return nil, nil
	}
	step, ok := def.Step(entering)
	if !ok || !step.HandsOff() {
		return nil, nil
	}
	if entering == statusAgentReview {
		answered, err := invalidatedPassForHead(ctx, q, prev.ID, h.TaskService.TxScoped(q).ResolveIssueReviewSHA(ctx, prev.ID))
		if err != nil {
			return nil, err
		}
		if answered != nil {
			return h.recoverInvalidatedPass(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, answered)
		}
	}
	var (
		assigneeType string
		assigneeID   pgtype.UUID
		guard        *reviewerGuard
		pickRefusal  error
		signerBound  bool
	)
	if holdsReviewerRule(step) {
		var err error
		if guard, err = h.loadReviewerGuardWithCaller(ctx, q, prev.ID, caller); err != nil {
			return nil, err
		}
		if caller.prSnapshot == nil && caller.prSnapshotOut != nil && *caller.prSnapshotOut != nil {
			caller.prSnapshot = *caller.prSnapshotOut
		}
	}
	if step.Handler.Type == issueworkflow.HandlerReviewer {
		// The pick needs the issue's authors, so it is not ResolveHandler's.
		var picked pgtype.UUID
		picked, ok, pickRefusal = h.pickReviewer(ctx, q, prev.WorkspaceID, prev.Title, prev.ParentIssueID, guard)
		if ok {
			assigneeType, assigneeID = issueworkflow.HandlerAgent, picked
		}
	} else {
		subject := subjectOf(prev)
		subject.prSnapshot = caller.prSnapshot
		subject.prSnapshotOnly = caller.prSnapshotOnly
		subject.prSnapshotOut = caller.prSnapshotOut
		if explicitAgentMove(prev.Status, pgtype.Text{String: entering, Valid: true}, caller) && caller.run != nil &&
			verdictOf(def, prev.Status, entering, caller.findings) == "PASS" {
			// Only a review of the head every linked PR stands at signs.
			onHead, err := runHeadIsLinkedHead(ctx, q, prev.ID, caller.run)
			if err != nil {
				return nil, err
			}
			subject.PassRunOffHead = !onHead
			if onHead {
				subject.PassSigner = caller.run.AgentID
			}
		}
		if signerBound, err = bindsPassSigner(ctx, q, step, subject); err != nil {
			return nil, err
		}
		humans, err := h.workflowHumans(ctx, q, step, project, prev.WorkspaceID, prev.RequestedByID, subject)
		var noSigner *passSignerError
		if errors.As(err, &noSigner) && signerBound {
			// The signer is the only route: an override or a sticky assignee
			// cannot stand in for a missing one.
			return h.recoverNoPassSigner(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, noSigner)
		}
		if err != nil {
			return nil, err
		}
		assigneeType, assigneeID, ok = issueworkflow.ResolveHandler(step, project, prev.CreatorType, prev.CreatorID, humans)
		if ok && !caller.keepRetiredHandler && h.handoffTargetRetired(ctx, q, prev.WorkspaceID, assigneeType, assigneeID) {
			if guard == nil || entering != statusAgentReview || step.Handler.Type != issueworkflow.HandlerAgent {
				ok = false
				assigneeType = ""
				assigneeID = pgtype.UUID{}
			}
		}
	}
	sticky, err := issueworkflow.StickyStepAssignee(ctx, q, prev.WorkspaceID, prev.ID, entering)
	if err != nil {
		return nil, err
	}
	if guard != nil && entering == statusAgentReview && step.Handler.Type == issueworkflow.HandlerAgent &&
		caller.handoffAssignee == nil && sticky == nil && ok {
		eligible := false
		if assigneeType == issueworkflow.HandlerAgent {
			agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: assigneeID, WorkspaceID: prev.WorkspaceID})
			if err == nil && !agent.ArchivedAt.Valid && service.BackgroundAgentReachable(ctx, q, bgagents.Routing, prev.WorkspaceID, util.UUIDToString(assigneeID)) {
				eligible = guard.check(ctx, q, agent) == nil
			}
			if eligible {
				final, exhausted, err := h.failoverReviewerFinal(ctx, q, prev.WorkspaceID, prev.Title, prev.ParentIssueID, guard, assigneeID)
				if err != nil {
					return nil, err
				}
				if exhausted != nil {
					return h.recoverProviderDiversityBlocked(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, exhausted)
				}
				assigneeID = final
			}
		}
		if !eligible {
			picked, found, refusal := h.pickReviewer(ctx, q, prev.WorkspaceID, prev.Title, prev.ParentIssueID, guard)
			if !found {
				var notIndependent *ReviewIndependenceError
				if errors.As(refusal, &notIndependent) {
					if strings.Contains(notIndependent.Reason, reviewGateDiversityNotSatisfiable) {
						return h.recoverProviderDiversityBlocked(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, notIndependent)
					}
					if caller.agent && notIndependent.ReasonCode == reasonCodeAllLabsContributed && def.Has("blocked") {
						return h.recoverAllLabsContributed(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, notIndependent)
					}
					return h.recoverProviderDiversityBlocked(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, notIndependent)
				}
				return nil, refusal
			}
			assigneeType, assigneeID = issueworkflow.HandlerAgent, picked
		}
	}
	if signerBound {
		// The PASS signer is authoritative (CHE-9318): a sticky assignee does
		// not replace it, and a move that names another assignee is refused.
		sticky = nil
		if want := (issueworkflow.StepAssignee{Type: assigneeType, ID: assigneeID}); caller.handoffAssignee != nil && *caller.handoffAssignee != want {
			return nil, errHandoffAssigneeIsNotPassSigner
		}
	}
	// A step with nobody to resolve to hands off only when the move names one
	// or the issue keeps one for the step. A reviewer step whose table lists
	// no qualified reviewer refuses instead.
	if !ok && caller.handoffAssignee == nil && sticky == nil {
		var notIndependent *ReviewIndependenceError
		if errors.As(pickRefusal, &notIndependent) && strings.Contains(notIndependent.Reason, reviewGateDiversityNotSatisfiable) {
			return h.recoverProviderDiversityBlocked(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, notIndependent)
		}
		if caller.agent && entering == statusAgentReview && errors.As(pickRefusal, &notIndependent) && notIndependent.ReasonCode == reasonCodeAllLabsContributed && def.Has("blocked") {
			return h.recoverAllLabsContributed(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, notIndependent)
		}
		if pickRefusal == nil && guard != nil && prev.AssigneeType.Valid && prev.AssigneeID.Valid {
			// The step finds nobody and keeps the current assignee, who could
			// be an author.
			kept := issueworkflow.StepAssignee{Type: prev.AssigneeType.String, ID: prev.AssigneeID}
			return nil, h.checkReviewerAssignee(ctx, q, prev.WorkspaceID, guard, kept)
		}
		var notIndep *ReviewIndependenceError
		if errors.As(pickRefusal, &notIndep) {
			return h.recoverProviderDiversityBlocked(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, notIndep)
		}
		return nil, pickRefusal
	}
	if ok && step.KeepOtherAssignee && !signerBound {
		if caller.prSnapshot == nil && caller.prSnapshotOut != nil && *caller.prSnapshotOut != nil {
			caller.prSnapshot = *caller.prSnapshotOut
		}
		keep, err := h.keepsOtherAssignee(ctx, q, prev, *def, project, assigneeType, assigneeID, caller)
		if err != nil {
			return nil, err
		}
		if keep && step.Handler.Type == issueworkflow.HandlerAuthor && assigneeType == issueworkflow.HandlerAgent &&
			prev.AssigneeType.String == issueworkflow.HandlerAgent {
			// A Router never stays on an author step (CHE-12075): the resolved
			// author wins over the kept Router.
			scope := routerScope(ctx, q, prev.WorkspaceID, prev.WorkflowID, project.ID)
			isRouter := routerAgentSet(ctx, q, prev.WorkspaceID, scope)
			if isRouter(prev.AssigneeID) && assigneeID.Valid && !isRouter(assigneeID) {
				keep = false
			}
		}
		if keep {
			// The step still hands off, to the assignee it found: entering a
			// step starts that assignee's run, which a plain status move
			// would not.
			assigneeType, assigneeID = prev.AssigneeType.String, prev.AssigneeID
		}
	}
	stepHandler := issueworkflow.StepAssignee{Type: assigneeType, ID: assigneeID}
	assignee, overridden, kept := issueworkflow.ResolveStepAssignee(stepHandler, caller.handoffAssignee, sticky)
	stickyFinal := sticky != nil && caller.handoffAssignee == nil
	var authorFailover *service.FailoverDecision
	if guard != nil && stickyFinal && entering == statusAgentReview && assignee.Type == issueworkflow.HandlerAgent {
		// A sticky reviewer is the final automatic pick, so the breaker route applies to it too.
		final, exhausted, err := h.failoverReviewerFinal(ctx, q, prev.WorkspaceID, prev.Title, prev.ParentIssueID, guard, assignee.ID)
		if err != nil {
			return nil, err
		}
		if exhausted != nil {
			return h.recoverProviderDiversityBlocked(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller, def, entering, exhausted)
		}
		assignee.ID = final
	}
	// Every automatic agent handler (author, routing, static) takes the final
	// decision; reviewer steps already took it above, and a PASS-bound signer
	// keeps its semantics.
	if (step.Handler.Type == issueworkflow.HandlerAuthor || guard == nil) && !signerBound &&
		caller.handoffAssignee == nil && assignee.Type == issueworkflow.HandlerAgent {
		final, dec, err := h.failoverAuthorFinal(ctx, q, prev, entering, assignee.ID, caller)
		if err != nil {
			return nil, err
		}
		assignee.ID = final
		authorFailover = dec
	}
	if step.Handler.Type == issueworkflow.HandlerAuthor && caller.handoffAssignee == nil {
		// The Router never holds an author step such as in_progress (CHE-12075).
		scope := routerScope(ctx, q, prev.WorkspaceID, prev.WorkflowID, project.ID)
		isRouter := routerAgentSet(ctx, q, prev.WorkspaceID, scope)
		if routed := issueworkflow.RouterNotImplementer(assignee, stepHandler, isRouter); routed != assignee {
			assignee, overridden, kept = routed, false, false
		}
		// No non-Router author resolved: refuse the move (decision f8f71bc6)
		// instead of leaving the Router as the implementer.
		if assignee.Type == issueworkflow.HandlerAgent && assignee.ID.Valid && isRouter(assignee.ID) {
			return nil, newRouterHasNoAuthorError(ctx, q, prev.WorkspaceID, scope, prev.Title, assignee.ID)
		}
	}
	if guard != nil {
		if err := h.checkReviewerAssignee(ctx, q, prev.WorkspaceID, guard, assignee); err != nil {
			return nil, err
		}
		if overridden {
			if err := h.checkReviewerScope(ctx, q, prev, prev.Title, assignee, caller.agent); err != nil {
				return nil, err
			}
		}
	}
	params.AssigneeType = pgtype.Text{String: assignee.Type, Valid: true}
	params.AssigneeID = assignee.ID
	hand := &workflowHandoff{def: *def, step: step, project: project, stepHandler: stepHandler, override: overridden, kept: kept}
	// The decision that explains the final assignee, never one the final
	// resolution (explicit override, sticky, router) moved away from.
	failover := authorFailover
	if guard != nil && failover == nil {
		failover = guard.failover
	}
	if failover != nil && failover.SelectedAgentID == assignee.ID && assignee.Type == issueworkflow.HandlerAgent {
		hand.failover = &failoverOutcome{decision: *failover, step: entering}
	}
	return hand, nil
}

// recoverNoPassSigner is the blocked recovery path of a same_as step on
// agent_review that has no PASS signer for the exact head (CHE-9318): the move
// lands in blocked instead, with an activity row that names why, and hands off
// as blocked does. A workflow without a blocked step refuses the move.
func (h *Handler) recoverNoPassSigner(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit, assigneeTouched, enterOnMove bool, caller workflowCaller, def *issueworkflow.Definition, entering string, cause *passSignerError) (*workflowHandoff, error) {
	if entering == "blocked" || !def.Has("blocked") {
		return nil, cause
	}
	params.Status = pgtype.Text{String: "blocked", Valid: true}
	caller.handoffAssignee = nil // blocked is not the step the override named
	hand, err := h.decideWorkflowHandoff(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller)
	if hand != nil {
		hand.signerMissing = cause.Error() + "; moved to blocked instead of " + entering
	}
	return hand, err
}

// recoverInvalidatedPass moves an attempted same-head review into the
// workflow's configured blocked step. The first hold starts the blocked
// handler through ordinary admission; repeats for the same verdict are
// recorded once and do not start another reconciliation run.
func (h *Handler) recoverInvalidatedPass(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit, assigneeTouched, enterOnMove bool, caller workflowCaller, def *issueworkflow.Definition, entering string, cause *invalidatedPass) (*workflowHandoff, error) {
	if entering == "blocked" || !def.Has("blocked") {
		return nil, &reviewHeadAnsweredError{cause: cause, reason: "workflow has no configured blocked reconciliation step"}
	}
	prior, err := q.GetLatestIssueActivityByAction(ctx, db.GetLatestIssueActivityByActionParams{IssueID: prev.ID, Action: "review_head_answered"})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	repeated := false
	if err == nil {
		var details map[string]string
		if json.Unmarshal(prior.Details, &details) == nil {
			repeated = details["verdict_id"] == cause.VerdictID && details["head_sha"] == cause.Head
		}
	}
	params.Status = pgtype.Text{String: "blocked", Valid: true}
	caller.handoffAssignee = nil
	hand, err := h.decideWorkflowHandoff(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller)
	if hand != nil {
		hand.reviewHeadAnswered = cause
		hand.suppressRun = repeated
	}
	return hand, err
}

// recoverAllLabsContributed parks an agent's attempted agent_review handoff in
// the workflow's blocked step when every available lab contributed to the
// active candidate round (CHE-11089). Repeats within the same round keep the
// issue blocked without starting another reconciliation run.
func (h *Handler) recoverAllLabsContributed(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit, assigneeTouched, enterOnMove bool, caller workflowCaller, def *issueworkflow.Definition, entering string, cause *ReviewIndependenceError) (*workflowHandoff, error) {
	if entering == "blocked" || !def.Has("blocked") {
		return nil, cause
	}
	prior, err := q.GetLatestIssueActivityByAction(ctx, db.GetLatestIssueActivityByActionParams{IssueID: prev.ID, Action: "review_all_labs_contributed"})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	roundStart, rerr := q.GetIssueCandidateRoundStart(ctx, prev.ID)
	if rerr != nil {
		return nil, rerr
	}
	repeated := false
	if err == nil && (!roundStart.Valid || !prior.CreatedAt.Time.Before(roundStart.Time)) {
		var details struct {
			AuthorLabs []string `json:"author_labs"`
		}
		if json.Unmarshal(prior.Details, &details) == nil {
			repeated = slices.Equal(details.AuthorLabs, cause.AuthorValues)
		}
	}
	params.Status = pgtype.Text{String: "blocked", Valid: true}
	caller.handoffAssignee = nil
	hand, err := h.decideWorkflowHandoff(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller)
	if hand != nil {
		hand.allLabsContributed = cause
		hand.suppressRun = repeated
	}
	return hand, err
}

type reviewHeadAnsweredError struct {
	cause  *invalidatedPass
	reason string
}

func (e *reviewHeadAnsweredError) Error() string {
	return "review_head_answered: verdict " + e.cause.VerdictID + " for head " + e.cause.Head + " was invalidated; " + e.reason
}

// recoverProviderDiversityBlocked moves an issue into the workflow's
// configured blocked step when automatic reviewer selection exhausts every
// eligible lab (CHE-11315). Workflows without a configured blocked handoff
// handler, or moves already starting from blocked, refuse with the underlying
// ReviewIndependenceError instead.
func (h *Handler) recoverProviderDiversityBlocked(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit, assigneeTouched, enterOnMove bool, caller workflowCaller, def *issueworkflow.Definition, entering string, cause *ReviewIndependenceError) (*workflowHandoff, error) {
	if entering != "blocked" && prev.Status == "blocked" && cause != nil && cause.isBreakerExhausted() &&
		strings.Contains(cause.Reason, reviewGateDiversityNotSatisfiable) {
		prior, perr := q.GetLatestIssueActivityByAction(ctx, db.GetLatestIssueActivityByActionParams{IssueID: prev.ID, Action: "review_provider_diversity_blocked"})
		if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return nil, perr
		}
		var details map[string]string
		if perr == nil {
			_ = json.Unmarshal(prior.Details, &details)
		}
		if perr == nil && details["reason_code"] == cause.ReasonCode && details["fingerprint"] == cause.Fingerprint {
			// An unchanged retry of a parked breaker exhaustion stays blocked with
			// the recorded cause: no handoff, run or second evidence row (r2 F1).
			params.Status = pgtype.Text{String: prev.Status, Valid: true}
			return nil, nil
		}
		// A changed exhaustion keeps the issue blocked and records distinct
		// revised history (AC4), still without any task.
		blockedStep, ok := def.Step("blocked")
		if !ok {
			return nil, cause
		}
		params.Status = pgtype.Text{String: "blocked", Valid: true}
		return &workflowHandoff{def: *def, step: blockedStep, diversityBlocked: cause, suppressRun: true}, nil
	}
	if entering == "blocked" || prev.Status == "blocked" || cause == nil || !strings.Contains(cause.Reason, reviewGateDiversityNotSatisfiable) {
		return nil, cause
	}
	blockedStep, ok := def.Step("blocked")
	if !ok || (!blockedStep.HandsOff() && !cause.isBreakerExhausted()) {
		return nil, cause
	}
	params.Status = pgtype.Text{String: "blocked", Valid: true}
	caller.handoffAssignee = nil
	caller.agent = false
	hand, err := h.decideWorkflowHandoff(ctx, q, prev, params, statusExplicit, assigneeTouched, enterOnMove, caller)
	if hand == nil && err == nil && cause.isBreakerExhausted() {
		// A blocked step without a handler is still a parked terminal: keep
		// the cause and evidence in the same write, with nobody to run.
		hand = &workflowHandoff{def: *def, step: blockedStep}
	}
	if hand != nil {
		hand.diversityBlocked = cause
		// A held lab is unavailable, not a reason to start the blocked
		// handler's run: the move parks without any task.
		hand.suppressRun = hand.suppressRun || cause.isBreakerExhausted()
	}
	return hand, err
}

func (w *workflowWrite) recordProviderDiversityBlocked(ctx context.Context, q *db.Queries, moved db.Issue) error {
	if w == nil || w.handoff == nil || w.handoff.diversityBlocked == nil {
		return nil
	}
	cause := w.handoff.diversityBlocked
	details, _ := json.Marshal(map[string]string{
		"reason":        reviewGateDiversityNotSatisfiable,
		"reason_code":   cause.ReasonCode,
		"message":       cause.Error(),
		"attribute":     cause.Attribute,
		"fingerprint":   cause.Fingerprint,
		"author_values": strings.Join(cause.AuthorValues, ", "),
		"from":          w.prev.Status,
		"to":            moved.Status,
	})
	_, err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: moved.WorkspaceID, IssueID: moved.ID,
		ActorType: strToText("system"), Action: "review_provider_diversity_blocked", Details: details,
	})
	return err
}

// recordSignerMissing keeps why a same_as step on agent_review landed in
// blocked, in the transaction that moves the issue.
func (w *workflowWrite) recordSignerMissing(ctx context.Context, q *db.Queries, moved db.Issue) error {
	if w == nil || w.handoff == nil || w.handoff.signerMissing == "" {
		return nil
	}
	details, _ := json.Marshal(map[string]string{"message": w.handoff.signerMissing, "from": w.prev.Status, "to": moved.Status})
	_, err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: moved.WorkspaceID, IssueID: moved.ID, ActorType: strToText("system"),
		Action: "review_signer_missing", Details: details,
	})
	return err
}

func (w *workflowWrite) recordReviewHeadAnswered(ctx context.Context, q *db.Queries, moved db.Issue) error {
	if w == nil || w.handoff == nil || w.handoff.reviewHeadAnswered == nil {
		return nil
	}
	if w.handoff.suppressRun {
		return nil
	}
	cause := w.handoff.reviewHeadAnswered
	details, _ := json.Marshal(map[string]string{
		"verdict_id": cause.VerdictID,
		"head_sha":   cause.Head,
		"reason":     cause.Reason,
		"owner_type": moved.AssigneeType.String,
		"owner_id":   uuidToString(moved.AssigneeID),
		"from":       w.prev.Status,
		"to":         moved.Status,
	})
	_, err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: moved.WorkspaceID, IssueID: moved.ID,
		ActorType: strToText("system"), Action: "review_head_answered", Details: details,
	})
	return err
}

func (w *workflowWrite) recordAllLabsContributed(ctx context.Context, q *db.Queries, moved db.Issue) (db.Issue, error) {
	if w == nil || w.handoff == nil || w.handoff.allLabsContributed == nil {
		return moved, nil
	}
	if _, err := setIssueMetadataValue(ctx, q, moved.WorkspaceID, moved.ID, "blocked_reason", reasonCodeAllLabsContributed); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return moved, err
	}
	if !w.handoff.suppressRun {
		cause := w.handoff.allLabsContributed
		details, _ := json.Marshal(map[string]any{
			"reason":      reasonCodeAllLabsContributed,
			"attribute":   cause.Attribute,
			"author_labs": cause.AuthorValues,
			"owner_type":  moved.AssigneeType.String,
			"owner_id":    uuidToString(moved.AssigneeID),
			"from":        w.prev.Status,
			"to":          moved.Status,
		})
		if _, err := q.CreateActivity(ctx, db.CreateActivityParams{
			ID: dbid.NewV7(), WorkspaceID: moved.WorkspaceID, IssueID: moved.ID,
			ActorType: strToText("system"), Action: "review_all_labs_contributed", Details: details,
		}); err != nil {
			return moved, err
		}
	}
	return q.GetIssue(ctx, moved.ID)
}

// keepsOtherAssignee reports whether a step flagged KeepOtherAssignee leaves
// the issue with its current assignee: one is set, and it is neither the
// handler the entered step resolved to nor the handler of the step the issue
// leaves. The second exception keeps the normal chain moving, for example
// Tofu handing a todo issue to its author. An unassigned issue is handed off.
//
// TEMPORARY: CHE-5024 (per-issue workflows) replaces this rule.
func (h *Handler) keepsOtherAssignee(ctx context.Context, q *db.Queries, prev db.Issue, def issueworkflow.Definition, project db.Project, handlerType string, handlerID pgtype.UUID, caller workflowCaller) (bool, error) {
	if !prev.AssigneeID.Valid || !prev.AssigneeType.Valid {
		return false, nil
	}
	if prev.AssigneeType.String == handlerType && prev.AssigneeID == handlerID {
		return false, nil
	}
	leaving, ok := def.Step(prev.Status)
	if !ok || !leaving.HandsOff() {
		return true, nil
	}
	subject := subjectOf(prev)
	subject.prSnapshot = caller.prSnapshot
	subject.prSnapshotOnly = caller.prSnapshotOnly
	subject.prSnapshotOut = caller.prSnapshotOut
	humans, err := h.workflowHumans(ctx, q, leaving, project, prev.WorkspaceID, prev.RequestedByID, subject)
	if err != nil {
		return false, err
	}
	leaveType, leaveID, ok := issueworkflow.ResolveHandler(leaving, project, prev.CreatorType, prev.CreatorID, humans)
	return !(ok && prev.AssigneeType.String == leaveType && prev.AssigneeID == leaveID), nil
}

// checkAgentMove refuses an agent's status write the issue's current step has
// no agent exit for. An agent decides its step's exits, whichever issue its run
// belongs to, so the step comes from the workflow the issue is in now: a write
// that also clears or changes the project must not drop that policy first.
func (h *Handler) checkAgentMove(ctx context.Context, q *db.Queries, prev db.Issue, params *db.UpdateIssueParams, statusExplicit bool, caller workflowCaller) error {
	if !caller.agent || !statusExplicit || !params.Status.Valid || params.Status.String == prev.Status {
		return nil
	}
	def, _, err := issueworkflow.ForIssue(ctx, q, prev.WorkspaceID, prev.WorkflowID, prev.ProjectID)
	if err != nil || def == nil {
		return err
	}
	if !def.HasConditionalExit(prev.Status, params.Status.String) {
		err := issueworkflow.CheckAgentMove(*def, prev.Status, params.Status.String)
		if err != nil && prev.Status == issuestatus.Blocked && params.Status.String == issuestatus.InReview && def.Has(issuestatus.InReview) {
			return h.checkVerifiedBlockedToInReview(ctx, q, prev, *def)
		}
		if err != nil && params.Status.String == "approved" && def.Has("approved") {
			if step, ok := def.Step(prev.Status); ok && step.Handler.Type == issueworkflow.HandlerHumanByRole && caller.decisionRequestID.Valid {
				return verifyHumanDecisionAcceptMove(ctx, q, prev, params.Status.String, caller.decisionRequestID)
			}
		}
		return err
	}
	// An exit gated by a stored fact (human_done, pr.all_merged) opens only when
	// the fact holds now (CHE-9259).
	step, _ := def.Step(prev.Status)
	facts, err := h.loadEdgeFacts(ctx, q, prev, step.Edges, def, time.Now(), step.SubWorkflow)
	if err != nil {
		return err
	}
	return issueworkflow.CheckAgentMoveFacts(*def, prev.Status, params.Status.String, facts)
}

// createHandoffError is a handoff handler the caller may not use, found while
// a create resolved it under the workflow locks.
type createHandoffError struct {
	status  int
	message string
}

func (e *createHandoffError) Error() string { return e.message }

// createHandoffResolver resolves a step's handler for a new issue and applies
// the same permission gate a hand-picked assignee passes. IssueService.Create
// calls it under the catalog and project locks.
func (h *Handler) createHandoffResolver(r *http.Request, workspaceID, creatorType string, creatorID, requestedByID, workflowID pgtype.UUID, title string) service.CreateHandoffResolver {
	wsUUID := parseUUID(workspaceID)
	return func(ctx context.Context, q *db.Queries, step issueworkflow.Step, project db.Project) (service.CreateHandoff, error) {
		humans, err := h.workflowHumans(ctx, q, step, project, wsUUID, requestedByID, workflowSubject{Title: title, WorkflowID: workflowID, ProjectID: project.ID})
		if err != nil {
			return service.CreateHandoff{}, err
		}
		assigneeType, assigneeID, ok := issueworkflow.ResolveHandler(step, project, creatorType, creatorID, humans)
		if !ok || h.handoffTargetRetired(ctx, q, wsUUID, assigneeType, assigneeID) {
			return service.CreateHandoff{}, nil
		}
		assignee := pgtype.Text{String: assigneeType, Valid: true}
		if status, msg := h.validateAssigneePair(ctx, r, workspaceID, assignee, assigneeID); status != 0 {
			return service.CreateHandoff{}, &createHandoffError{status: status, message: msg}
		}
		out := service.CreateHandoff{AssigneeType: assignee, AssigneeID: assigneeID}
		if assigneeType != issueworkflow.HandlerAgent {
			return out, nil
		}
		// The final automatic agent goes through the failover selector on the
		// create transaction's queries, like every update producer.
		actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
		dec, err := service.SelectWorkflowFailover(ctx, q, service.FailoverSelectInput{
			WorkspaceID:      wsUUID,
			ProjectID:        project.ID,
			Title:            title,
			Step:             step.StatusKey,
			PrimaryAgentID:   assigneeID,
			AccountableID:    assigneeID,
			ActorType:        actorType,
			ActorID:          actorID,
			OriginatorUserID: h.invokeOriginatorFromRequest(r, actorType, actorID),
			CanInvoke: func(ctx context.Context, _ *db.Queries, agent db.Agent) (bool, error) {
				status, _ := h.validateAssigneePair(ctx, r, workspaceID, assignee, agent.ID)
				return status == 0, nil
			},
		})
		if err != nil {
			return service.CreateHandoff{}, err
		}
		if !service.FailoverDecisionRecordable(dec) {
			return out, nil
		}
		out.Failover = &dec
		if dec.Rerouted {
			out.AssigneeID = dec.SelectedAgentID
		}
		return out, nil
	}
}

// handoffRunReasonStageQueueFull records why a handoff started no run: the
// handler's WIP limit for the step's stage is reached, so the stage queue holds
// the run until the scheduler releases it (CHE-3611).
const handoffRunReasonStageQueueFull = "stage_queue_full"

// handoffRunReasonSuppressed records that a handoff started no run because the
// caller asked for none (--no-start).
const handoffRunReasonSuppressed = "run_suppressed"

// handoffRunReasonTargetDiffers records that a handoff run started although the
// caller asked for none: the caller is an agent run working this issue and the
// step's handler is another agent.
const handoffRunReasonTargetDiffers = "handoff_target_differs"

// noStartForHandoff is the write's --no-start after the handoff rule, with the
// reason the handoff records. --no-start says the caller's own work is
// underway. A run working this issue that hands it to another agent's step is
// that agent's request, so the flag does not drop the handler's run: nobody
// else would start it. A move from outside the issue (a person, or a run on
// another issue moving many issues at once) keeps the flag (CHE-4964).
func (h *Handler) noStartForHandoff(ctx context.Context, callerRun *db.AgentTaskQueue, prev db.Issue, params db.UpdateIssueParams, handoff *workflowHandoff, requested bool) (suppress bool, reason string) {
	if !requested || handoff == nil {
		return requested, ""
	}
	if callerRun == nil || (callerRun.Status != "running" && callerRun.Status != "dispatched") {
		return true, handoffRunReasonSuppressed
	}
	target := h.handedToAgent(ctx, prev, params, true)
	if target == "" || target == uuidToString(callerRun.AgentID) {
		return true, handoffRunReasonSuppressed
	}
	return false, handoffRunReasonTargetDiffers
}

// deferHandoffRun is the run flag and reason a handoff records once the stage
// queue is consulted: a run the queue will refuse is not started. It reads the
// queue and writes nothing; the enqueue that follows stays the authority.
func (h *Handler) deferHandoffRun(ctx context.Context, issue db.Issue, willRun bool, runReason string) (bool, string) {
	if !willRun {
		return false, runReason
	}
	snap, err := service.LoadStageQueueSnapshot(ctx, h.Queries, issue)
	if err == nil && snap.State == "queued" {
		return false, handoffRunReasonStageQueueFull
	}
	return true, runReason
}

// assigneeHandlesStep reports whether the issue sits in a hands-off step of its
// workflow that its current assignee handles.
func (h *Handler) assigneeHandlesStep(ctx context.Context, issue db.Issue) bool {
	if !issue.AssigneeID.Valid {
		return false
	}
	def, _, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil {
		return false
	}
	step, ok := def.Step(issue.Status)
	return ok && step.HandsOff()
}

func assigneeOutcome(issue db.Issue, status DispatchStatus, reason DispatchReasonCode) CommentTriggerOutcome {
	return CommentTriggerOutcome{TargetType: issue.AssigneeType.String, TargetID: uuidToString(issue.AssigneeID), Status: status, ReasonCode: reason}
}

// stageQueueDeferredOutcome tells the caller the handler's stage is full and the
// run starts when a slot frees.
func stageQueueDeferredOutcome(issue db.Issue) CommentTriggerOutcome {
	return assigneeOutcome(issue, DispatchDeferred, ReasonStageQueueFull)
}

// stepRunOutcome says why naming the step's handler again starts no run: a run
// for the step is already pending, or the PR head was already answered.
func (h *Handler) stepRunOutcome(ctx context.Context, issue db.Issue) []CommentTriggerOutcome {
	pending, answered := h.IssueService.StepRunCover(ctx, issue)
	switch {
	case pending:
		return []CommentTriggerOutcome{assigneeOutcome(issue, DispatchCoalesced, ReasonCoalesced)}
	case answered:
		return []CommentTriggerOutcome{assigneeOutcome(issue, DispatchBlocked, ReasonReviewHeadAnswered)}
	}
	return nil
}

// reassertedRunOutcome is the caller's answer once the dispatch of a re-named
// handler ran: queued, held by the stage queue, or failed.
func (h *Handler) reassertedRunOutcome(ctx context.Context, issue db.Issue, started bool) []CommentTriggerOutcome {
	if started {
		return []CommentTriggerOutcome{assigneeOutcome(issue, DispatchQueued, ReasonQueued)}
	}
	if snap, err := service.LoadStageQueueSnapshot(ctx, h.Queries, issue); err == nil && snap.State == "queued" {
		return []CommentTriggerOutcome{stageQueueDeferredOutcome(issue)}
	}
	return []CommentTriggerOutcome{assigneeOutcome(issue, DispatchBlocked, ReasonInternalError)}
}

// handoffTargetRetired reports whether a resolved handler can no longer take
// work: an archived agent or squad, a squad without an active leader, or a
// user who left the workspace. The step then behaves like a relative handler
// with nobody to resolve to.
func (h *Handler) handoffTargetRetired(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, assigneeType string, assigneeID pgtype.UUID) bool {
	switch assigneeType {
	case "agent":
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: assigneeID, WorkspaceID: workspaceID})
		return errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid)
	case "squad":
		squad, err := q.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: assigneeID, WorkspaceID: workspaceID})
		if err != nil {
			return errors.Is(err, pgx.ErrNoRows)
		}
		if squad.ArchivedAt.Valid {
			return true
		}
		leader, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: squad.LeaderID, WorkspaceID: workspaceID})
		return errors.Is(err, pgx.ErrNoRows) || (err == nil && leader.ArchivedAt.Valid)
	case "member":
		_, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: assigneeID, WorkspaceID: workspaceID})
		return errors.Is(err, pgx.ErrNoRows)
	}
	return false
}

// workflowStepMoved shares the step guard with the claim brief so a run is
// never told to advance a step its status changes cannot act on.
func workflowStepMoved(def *issueworkflow.Definition, status string, run *db.AgentTaskQueue) bool {
	return def != nil && run != nil && run.WorkflowStep.Valid && run.WorkflowStep.String != status &&
		(!def.IsDefault || def.HandsOffAnywhere())
}

// workflowHandoffPayload describes a handoff on the issue:updated event, so
// the activity log can record the status change and the handoff as one
// timeline entry.
func workflowHandoffPayload(issue db.Issue, hand *workflowHandoff, note string, runStarted bool, runReason string) map[string]string {
	out := map[string]string{
		"workflow": hand.def.Name,
		"to_type":  issue.AssigneeType.String,
		"to_id":    uuidToString(issue.AssigneeID),
		"run":      strconv.FormatBool(runStarted),
	}
	if runStarted && note != "" {
		out["note"] = note
	}
	if hand.reviewHeadAnswered != nil {
		runReason = "review_head_answered"
		out["verdict_id"] = hand.reviewHeadAnswered.VerdictID
		out["head_sha"] = hand.reviewHeadAnswered.Head
		out["decline_reason"] = hand.reviewHeadAnswered.Reason
	}
	if hand.diversityBlocked != nil {
		runReason = "review_provider_diversity_blocked"
		out["decline_reason"] = hand.diversityBlocked.Error()
		out["author_labs"] = strings.Join(hand.diversityBlocked.AuthorValues, ", ")
	}
	if hand.allLabsContributed != nil {
		runReason = reasonCodeAllLabsContributed
	}
	if runReason != "" && (runStarted || runReason == handoffRunReasonStageQueueFull || runReason == handoffRunReasonSuppressed || runReason == "review_head_answered" || runReason == "review_provider_diversity_blocked" || runReason == reasonCodeAllLabsContributed) {
		out["run_reason"] = runReason
	}
	return out
}

// writeIssueWorkflowError answers a workflow rejection. It reports false when
// err is not one, so the caller can fall through to its generic 500.
func writeIssueWorkflowError(ctx context.Context, w http.ResponseWriter, err error) bool {
	if writeReviewLoopError(ctx, w, err) {
		return true
	}
	var answered *reviewHeadAnsweredError
	if errors.As(err, &answered) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": answered.Error(), "code": "review_head_answered",
			"verdict_id": answered.cause.VerdictID, "head_sha": answered.cause.Head,
			"reason": answered.cause.Reason,
		})
		return true
	}
	if errors.Is(err, issueworkflow.ErrOverrideMissing) {
		writeError(w, http.StatusBadRequest, "workflow not found in this workspace")
		return true
	}
	var notIn *issueworkflow.NotInWorkflowError
	if errors.As(err, &notIn) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":            notIn.Error(),
			"code":             "status_not_in_workflow",
			"workflow_name":    notIn.WorkflowName,
			"allowed_statuses": notIn.Allowed,
		})
		return true
	}
	var notAllowed *issueworkflow.MoveNotAllowedError
	if errors.As(err, &notAllowed) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":         notAllowed.Error(),
			"code":          "status_move_not_allowed",
			"from":          notAllowed.From,
			"allowed_moves": notAllowed.Allowed,
		})
		return true
	}
	var outOfScope *AgentOutOfScopeError
	if errors.As(err, &outOfScope) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": outOfScope.Message, "code": agentRoleScopeCode})
		return true
	}
	var notIndependent *ReviewIndependenceError
	if errors.As(err, &notIndependent) {
		body := map[string]any{
			"error":        notIndependent.Error(),
			"code":         reviewIndependenceCode,
			"reason":       notIndependent.Reason,
			"attribute":    notIndependent.Attribute,
			"author_labs":  notIndependent.AuthorValues,
			"reviewer_lab": notIndependent.ReviewerValue,
			"reviewer_id":  notIndependent.ReviewerID,
		}
		if notIndependent.ReasonCode != "" {
			body["reason_code"] = notIndependent.ReasonCode
		}
		writeJSON(w, http.StatusConflict, body)
		return true
	}
	var held *intakehold.HoldError
	if errors.As(err, &held) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":         held.Error(),
			"code":          "intake_hold",
			"source":        held.Source,
			"ends_at":       held.EndsAt,
			"fix":           intakehold.Fix,
			"release_paths": intakehold.ReleasePaths,
		})
		return true
	}
	var gated *EntryGateError
	if errors.As(err, &gated) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":         gated.Error(),
			"code":          "entry_gate_failed",
			"step":          gated.Step,
			"failed_guards": gated.Failed,
		})
		return true
	}
	if errors.Is(err, errEntryGateStale) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": err.Error() + "; retry",
			"code":  "entry_gate_stale",
		})
		return true
	}
	if errors.Is(err, errHandoffPreviewStale) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": err.Error() + "; review the move again",
			"code":  "stale_preview",
		})
		return true
	}
	if errors.Is(err, errNoEligibleRuntime) {
		writeErrorCode(w, http.StatusConflict, "no_eligible_runtime", strings.TrimPrefix(err.Error(), errNoEligibleRuntime.Error()+": ")+"; the issue keeps its status (map the capability in capability_routing.<type>.capability_authors or remove the label)")
		return true
	}
	if errors.Is(err, errRouterHasNoAuthor) {
		writeErrorCode(w, http.StatusConflict, "router_has_no_author", err.Error())
		return true
	}
	if errors.Is(err, errKeepForStepNeedsAssignee) {
		writeErrorCode(w, http.StatusBadRequest, "keep_for_step_needs_handoff_assignee", err.Error())
		return true
	}
	if errors.Is(err, errHandoffAssigneeNotApplicable) {
		writeErrorCode(w, http.StatusBadRequest, "handoff_assignee_not_applicable", err.Error())
		return true
	}
	if errors.Is(err, errWorkflowChanged) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": err.Error() + "; retry",
			"code":  "workflow_changed",
		})
		return true
	}
	var moved *issueworkflow.StepMovedError
	if errors.As(err, &moved) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":          moved.Error(),
			"code":           "workflow_step_moved",
			"step":           moved.Step,
			"current_status": moved.Current,
		})
		return true
	}
	var stale *issueworkflow.StaleVerdictError
	if errors.As(err, &stale) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":        stale.Error(),
			"code":         "review_verdict_stale",
			"reviewed_sha": stale.ReviewedSHA,
		})
		return true
	}
	return false
}

// workflowCaller is who makes a status write: run is the agent's run on this
// issue, nil for members and for runs on other issues; agent is true for any
// agent, whatever run it carries.
type workflowCaller struct {
	run   *db.AgentTaskQueue
	agent bool
	// actorType, actorID and originator name who makes the call, so a failover
	// route never picks an agent that caller may not invoke (CHE-11538).
	actorType, actorID, originator string
	// findings come with a reviewer's verdict (CHE-3243).
	findings []ReviewFinding
	// handoffAssignee is the assignee this move names for its handoff, in
	// place of the step's handler (CHE-5487).
	handoffAssignee *issueworkflow.StepAssignee
	// keepForStep also keeps handoffAssignee for the entered step (CHE-5490).
	keepForStep bool
	// enterCurrent enters the step the issue already sits on, so a switch to
	// another workflow hands the issue to the new workflow's handler even when
	// the status key does not change (CHE-7669).
	enterCurrent bool
	// keepRetiredHandler keeps a retired step handler in place so callers like
	// resumeBlocked surface ErrAgentArchived instead of silently restoring the
	// step without a run.
	keepRetiredHandler bool
	// decisionRequestID cites an answered human decision request that accepts
	// moving from a human_by_role step into approved (CHE-12434).
	decisionRequestID pgtype.UUID
	// External PR evidence snapshot captured outside locks and validated under lock.
	prSnapshot     *service.ExternalPREvidenceSnapshot
	prSnapshotOnly bool
	prSnapshotOut  **service.ExternalPREvidenceSnapshot
}

// HandoffAssigneeRequest is the assignee a status move names for its handoff.
type HandoffAssigneeRequest struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// parseHandoffAssignee reads the request's handoff_assignee. It answers 400 and
// reports false for a malformed one; nil in means no override.
func parseHandoffAssignee(w http.ResponseWriter, in *HandoffAssigneeRequest) (*issueworkflow.StepAssignee, bool) {
	if in == nil {
		return nil, true
	}
	switch in.Type {
	case "agent", "squad", "member":
	default:
		writeError(w, http.StatusBadRequest, "handoff_assignee.type must be agent, squad or member")
		return nil, false
	}
	id, err := util.ParseUUID(in.ID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "handoff_assignee.id must be a UUID")
		return nil, false
	}
	return &issueworkflow.StepAssignee{Type: in.Type, ID: id}, true
}

// writeHandoffAssigneeRefusal answers a handoff assignee the assignee gate
// refused. A caller who may not invoke the named agent gets a code that names
// the field; every other refusal keeps the gate's own answer.
func writeHandoffAssigneeRefusal(w http.ResponseWriter, hand *workflowHandoff, status int, msg string) {
	if hand != nil && hand.override && status == http.StatusForbidden {
		writeErrorCode(w, status, "handoff_assignee_not_invocable", msg)
		return
	}
	writeError(w, status, msg)
}

// agentRunOnIssue returns the calling agent's run when it works on this issue,
// nil for members and for runs on other issues. The task id is the
// server-trusted X-Task-ID resolveActor vouched for.
func (h *Handler) agentRunOnIssue(r *http.Request, actorType string, issue db.Issue) *db.AgentTaskQueue {
	if actorType != "agent" {
		return nil
	}
	taskID, err := util.ParseUUID(r.Header.Get("X-Task-ID"))
	if err != nil {
		return nil
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskID)
	if err != nil || task.IssueID != issue.ID {
		return nil
	}
	return &task
}

// handedToAgent names the agent a write hands the issue to: its new agent
// assignee, the leader of its new squad assignee, or a workflow step's
// handler even when that handler already owned the issue. Empty when the
// write leaves the issue with whoever had it.
func (h *Handler) handedToAgent(ctx context.Context, prev db.Issue, params db.UpdateIssueParams, handoff bool) string {
	if !params.AssigneeID.Valid {
		return ""
	}
	if !handoff && params.AssigneeType == prev.AssigneeType && params.AssigneeID == prev.AssigneeID {
		return ""
	}
	switch params.AssigneeType.String {
	case "agent":
		return uuidToString(params.AssigneeID)
	case "squad":
		squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: params.AssigneeID, WorkspaceID: prev.WorkspaceID})
		if err == nil && squad.LeaderID.Valid {
			return uuidToString(squad.LeaderID)
		}
	}
	return ""
}

// handedToAgentIfRun is handedToAgent, kept only when the write will start the
// agent's run. Naming the agent makes the write's issue events skip its event
// wakeups, which is right only when the run delivers the change instead: a
// backlog assignment, a suppressed run or an agent that cannot run would
// otherwise reach the agent through neither. It decides before the write, on
// the issue as the write will leave it.
func (h *Handler) handedToAgentIfRun(r *http.Request, actorType, actorID string, prev db.Issue, params db.UpdateIssueParams, assigneeSupplied, handoff, suppressRun bool) string {
	agent := h.handedToAgent(r.Context(), prev, params, handoff)
	if agent == "" || !h.writeWillRun(r, actorType, actorID, prev, params, assigneeSupplied, handoff, suppressRun) {
		return ""
	}
	return agent
}

// writeWillRun decides before the write whether it starts a run, on the issue
// as the write will leave it.
func (h *Handler) writeWillRun(r *http.Request, actorType, actorID string, prev db.Issue, params db.UpdateIssueParams, assigneeSupplied, handoff, suppressRun bool) bool {
	if suppressRun {
		return false
	}
	next := prev
	if params.AssigneeID.Valid {
		next.AssigneeType, next.AssigneeID = params.AssigneeType, params.AssigneeID
	}
	if params.Status.Valid {
		next.Status = params.Status.String
	}
	assigneeChanged := (assigneeSupplied || handoff) &&
		(prev.AssigneeType.String != next.AssigneeType.String || uuidToString(prev.AssigneeID) != uuidToString(next.AssigneeID))
	_, willRun := h.IssueService.WillEnqueueRun(r.Context(),
		service.IssueTriggerInput{
			Issue:              next,
			PrevStatus:         prev.Status,
			AssigneeChanged:    assigneeChanged || handoff,
			StatusChanged:      prev.Status != next.Status,
			EnteredHandoffStep: handoff,
		},
		h.issueTriggerWriteProbe(r, actorType, actorID, uuidToString(next.WorkspaceID), next),
	)
	return willRun
}

// advanceRunStep moves a run's workflow step along with a status change the
// run made itself, so its next change is judged from where it put the issue.
//
// The step and its role row are one write: a run does not move into a step
// whose role evidence is not stored (CHE-7676, RGS-1). The issue change is
// already committed when this runs, so if the write fails the run is stopped:
// left alive it would work as an author with only its reviewer row. It returns
// an error only when the run could not be stopped either.
func (h *Handler) advanceRunStep(ctx context.Context, run *db.AgentTaskQueue, prev, issue db.Issue, chained bool) error {
	if run == nil || !run.WorkflowStep.Valid || prev.Status == issue.Status || (!chained && !taskRunsForAssignee(issue, run)) {
		return nil
	}
	err := h.advanceRunStepWithRole(ctx, run, issue, chained)
	if err == nil {
		return nil
	}
	slog.Error("workflow: advance run step failed; stopping the run", "task_id", uuidToString(run.ID), "error", err)
	if _, cerr := h.TaskService.CancelTaskWithReason(ctx, run.ID, "workflow role evidence not recorded: "+err.Error(), "workflow_role_unrecorded"); cerr != nil {
		return fmt.Errorf("stop run after failed role write: %w", cerr)
	}
	return nil
}

func (h *Handler) advanceRunStepWithRole(ctx context.Context, run *db.AgentTaskQueue, issue db.Issue, chained bool) error {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if err := qtx.SetTaskWorkflowStep(ctx, db.SetTaskWorkflowStepParams{
		ID:           run.ID,
		WorkflowStep: pgtype.Text{String: issue.Status, Valid: true},
	}); err != nil {
		return err
	}
	if err := service.RecordWorkflowRole(ctx, qtx, issue, *run, issue.Status); err != nil {
		return err
	}
	if chained {
		// The run carried the issue into this step itself and no handoff run
		// started: this row is what a failed-chained-run retry (CHE-7675) reads
		// to tell it from a run dispatched straight into the step.
		details, _ := json.Marshal(map[string]string{"task_id": uuidToString(run.ID), "step": issue.Status})
		if _, err := qtx.CreateActivity(ctx, db.CreateActivityParams{
			ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
			ActorType: pgtype.Text{String: "agent", Valid: true}, ActorID: run.AgentID,
			Action: activityChainedRunEntered, Details: details,
		}); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// stepMovedError explains a refused status change: where the run's step was,
// where the issue is now, and who moved it.
func (h *Handler) stepMovedError(ctx context.Context, issue db.Issue, step string) error {
	resolver := issuestatus.NewResolver(issue.WorkspaceID)
	out := &issueworkflow.StepMovedError{
		IssueIdentifier: h.getIssuePrefix(ctx, issue.WorkspaceID) + "-" + strconv.Itoa(int(issue.Number)),
		Step:            step,
		StepName:        resolver.Name(ctx, h.Queries, step),
		Current:         issue.Status,
		CurrentName:     resolver.Name(ctx, h.Queries, issue.Status),
		MovedBy:         h.lastIssueStatusMover(ctx, issue),
	}
	return out
}

func (h *Handler) lastIssueStatusMover(ctx context.Context, issue db.Issue) string {
	if last, err := h.Queries.GetLastIssueStatusChange(ctx, issue.ID); err == nil && last.ActorID.Valid {
		return h.actorDisplayName(ctx, issue.WorkspaceID, last.ActorType.String, last.ActorID)
	}
	return ""
}

// workflowHandoffBrief renders the brief a handoff's agent or squad will
// read, for the timeline and the handoff confirmation. Members run nothing,
// so they get none. The run itself reads the brief its claim renders.
func (h *Handler) workflowHandoffBrief(ctx context.Context, issue db.Issue, hand *workflowHandoff) string {
	if hand == nil || !issue.AssigneeType.Valid {
		return ""
	}
	if t := issue.AssigneeType.String; t != "agent" && t != "squad" {
		return ""
	}
	in := h.workflowBriefInput(ctx, issue, hand.def, hand.project)
	in.StatusKey = hand.step.StatusKey
	in.Routing = h.routingStep(ctx, issue.WorkspaceID, issue.WorkflowID, hand.project, in.StatusKey)
	brief := issueworkflow.Brief(in)
	if hand.diversityBlocked != nil {
		note := fmt.Sprintf("Moved to blocked (%s): %s", reviewGateDiversityNotSatisfiable, hand.diversityBlocked.Error())
		if brief == "" {
			return note
		}
		return brief + "\n\n" + note
	}
	return brief
}

// workflowBriefInput describes an issue at its current status under its
// project's workflow, for the assignee's brief.
func (h *Handler) workflowBriefInput(ctx context.Context, issue db.Issue, def issueworkflow.Definition, project db.Project) issueworkflow.BriefInput {
	resolver := issuestatus.NewResolver(issue.WorkspaceID)
	return issueworkflow.BriefInput{
		Workflow:        def,
		ProjectName:     project.Title,
		StatusKey:       issue.Status,
		Routing:         h.routingStep(ctx, issue.WorkspaceID, issue.WorkflowID, project, issue.Status),
		IssueIdentifier: h.getIssuePrefix(ctx, issue.WorkspaceID) + "-" + strconv.Itoa(int(issue.Number)),
		StatusName: func(key string) string {
			return resolver.Name(ctx, h.Queries, key)
		},
		EffectiveStatus: func(key string) string {
			return resolver.Effective(ctx, h.Queries, key)
		},
		StatusCategory: func(key string) string {
			return resolver.Category(ctx, h.Queries, key)
		},
		StatusDescription: func(key string) string {
			return resolver.Description(ctx, h.Queries, key)
		},
		HandlerName: func(step issueworkflow.Step) string {
			if !step.HandsOff() {
				return ""
			}
			return h.stepHandlerName(ctx, issue, project, step)
		},
	}
}

// routingStep reports whether the workspace's routing agent handles status for
// the project's workflow (decision 9's AgentFor test). A read error is not a
// routing step: the brief then keeps the status commands.
func (h *Handler) routingStep(ctx context.Context, ws, issueWorkflowID pgtype.UUID, project db.Project, status string) bool {
	cfg, err := loadRoutingAgent(ctx, h.Queries, ws)
	if err != nil {
		return false
	}
	return cfg.AgentFor(service.WorkflowScope(ctx, h.Queries, issueWorkflowID, project), status) != ""
}

// actorDisplayName names an agent, squad or member for a brief. It falls back
// to the actor type so a lookup failure never blocks a handoff.
func (h *Handler) actorDisplayName(ctx context.Context, wsUUID pgtype.UUID, actorType string, id pgtype.UUID) string {
	switch actorType {
	case "agent":
		if agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: wsUUID}); err == nil {
			return agent.Name
		}
	case "squad":
		if squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: id, WorkspaceID: wsUUID}); err == nil {
			return squad.Name
		}
	case "member":
		if user, err := h.Queries.GetUser(ctx, id); err == nil {
			return user.Name
		}
	}
	return actorType
}

// stopPreviousRequested reports whether a write stops the previous assignee's
// runs. Omitted means yes (CHE-12534); only an explicit false keeps them.
func stopPreviousRequested(requested *bool) bool {
	return requested == nil || *requested
}

// stopPreviousAssigneeRuns cancels the active runs of whoever a write took the
// issue from — an agent's runs, or every run made on a squad's behalf — unless
// the caller opted out (see stopPreviousRequested). A write that keeps the
// assignee keeps its run, and the agent making the write keeps its own: that
// run is the one making this write. It returns the ids of the runs it
// cancelled.
//
// It cancels the runs the write found under the issue lock, not the ones it
// finds now: a run the previous assignee got after the commit is work the
// person never saw. Each cancellation is also conditional on the issue not
// belonging to the previous assignee again, so a request that handed the issue
// back in between keeps its run.
func (h *Handler) stopPreviousAssigneeRuns(ctx context.Context, w *workflowWrite, issue db.Issue, actorType, actorID string) []string {
	if w == nil || len(w.stopRuns) == 0 {
		return nil
	}
	var cancelled []string
	actor := service.TaskCancellationActor{Type: actorType}
	if id, err := parseUUIDString(actorID); err == nil {
		actor.ID = id
		actor.Name = h.actorDisplayName(ctx, issue.WorkspaceID, actorType, id)
	}
	for _, task := range w.stopRuns {
		if actorType == "agent" && uuidToString(task.AgentID) == actorID {
			continue
		}
		_, err := h.TaskService.CancelTaskWithResult(ctx, task.ID, service.CancelTaskOptions{
			ClientSupportsDraftRestore: true,
			CancelledBy:                actor,
			UserInitiated:              true,
			UnlessAssignee:             w.stopFrom,
		})
		if err != nil {
			slog.Warn("workflow: cancel previous run failed",
				"issue_id", uuidToString(issue.ID), "task_id", uuidToString(task.ID), "error", err)
			continue
		}
		cancelled = append(cancelled, uuidToString(task.ID))
	}
	return cancelled
}

// assigneeActiveRuns lists the unfinished runs of an issue's assignee on it,
// including deferred work: the agent's own runs, or every run made on a
// squad's behalf. Members run nothing.
func (h *Handler) assigneeActiveRuns(ctx context.Context, q *db.Queries, issue db.Issue) []db.ListAssigneeRunsForHandoffRow {
	if !issue.AssigneeID.Valid {
		return nil
	}
	assigneeType := issue.AssigneeType.String
	if assigneeType != "agent" && assigneeType != "squad" {
		return nil
	}
	tasks, err := q.ListAssigneeRunsForHandoff(ctx, db.ListAssigneeRunsForHandoffParams{
		IssueID: issue.ID, AssigneeType: assigneeType, AssigneeID: issue.AssigneeID,
	})
	if err != nil {
		slog.Warn("workflow: list active tasks failed", "issue_id", uuidToString(issue.ID), "error", err)
		return nil
	}
	return tasks
}

// claimProjectWorkflow renders the issue's project workflow for a task claim,
// or nil when there is nothing to say beyond the runtime's own status rules:
// no project, or Default with no handoffs and no run budget. The issue's assignee gets the
// step's instructions and commands; any other agent working on the issue
// gets the observer brief, so it does not move a step it does not own.
//
// legacyRuntimeRules is true for a daemon that does not advertise
// protocol.DaemonCapabilityWorkflowStatusRulesV1, and stepCommands for one
// that does not advertise protocol.DaemonCapabilityWorkflowStatusMapV1; see
// BriefInput.
func (h *Handler) claimProjectWorkflow(ctx context.Context, issue db.Issue, task *db.AgentTaskQueue, legacyRuntimeRules, stepCommands bool) *TaskProjectWorkflowData {
	def, project, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		slog.Warn("task claim: failed to load project workflow for brief injection",
			"issue_id", uuidToString(issue.ID), "error", err)
		return nil
	}
	if def == nil {
		return nil
	}
	if def.IsDefault && !def.HandsOffAnywhere() {
		// Nothing to say about the workflow, but a budgeted Default still
		// refuses runs at admission, so the run is told its budget.
		if line := h.runBudgetLine(ctx, issue, def); line != "" {
			return &TaskProjectWorkflowData{Brief: line}
		}
		return nil
	}
	in := h.workflowBriefInput(ctx, issue, *def, project)
	in.LegacyRuntimeRules = legacyRuntimeRules
	in.StepCommands = stepCommands
	h.rebindStaleCommentRun(ctx, issue, def, task)
	stepMoved := workflowStepMoved(def, issue.Status, task)
	if stepMoved {
		in.BoundStep = task.WorkflowStep.String
		in.MovedBy = h.lastIssueStatusMover(ctx, issue)
	} else if !taskRunsForAssignee(issue, task) {
		in.Observer = true
		if issue.AssigneeType.Valid && issue.AssigneeID.Valid {
			in.AssigneeName = h.actorDisplayName(ctx, issue.WorkspaceID, issue.AssigneeType.String, issue.AssigneeID)
		}
	}
	return &TaskProjectWorkflowData{
		Brief:     issueworkflow.Brief(in) + h.runBudgetLine(ctx, issue, def),
		StatusMap: !legacyRuntimeRules && !stepCommands,
		stepMoved: stepMoved,
	}
}

// rebindStaleCommentRun binds a claimed comment run to the step the issue sits
// on now (CHE-12408). An author mentions a reviewer and then moves the issue to
// the reviewer's step; the handoff finds the reviewer's queued comment run and
// queues no second one, so that run, still bound to the step the issue left,
// would lock the reviewer out of the verdict move and strand the issue. The run
// is the assignee's own, so it is rebound, in memory for this claim and in the
// row for the status writes it makes. A run of another agent, a run that is not
// a comment run, and a step a direct run already owns stay bound and keep the
// moved-step lockout.
func (h *Handler) rebindStaleCommentRun(ctx context.Context, issue db.Issue, def *issueworkflow.Definition, task *db.AgentTaskQueue) {
	if task == nil || !workflowStepMoved(def, issue.Status, task) || !taskRunsForAssignee(issue, task) ||
		computeTaskKind(*task) != "comment" {
		return
	}
	active, err := h.Queries.ListActiveTasksByIssue(ctx, issue.ID)
	if err != nil {
		slog.Warn("task claim: list active runs failed; stale comment run stays bound",
			"issue_id", uuidToString(issue.ID), "task_id", uuidToString(task.ID), "error", err)
		return
	}
	for _, other := range active {
		if other.ID != task.ID && other.WorkflowStep.String == issue.Status && computeTaskKind(other) == "direct" {
			return
		}
	}
	if err := h.Queries.SetTaskWorkflowStep(ctx, db.SetTaskWorkflowStepParams{WorkflowStep: pgtype.Text{String: issue.Status, Valid: true}, ID: task.ID}); err != nil {
		slog.Warn("task claim: rebind stale comment run failed; it stays bound",
			"issue_id", uuidToString(issue.ID), "task_id", uuidToString(task.ID), "error", err)
		return
	}
	task.WorkflowStep = pgtype.Text{String: issue.Status, Valid: true}
}

// runBudgetLine tells the run how much of the issue's run budget is left
// (CHE-2297 L1b): the runs left, then the tokens used and the runs that
// reported no usage (information only; the budget counts runs). Tokens are
// input plus output; the server cannot see tokens during a run, so the figure
// lags by the runs still in flight. It is empty for a workflow with no budget start, matching guardRunBudget.
func (h *Handler) runBudgetLine(ctx context.Context, issue db.Issue, def *issueworkflow.Definition) string {
	if def.RunBudgetSince.IsZero() {
		return ""
	}
	snap, err := service.LoadRunBudgetSnapshot(ctx, h.Queries, issue)
	if err != nil || !snap.Budgeted {
		if err != nil {
			slog.Warn("task claim: run budget snapshot failed", "issue_id", uuidToString(issue.ID), "error", err)
		}
		return ""
	}
	runs := fmt.Sprintf("Run budget: %d runs left of %d", max(0, snap.RunsLeft), snap.RunsLimit)
	if snap.State == service.RunBudgetWarn {
		if snap.RunsLeft < 0 {
			runs = fmt.Sprintf("Run budget: %d runs over the limit of %d", -snap.RunsLeft, snap.RunsLimit)
		}
		runs += " (warn mode: runs go on)"
	}
	usage, err := h.Queries.GetIssueUsageSummary(ctx, issue.ID)
	if err != nil {
		slog.Warn("task claim: run budget usage failed", "issue_id", uuidToString(issue.ID), "error", err)
		return ""
	}
	unit := "runs"
	if usage.UnreportedTaskCount == 1 {
		unit = "run"
	}
	return fmt.Sprintf("%s; %d tokens used (%d %s unreported).\n",
		runs, usage.TotalInputTokens+usage.TotalOutputTokens, usage.UnreportedTaskCount, unit)
}

// taskRunsForAssignee reports whether a run works on the issue as its
// assignee: the assigned agent's own run, or a run made for the assigned
// squad.
func taskRunsForAssignee(issue db.Issue, task *db.AgentTaskQueue) bool {
	if task == nil || !issue.AssigneeID.Valid {
		return false
	}
	switch issue.AssigneeType.String {
	case "agent":
		return task.AgentID == issue.AssigneeID
	case "squad":
		return task.SquadID == issue.AssigneeID
	}
	return false
}

// workflowHumans gathers the people a "human by role" step can resolve to:
// the issue's requester and the workspace owner. A requester or member project
// lead who has left the workspace is absent: the chain moves on, since the
// stored ids outlive the member row. Other handlers need none of this, so they
// skip the lookups. A workspace with no owner is not an error; a failed lookup
// is, so the write fails instead of leaving the issue unassigned.
func (h *Handler) workflowHumans(ctx context.Context, q *db.Queries, step issueworkflow.Step, project db.Project, workspaceID, requestedByID pgtype.UUID, subject workflowSubject) (issueworkflow.Humans, error) {
	if step.Handler.Type == issueworkflow.HandlerAuthor {
		return authorHumans(ctx, q, workspaceID, subject)
	}
	if step.Handler.Type == issueworkflow.HandlerSameAs {
		return h.sameAsHumans(ctx, q, step, project, workspaceID, requestedByID, subject)
	}
	if step.Handler.Type == issueworkflow.HandlerAgent {
		return issueworkflow.Humans{RoutingAgent: routingAgentFor(ctx, q, workspaceID, subject.WorkflowID, project, step.StatusKey)}, nil
	}
	if step.Handler.Type != issueworkflow.HandlerHumanByRole {
		return issueworkflow.Humans{}, nil
	}
	var humans issueworkflow.Humans
	if requestedByID.Valid {
		member, err := h.isWorkspaceMember(ctx, uuidToString(requestedByID), uuidToString(workspaceID))
		if err != nil {
			return issueworkflow.Humans{}, fmt.Errorf("look up requester membership: %w", err)
		}
		if member {
			humans.Requester = requestedByID
			return humans, nil
		}
	}
	if project.LeadType.String == "member" && project.LeadID.Valid {
		member, err := h.isWorkspaceMember(ctx, uuidToString(project.LeadID), uuidToString(workspaceID))
		if err != nil {
			return issueworkflow.Humans{}, fmt.Errorf("look up project lead membership: %w", err)
		}
		if member {
			return humans, nil
		}
		humans.LeadNotMember = true
	}
	owner, err := h.Queries.GetWorkspaceOwnerUserID(ctx, workspaceID)
	switch {
	case err == nil:
		humans.WorkspaceOwner = owner
	case !errors.Is(err, pgx.ErrNoRows):
		return issueworkflow.Humans{}, fmt.Errorf("look up workspace owner: %w", err)
	}
	return humans, nil
}

// stepHandlerName describes who a step hands the issue to, for briefs.
func (h *Handler) stepHandlerName(ctx context.Context, issue db.Issue, project db.Project, step issueworkflow.Step) string {
	// A brief only names the handler; on a lookup failure it names the fallbacks
	// that need no lookup. The write that matters resolves it again and fails.
	humans, err := h.workflowHumans(ctx, h.Queries, step, project, issue.WorkspaceID, issue.RequestedByID, subjectOf(issue))
	if err != nil {
		slog.Warn("workflow brief: resolve human handler", "issue_id", uuidToString(issue.ID), "error", err)
	}
	t, id, ok := issueworkflow.ResolveHandler(step, project, issue.CreatorType, issue.CreatorID, humans)
	if !ok {
		switch step.Handler.Type {
		case issueworkflow.HandlerProjectLead:
			return "the project lead (none set)"
		case issueworkflow.HandlerCreator:
			return "the issue creator"
		case issueworkflow.HandlerHumanByRole:
			return "a person (none found)"
		case issueworkflow.HandlerAuthor:
			return "the author (none set)"
		case issueworkflow.HandlerReviewer:
			return "a reviewer of another lab (from capability routing)"
		case issueworkflow.HandlerSameAs:
			return "the agent that handled " + step.Handler.Step + " (none found)"
		}
		return ""
	}
	name := h.actorDisplayName(ctx, issue.WorkspaceID, t, id)
	switch step.Handler.Type {
	case issueworkflow.HandlerProjectLead:
		return name + " (project lead)"
	case issueworkflow.HandlerCreator:
		return name + " (issue creator)"
	case issueworkflow.HandlerHumanByRole:
		return name + " (requester, project lead or workspace owner)"
	case issueworkflow.HandlerAuthor:
		return name + " (author)"
	case issueworkflow.HandlerSameAs:
		return name + " (same agent as " + step.Handler.Step + ")"
	}
	return name
}

// chainAfterCommit runs two after-commit publishers in order; either may be nil.
func chainAfterCommit(first, second func()) func() {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	}
	return func() { first(); second() }
}

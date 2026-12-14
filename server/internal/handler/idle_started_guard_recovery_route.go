package handler

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	recoveryReasonChecksRed        = "checks-red"
	recoveryReasonReviewerFailed   = "reviewer-failed"
	recoveryReasonReviewerUnusable = "reviewer-unhealthy"
)

// planRecoveryRoute turns the default redispatch plan of an idle finding into
// the routed plan of an agent_review orphan (CHE-11635 stage 4):
//
//  1. Fresh FAILURE/ERROR on any linked open or draft PR returns the issue to
//     its recorded author, naming every red PR/head. It outranks everything.
//  2. A usable PENDING snapshot is a protected wait: skip is true.
//  3. Proof that stays unknown after one bounded refresh is a named hold, never
//     green.
//  4. With non-red proof (or no PR), a terminally failed or unhealthy assigned
//     reviewer is replaced through the shared pickReviewer contract by a
//     healthy configured reviewer outside every contributor lab; exhaustion is
//     a named hold with the exact diversity prefix.
//
// Any other issue, and a healthy reviewer that merely ended without a verdict,
// keep the default plan. The returned plan never names a prose agent, never
// takes over from the primary author, and still goes through the one recovery
// claim, final admission and independence checks of the workflow writer.
func (h *Handler) planRecoveryRoute(ctx context.Context, issue db.Issue, base recoveryDispatchPlan, now time.Time) (plan recoveryDispatchPlan, skip bool, err error) {
	if issue.Status != statusAgentReview {
		return base, false, nil
	}
	var det recoveryLedgerDetails
	status, red := h.evaluateRecoveryPRProofDetailed(ctx, issue, db.IssueStepWatchdogAction{}, false, &det, now)
	switch status {
	case recoveryProofPending:
		return base, true, nil
	case recoveryProofUnavailable:
		base.RefusalReason = recoveryReasonProofUnavailable
		return base, false, nil
	case recoveryProofRed:
		plan, err = h.authorReturnPlan(ctx, issue, base, red)
		return plan, false, err
	}
	plan, err = h.reviewerRecoveryPlan(ctx, issue, base)
	return plan, false, err
}

// authorReturnPlan routes proven red checks to the recorded author with the
// existing sticky-author contract. An absent or unavailable author, or a
// workflow without an author step, is a named hold, not another agent's work.
func (h *Handler) authorReturnPlan(ctx context.Context, issue db.Issue, base recoveryDispatchPlan, red []recoveryHeadEntry) (recoveryDispatchPlan, error) {
	def, _, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		return base, err
	}
	toStatus := ""
	if def != nil {
		for _, step := range def.Steps {
			if step.Handler.Type != issueworkflow.HandlerAuthor {
				continue
			}
			if toStatus == "" || step.StatusKey == "in_progress" {
				toStatus = step.StatusKey
			}
		}
	}
	if toStatus == "" {
		base.RefusalReason = recoveryReasonMissingHandler
		return base, nil
	}
	humans, err := authorHumans(ctx, h.Queries, issue.WorkspaceID, subjectOf(issue))
	if err != nil {
		return base, err
	}
	authorID := humans.AuthorID
	if humans.AuthorType != issueworkflow.HandlerAgent || !authorID.Valid ||
		!h.recoveryTargetUsable(ctx, issue.WorkspaceID, issueworkflow.HandlerAgent, authorID) {
		base.RefusalReason = recoveryReasonMissingAuthor
		return base, nil
	}
	base.ToStatus = toStatus
	base.Target = recoveryTarget{Type: issueworkflow.HandlerAgent, ID: util.UUIDToString(authorID)}
	base.Reason = recoveryReasonChecksRed + ":" + formatRecoveryHeadVector(red)
	return base, nil
}

// reviewerHealthy is the canonical reviewer health predicate for recovery:
// not archived, not scheduling-paused, the shared background reachability rule,
// and the shared agent readiness verdict (provider hold, provider breaker,
// runtime state).
func (h *Handler) reviewerHealthy(ctx context.Context, agent db.Agent) bool {
	if agent.ArchivedAt.Valid || agent.SchedulingPausedAt.Valid {
		return false
	}
	if !h.recoveryTargetUsable(ctx, agent.WorkspaceID, issueworkflow.HandlerAgent, agent.ID) {
		return false
	}
	verdict, err := service.AgentReadiness(ctx, h.runtimeLookup(metrics.RuntimeLookupSourceOther), agent)
	return err == nil && verdict.Ready()
}

// reviewerRecoveryPlan keeps the default plan for a healthy reviewer that ended
// without a verdict. A terminally failed or unhealthy assigned reviewer is
// replaced by pickReviewer's healthy independent choice, preferring a reviewer
// other than the one that just failed.
func (h *Handler) reviewerRecoveryPlan(ctx context.Context, issue db.Issue, base recoveryDispatchPlan) (recoveryDispatchPlan, error) {
	if issue.AssigneeType.String != issueworkflow.HandlerAgent || !issue.AssigneeID.Valid {
		return base, nil
	}
	current, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return base, err
	}
	healthy := err == nil && h.reviewerHealthy(ctx, current)
	failed := h.assignedReviewerFailed(ctx, issue)
	if healthy && !failed {
		return base, nil
	}
	reason := recoveryReasonReviewerUnusable
	if healthy {
		reason = recoveryReasonReviewerFailed
	}

	pick := func(excludeCurrent bool) (pgtype.UUID, error) {
		g, err := h.loadReviewerGuard(ctx, h.Queries, issue.ID)
		if err != nil {
			return pgtype.UUID{}, err
		}
		g.admit = func(ctx context.Context, agent db.Agent) bool {
			if excludeCurrent && agent.ID == issue.AssigneeID {
				return false
			}
			return h.reviewerHealthy(ctx, agent)
		}
		id, found, refusal := h.pickReviewer(ctx, h.Queries, issue.WorkspaceID, issue.Title, issue.ParentIssueID, g)
		var independence *ReviewIndependenceError
		switch {
		case errors.As(refusal, &independence):
			return pgtype.UUID{}, independence
		case refusal != nil:
			return pgtype.UUID{}, refusal
		case !found || !id.Valid:
			return pgtype.UUID{}, g.refusal("blocker: no healthy configured reviewer is available")
		}
		return id, nil
	}

	id, err := pick(true)
	var independence *ReviewIndependenceError
	if errors.As(err, &independence) && healthy {
		// The crashed reviewer is still healthy and independent: when nobody
		// else qualifies it takes the one recovery run.
		id, err = pick(false)
	}
	switch {
	case errors.As(err, &independence):
		base.RefusalReason = diversityHoldReason(independence)
		return base, nil
	case err != nil:
		return base, err
	}
	base.ToStatus = issue.Status
	base.Target = recoveryTarget{Type: issueworkflow.HandlerAgent, ID: util.UUIDToString(id)}
	base.Reason = reason
	return base, nil
}

// assignedReviewerFailed reports whether the newest terminal run of the issue
// is a failed run of the currently assigned reviewer (for example exit 143).
func (h *Handler) assignedReviewerFailed(ctx context.Context, issue db.Issue) bool {
	last, err := h.Queries.GetLatestRecoverySourceTask(ctx, issue.ID)
	if err != nil || last.Status != "failed" {
		return false
	}
	task, err := h.Queries.GetAgentTask(ctx, last.ID)
	return err == nil && task.AgentID == issue.AssigneeID
}

// diversityHoldReason is the hold reason of an exhausted reviewer pool: always
// the exact review-gate prefix, followed by the exhausted constraints.
func diversityHoldReason(e *ReviewIndependenceError) string {
	reason := strings.TrimSpace(e.Reason)
	if strings.HasPrefix(reason, reviewGateDiversityNotSatisfiable) {
		return reason
	}
	if reason == "" {
		return reviewGateDiversityNotSatisfiable
	}
	return reviewGateDiversityNotSatisfiable + ": " + reason
}

package handler

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// reviewerCandidateScope names the universe a reviewer exhaustion applied to:
// the original independent reviewer plus its one route, intersected with the
// configured reviewer pool. A healthy reviewer outside the route is not in it.
const reviewerCandidateScope = "original_plus_route_intersect_reviewer_pool"

// failoverOutcome is a selector decision waiting to be persisted with the
// write that commits the handoff it explains (CHE-11539).
type failoverOutcome struct {
	decision service.FailoverDecision
	step     string
	refusal  service.FailoverRefusalEvidence
}

// failoverState is the part of a handoff that a locked re-decision must
// reproduce: the selection fingerprint with its candidate evidence. Two
// handoffs with equal state were decided against the same config, health and
// head evidence.
func (h *workflowHandoff) failoverState() string {
	if h == nil {
		return ""
	}
	if h.diversityBlocked != nil && h.diversityBlocked.failover != nil {
		return "blocked:" + failoverFingerprintDigest(*h.diversityBlocked.failover)
	}
	if h.failover != nil {
		return "selected:" + failoverFingerprintDigest(h.failover.decision)
	}
	return ""
}

// recordFailover persists the durable decision and its workflow_failover
// activity in the transaction that commits the handoff. It must run after every
// write that bumps the issue revision: the decision belongs to the revision the
// handoff commits at. Any error rolls the whole write back.
func (w *workflowWrite) recordFailover(ctx context.Context, q *db.Queries, moved db.Issue) (db.Issue, error) {
	if w == nil || w.handoff == nil {
		return moved, nil
	}
	out := w.handoff.failover
	if cause := w.handoff.diversityBlocked; cause != nil && cause.failover != nil {
		out = &failoverOutcome{
			decision: *cause.failover,
			step:     statusAgentReview,
			refusal: service.FailoverRefusalEvidence{
				RefusalCode:    reasonCodeReviewerPoolExhaustedByBreaker,
				CandidateScope: reviewerCandidateScope,
			},
		}
	}
	if out == nil {
		return moved, nil
	}
	// A snapshot that changed while nothing else on the issue did lands on a
	// revision that already has a decision: it takes a new one, keeping both.
	if _, err := q.GetWorkflowDispatchDecisionByRevision(ctx, db.GetWorkflowDispatchDecisionByRevisionParams{IssueID: moved.ID, HandoffRevision: moved.Revision}); err == nil {
		rev, err := q.BumpIssueRevisionForDecision(ctx, db.BumpIssueRevisionForDecisionParams{ID: moved.ID, WorkspaceID: moved.WorkspaceID})
		if err != nil {
			return moved, err
		}
		moved.Revision = rev
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return moved, err
	}
	var actorID pgtype.UUID
	if id, err := util.ParseUUID(w.entry.actorID); err == nil {
		actorID = id
	}
	_, err := service.PersistWorkflowFailoverDecision(ctx, q, moved, out.decision, out.step, out.refusal, w.entry.actorType, actorID)
	return moved, err
}

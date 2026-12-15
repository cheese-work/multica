package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	reasonCodeReviewerPoolExhaustedByBreaker = "reviewer_pool_exhausted_by_breaker"
	reviewerPoolExhaustedByBreakerReason     = reviewGateDiversityNotSatisfiable + ": reviewer pool exhausted by breaker"
)

// isBreakerExhausted reports the typed breaker-exhaustion cause.
func (e *ReviewIndependenceError) isBreakerExhausted() bool {
	return e != nil && e.ReasonCode == reasonCodeReviewerPoolExhaustedByBreaker
}

// failoverReviewerFinal applies the workflow_failover route of the original
// automatic reviewer (CHE-11538) through the shared selector, so health,
// authority and independence predicates are the selector's, not a copy. The
// candidate universe is the original plus its single route intersected with the
// configured reviewer pool. It returns the final reviewer, or a typed refusal
// when no candidate is eligible after the original was held by its provider
// breaker. A nil refusal with the original ID means baseline semantics. Behind
// the internal seam.
func (h *Handler) failoverReviewerFinal(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, title string, parentID pgtype.UUID, g *reviewerGuard, original pgtype.UUID) (pgtype.UUID, *ReviewIndependenceError, error) {
	if !original.Valid || !g.issueID.Valid {
		return original, nil, nil
	}
	ws, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return original, nil, err
	}
	var settings map[string]any
	if len(ws.Settings) > 0 {
		_ = json.Unmarshal(ws.Settings, &settings)
	}
	issue, err := q.GetIssue(ctx, g.issueID)
	if err != nil {
		return original, nil, err
	}
	pool := map[string]bool{}
	for _, entry := range capabilityrouting.FromSettings(settings) {
		for _, id := range entry.Reviewers {
			pool[id] = true
		}
	}
	dec, err := service.SelectWorkflowFailover(ctx, q, service.FailoverSelectInput{
		WorkspaceID:    workspaceID,
		IssueID:        g.issueID,
		ProjectID:      issue.ProjectID,
		ParentID:       parentID,
		Title:          title,
		Step:           statusAgentReview,
		IsReview:       true,
		PrimaryAgentID: original,
		AccountableID:  original,
		Reviewer: &service.FailoverReviewerFilter{
			Values:       g.values,
			AuthorIDs:    g.authorIDs,
			AuthorValues: g.authorValues,
			AllowedPool:  pool,
		},
		ExternalEvidence: g.snapshot,
	})
	switch {
	case errors.Is(err, service.ErrExternalEvidenceMissing), errors.Is(err, service.ErrExternalEvidenceChanged):
		return original, nil, errWorkflowChanged
	case err != nil:
		return original, nil, err
	}
	g.failover = nil
	if service.FailoverDecisionRecordable(dec) {
		kept := dec
		g.failover = &kept
	}
	switch {
	case dec.Rerouted:
		return dec.SelectedAgentID, nil, nil
	case dec.Reason == service.FailoverReasonProviderDiversityNotSatisfiable:
		refusal := g.refusal(reviewerPoolExhaustedByBreakerReason)
		refusal.ReasonCode = reasonCodeReviewerPoolExhaustedByBreaker
		refusal.Fingerprint = failoverFingerprintDigest(dec)
		kept := dec
		refusal.failover = &kept
		return pgtype.UUID{}, refusal, nil
	}
	return original, nil, nil
}

// failoverAuthorFinal applies the workflow_failover route of the final
// automatic author through the shared selector (CHE-11538). Without a healthy
// route member the original stays, as in baseline. Behind the internal seam.
func (h *Handler) failoverAuthorFinal(ctx context.Context, q *db.Queries, issue db.Issue, step string, original pgtype.UUID, caller workflowCaller) (pgtype.UUID, *service.FailoverDecision, error) {
	if !original.Valid {
		return original, nil, nil
	}
	dec, err := service.SelectWorkflowFailover(ctx, q, service.FailoverSelectInput{
		WorkspaceID:      issue.WorkspaceID,
		IssueID:          issue.ID,
		ProjectID:        issue.ProjectID,
		ParentID:         issue.ParentIssueID,
		Title:            issue.Title,
		Step:             step,
		PrimaryAgentID:   original,
		AccountableID:    original,
		ActorType:        caller.actorType,
		ActorID:          caller.actorID,
		OriginatorUserID: caller.originator,
	})
	if err != nil {
		return original, nil, err
	}
	var recorded *service.FailoverDecision
	if service.FailoverDecisionRecordable(dec) {
		recorded = &dec
	}
	if dec.Rerouted {
		return dec.SelectedAgentID, recorded, nil
	}
	return original, recorded, nil
}

// failoverFingerprintDigest digests the decision's fingerprint and candidate
// evidence, without the observation time, for exhaustion idempotence.
func failoverFingerprintDigest(dec service.FailoverDecision) string {
	raw, _ := json.Marshal(struct {
		F service.FailoverSelectionFingerprint
		C []service.FailoverCandidateEvidence
	}{dec.Fingerprint, dec.Candidates})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

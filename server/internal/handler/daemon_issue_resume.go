package handler

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	issueResumeReasonResumed         = "resumed"
	issueResumeReasonNoPriorSession  = "no_prior_session"
	issueResumeReasonForceFresh      = "force_fresh"
	issueResumeReasonRuntimeMismatch = "runtime_mismatch"
	issueResumeReasonClaudeCacheTTL  = "claude_cache_ttl"
	issueResumeReasonModelCacheTTL   = "model_cache_ttl"
	issueResumeReasonLeaderTooLarge  = "leader_too_large"
	issueResumeReasonTaintRefused    = "taint_refused"
)

type issueResumeInput struct {
	ForceFresh       bool
	HasPriorSession  bool
	SameRuntime      bool
	ClaudeCacheStale bool
	ModelCacheStale  bool
	LeaderTooLarge   bool
	TaintInherited   bool
}

// issueResumeDecision resolves whether an issue follow-up claim resumes a prior
// session and returns the bounded reason for telemetry (CHE-3246).
func issueResumeDecision(in issueResumeInput) (bool, string) {
	switch {
	case in.ForceFresh:
		return false, issueResumeReasonForceFresh
	case !in.HasPriorSession:
		return false, issueResumeReasonNoPriorSession
	case !in.SameRuntime:
		return false, issueResumeReasonRuntimeMismatch
	case in.ClaudeCacheStale:
		return false, issueResumeReasonClaudeCacheTTL
	case in.ModelCacheStale:
		return false, issueResumeReasonModelCacheTTL
	case in.LeaderTooLarge:
		return false, issueResumeReasonLeaderTooLarge
	case !in.TaintInherited:
		return false, issueResumeReasonTaintRefused
	default:
		return true, issueResumeReasonResumed
	}
}

func issueStepChanged(priorWorkflowStep pgtype.Text, currentStep string) bool {
	return priorWorkflowStep.Valid && priorWorkflowStep.String != "" && currentStep != "" && priorWorkflowStep.String != currentStep
}

// recordSessionResumeDecision stores the issue-claim resume decision on the
// claimed run so run provenance can show a session-reuse hit or miss. Best
// effort: a failed write leaves the columns NULL and the claim succeeds.
func (h *Handler) recordSessionResumeDecision(ctx context.Context, task *db.AgentTaskQueue, reason string, stepChanged bool) {
	rows, err := h.Queries.SetTaskSessionResumeDecision(ctx, db.SetTaskSessionResumeDecisionParams{
		ID:                       task.ID,
		RuntimeID:                task.RuntimeID,
		DispatchedAt:             task.DispatchedAt,
		SessionResumeReason:      pgtype.Text{String: reason, Valid: true},
		SessionResumeStepChanged: pgtype.Bool{Bool: stepChanged, Valid: true},
	})
	if err != nil || rows != 1 {
		slog.Warn("daemon claim: could not record the session resume decision",
			"task_id", uuidToString(task.ID), "rows", rows, "error", err)
	}
}

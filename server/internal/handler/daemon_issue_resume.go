package handler

import "github.com/jackc/pgx/v5/pgtype"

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

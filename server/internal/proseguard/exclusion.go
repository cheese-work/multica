package proseguard

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	gitHexSHARe = regexp.MustCompile(`^[0-9a-fA-F]{40}(?:[0-9a-fA-F]{24})?$`)
	sha256HexRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

func isAllowedExclusionReason(reason string) bool {
	switch reason {
	case ExclusionMergeCommit, ExclusionVerifiedUpstreamImport, ExclusionUnchangedHistory, ExclusionHumanControl:
		return true
	default:
		return false
	}
}

// validateExclusion verifies that excl names one of the four contract-allowed
// exclusion reasons and carries the required caller provenance evidence.
func validateExclusion(excl *ExclusionProvenance, managedRun bool, rawSHA256 string, hasBytes bool) *CandidateError {
	if excl == nil {
		return nil
	}
	if !isAllowedExclusionReason(excl.Reason) {
		return &CandidateError{
			Code:    "invalid-exclusion-reason",
			Message: fmt.Sprintf("exclusion_reason %q is not one of merge_commit, verified_upstream_import, unchanged_history or human_control", excl.Reason),
		}
	}
	switch excl.Reason {
	case ExclusionHumanControl:
		if managedRun {
			return &CandidateError{
				Code:    "invalid-exclusion-provenance",
				Message: "human_control exclusion is not valid inside a daemon-managed agent run",
			}
		}
	case ExclusionMergeCommit:
		if !gitHexSHARe.MatchString(excl.CommitSHA) || len(excl.ParentSHAs) < 2 {
			return &CandidateError{
				Code:    "invalid-exclusion-provenance",
				Message: "merge_commit exclusion requires a verified commit_sha and at least two parent_shas",
			}
		}
		for _, p := range excl.ParentSHAs {
			if !gitHexSHARe.MatchString(p) {
				return &CandidateError{
					Code:    "invalid-exclusion-provenance",
					Message: "merge_commit exclusion parent_shas must be full hex commit SHAs",
				}
			}
		}
	case ExclusionVerifiedUpstreamImport:
		if !gitHexSHARe.MatchString(excl.CommitSHA) || strings.TrimSpace(excl.VerifiedRef) == "" || !gitHexSHARe.MatchString(excl.VerifiedRefSHA) {
			return &CandidateError{
				Code:    "invalid-exclusion-provenance",
				Message: "verified_upstream_import exclusion requires commit_sha, verified_ref and verified_ref_sha",
			}
		}
	case ExclusionUnchangedHistory:
		if !sha256HexRe.MatchString(excl.BaseSHA256) && !gitHexSHARe.MatchString(excl.CommitSHA) {
			return &CandidateError{
				Code:    "invalid-exclusion-provenance",
				Message: "unchanged_history exclusion requires verified base_sha256 or commit_sha",
			}
		}
		if hasBytes && excl.BaseSHA256 != "" && !strings.EqualFold(excl.BaseSHA256, rawSHA256) {
			return &CandidateError{
				Code:    "invalid-exclusion-provenance",
				Message: "unchanged_history base_sha256 does not match candidate bytes",
			}
		}
	}
	return nil
}

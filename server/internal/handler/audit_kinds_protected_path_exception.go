package handler

import (
	"strings"
	"time"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Audit kinds for protected-path exception grants (CHE-13084). The paths and
// the branch are not secrets; the commit and the end time say what was allowed.
func init() {
	spec := auditKindSpec{
		TargetType: "issue",
		Allow:      []string{"grant_id", "name", "repo_id", "branch", "head_sha", "paths", "expires_at", "revoked"},
		Text:       []string{"reason"},
	}
	// A workflows:write mint (CHE-13226) adds the issue and the permissions asked.
	mint := spec
	mint.Allow = append(append([]string{}, spec.Allow...), "issue_id", "permissions", "pushed_sha", "workflow_paths")
	// "authorized" is written before GitHub is asked; "minted" only once a token exists.
	auditKinds["issue.protected_path_exception.workflows_token_authorized"] = mint
	auditKinds["issue.protected_path_exception.workflows_token_minted"] = mint
	// The approved content is recorded once by the push broker (CHE-13227).
	pins := spec
	pins.Allow = append(append([]string{}, spec.Allow...), "issue_id", "pinned_sha", "pinned_paths")
	auditKinds["issue.protected_path_exception.pins_recorded"] = pins
	for _, kind := range []string{"issue.protected_path_exception.create", "issue.protected_path_exception.revoke"} {
		auditKinds[kind] = spec
	}
}

// protectedPathExceptionAuditFields snapshots one exception grant.
func protectedPathExceptionAuditFields(g db.RunCapabilityGrant, name string) map[string]any {
	return map[string]any{
		"grant_id": uuidToString(g.ID), "name": name, "repo_id": g.PinnedRepoID.String, "branch": g.PinnedBranch.String,
		"head_sha": g.PinnedHeadSha.String, "paths": strings.Join(g.PinnedPaths, ","),
		"expires_at": g.ExpiresAt.Time.UTC().Format(time.RFC3339), "revoked": g.RevokedAt.Valid,
		"reason": g.Reason,
	}
}

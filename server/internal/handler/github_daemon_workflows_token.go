package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Exception-bound workflows:write push tokens (CHE-13226).
//
// GitHub refuses a push that changes .github/workflows/** unless the token
// carries workflows:write. The ordinary push set never does. The server mints
// that one extra permission only when the request names a live, owner-approved
// protected-path exception (CHE-13084) of this task's issue, repository and
// branch whose pinned paths name the workflows directory. The token holds
// contents:write and workflows:write on the one repository, nothing else, and
// the broker revokes it when the push ends.

const workflowsDirSegments = ".github/workflows"

// daemonWorkflowsPermissions reports whether permissions is exactly the
// exception-bound set. daemonGitHubTokenPermissionsAllowed stays false for it:
// no plain push or read request can carry workflows.
func daemonWorkflowsPermissions(permissions map[string]string) bool {
	return len(permissions) == 2 && permissions["contents"] == "write" && permissions["workflows"] == "write"
}

// requestsWorkflows reports whether a request asks for the workflows
// permission at any level.
func requestsWorkflows(permissions map[string]string) bool {
	_, ok := permissions["workflows"]
	return ok
}

// exceptionNamesWorkflows reports whether a pinned path pattern names a file
// below .github/workflows. A broader pattern such as .github/** does not
// qualify: the owner must have approved the workflows directory by name.
func exceptionNamesWorkflows(pattern string) bool {
	rest, ok := strings.CutPrefix(pattern, workflowsDirSegments+"/")
	return ok && rest != "" && !strings.HasPrefix(rest, "/")
}

// workflowsTokenGrantRefusal says why a grant cannot back a workflows token, or
// returns "" when it can. The grant is already known live (the query filters
// revoked and expired rows); the time check is repeated so the rule holds when
// the caller's clock and the database's differ.
func workflowsTokenGrantRefusal(g db.RunCapabilityGrant, repoID int64, branch string, now time.Time) string {
	switch {
	case g.RevokedAt.Valid || !g.ExpiresAt.Time.After(now):
		return "the protected-path exception is expired or revoked; ask the owner for a new one"
	case g.PinnedRepoID.String != strconv.FormatInt(repoID, 10):
		return "the protected-path exception covers another repository"
	case !validExceptionBranch(branch) || g.PinnedBranch.String != branch:
		return "the protected-path exception covers another branch"
	}
	for _, p := range g.PinnedPaths {
		if exceptionNamesWorkflows(p) {
			return ""
		}
	}
	return "the protected-path exception does not name .github/workflows/**; ask the owner to allow those paths by name"
}

// authorizeWorkflowsToken checks the exception a workflows token request names
// and audits the authorization. It writes the refusal itself and returns false
// when the token must not be minted.
func (h *Handler) authorizeWorkflowsToken(w http.ResponseWriter, r *http.Request, task db.AgentTaskQueue, workspace db.Workspace, req daemonGitHubTokenRequest, refuse func(string)) bool {
	if !task.IssueID.Valid {
		refuse("a workflows token needs a task on an issue")
		return false
	}
	exceptionID, err := parseUUIDStrict(req.ExceptionID)
	if err != nil {
		refuse("a workflows token request must name the protected-path exception (exception_id)")
		return false
	}
	grant, err := h.Queries.GetLiveProtectedPathExceptionForIssue(r.Context(), db.GetLiveProtectedPathExceptionForIssueParams{
		ID: exceptionID, WorkspaceID: workspace.ID, IssueID: task.IssueID, Scope: exceptionScopePrefix + defaultExceptionPolicy,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		refuse("no live protected-path exception of this issue matches; workflows:write is minted only for an owner-approved exception")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the protected-path exception")
		return false
	}
	if msg := workflowsTokenGrantRefusal(grant, req.RepositoryID, req.Branch, time.Now()); msg != "" {
		refuse(msg)
		return false
	}
	fields := protectedPathExceptionAuditFields(grant, exceptionPolicyName(grant))
	fields["issue_id"] = uuidToString(task.IssueID)
	fields["permissions"] = "contents:write,workflows:write"
	actor := auditActor{Type: "agent", ID: task.AgentID, TaskID: task.ID, Source: "daemon"}
	if err := h.writeAudit(r.Context(), h.Queries, r, auditInput{
		Kind: "issue.protected_path_exception.workflows_token", WorkspaceID: workspace.ID, TargetID: task.IssueID, After: fields, Actor: &actor,
	}); err != nil {
		writeAuditFailure(w, r, err, "issue.protected_path_exception.workflows_token")
		return false
	}
	return true
}

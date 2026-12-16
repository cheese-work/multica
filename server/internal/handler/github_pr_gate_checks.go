package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

// pullRequestGateChecksResponse is the CHE-12341 contract: the check results the
// in_review gate needs. The server returns facts; the caller owns the rule.
type pullRequestGateChecksResponse struct {
	Repo    string `json:"repo"`
	PR      int32  `json:"pr"`
	HeadSHA string `json:"head_sha"`
	IssueID string `json:"issue_id"`
	Linked  bool   `json:"linked"`
	service.GateChecksResult
}

// GetPullRequestGateChecks (GET /api/github/pull-requests/gate-checks) returns
// whether the newest checks of a stored pull request head are green and whether
// the security-gate status succeeded. Members and agents read it alike. 400: a
// bad repo, pr, head or issue. 404: the PR is not stored or the issue does not
// exist. 409: the issue is not linked to the PR.
func (h *Handler) GetPullRequestGateChecks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo := q.Get("repo")
	m := signersRepoRe.FindStringSubmatch(repo)
	if m == nil {
		writeError(w, http.StatusBadRequest, "repo must be owner/name")
		return
	}
	number, err := strconv.ParseInt(q.Get("pr"), 10, 32)
	if err != nil || number < 1 {
		writeError(w, http.StatusBadRequest, "pr must be a positive number")
		return
	}
	head := q.Get("head")
	if !signersHeadRe.MatchString(head) {
		writeError(w, http.StatusBadRequest, "head must be a full 40-character commit SHA")
		return
	}
	head = strings.ToLower(head)
	issueRef := q.Get("issue")
	if issueRef == "" {
		writeError(w, http.StatusBadRequest, "issue is required")
		return
	}
	issue, ok := h.loadIssueForUser(w, r, issueRef)
	if !ok {
		return
	}
	result, err := service.PullRequestGateChecks(r.Context(), h.Queries, service.MergeCandidate{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Owner: m[1], Repo: m[2], Number: int32(number), HeadSHA: head,
	})
	switch {
	case errors.Is(err, service.ErrSignersPRNotStored):
		writeError(w, http.StatusNotFound, "pull request not found")
		return
	case errors.Is(err, service.ErrSignersIssueNotLinked):
		writeError(w, http.StatusConflict, "issue is not linked to the pull request")
		return
	case err != nil:
		slog.Error("pr gate checks: read", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read gate checks")
		return
	}
	writeJSON(w, http.StatusOK, pullRequestGateChecksResponse{
		Repo: repo, PR: int32(number), HeadSHA: head, IssueID: util.UUIDToString(issue.ID), Linked: true, GateChecksResult: result,
	})
}

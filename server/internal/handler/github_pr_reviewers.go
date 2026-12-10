package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

// pullRequestReviewersResponse is the CHE-12340 contract: the reviewer agents to
// request for a PR. The server names them; the caller only posts the request.
type pullRequestReviewersResponse struct {
	Repo    string `json:"repo"`
	PR      int32  `json:"pr"`
	IssueID string `json:"issue_id"`
	service.PullRequestReviewersResult
}

// GetPullRequestReviewers (GET /api/github/pull-requests/reviewers) returns the
// reviewer agents capability routing picks for a stored pull request: agents of
// a lab other than the PR author's (RGS-1), in routing order. Members and
// agents read it alike. 400: a bad repo, pr or issue. 404: the PR is not stored
// or the issue does not exist. 409: the issue is not linked to the PR (code
// issue_not_linked), or no cross-lab reviewer is available (code
// provider_diversity_not_satisfiable; the error text starts with
// "review-gate: provider diversity not satisfiable").
func (h *Handler) GetPullRequestReviewers(w http.ResponseWriter, r *http.Request) {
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
	issueRef := q.Get("issue")
	if issueRef == "" {
		writeError(w, http.StatusBadRequest, "issue is required")
		return
	}
	issue, ok := h.loadIssueForUser(w, r, issueRef)
	if !ok {
		return
	}
	result, err := service.PullRequestReviewers(r.Context(), h.Queries, service.MergeCandidate{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Owner: m[1], Repo: m[2], Number: int32(number),
	})
	switch {
	case errors.Is(err, service.ErrSignersPRNotStored):
		writeError(w, http.StatusNotFound, "pull request not found")
		return
	case errors.Is(err, service.ErrSignersIssueNotLinked):
		writeErrorCode(w, http.StatusConflict, "issue_not_linked", "issue is not linked to the pull request")
		return
	case errors.Is(err, service.ErrProviderDiversityNotSatisfiable):
		writeErrorCode(w, http.StatusConflict, "provider_diversity_not_satisfiable", err.Error())
		return
	case err != nil:
		slog.Error("pr reviewers: route", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to route reviewers")
		return
	}
	writeJSON(w, http.StatusOK, pullRequestReviewersResponse{
		Repo: repo, PR: int32(number), IssueID: util.UUIDToString(issue.ID), PullRequestReviewersResult: result,
	})
}

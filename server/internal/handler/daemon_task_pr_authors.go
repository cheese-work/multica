package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// daemonPRAuthorsResponse is what a run's broker needs to refuse merging a PR
// that the run's own agent wrote or continued.
type daemonPRAuthorsResponse struct {
	MergerAgentID  string   `json:"merger_agent_id"`
	AuthorAgentIDs []string `json:"author_agent_ids"`
	AuthorSource   string   `json:"author_source"`
}

// GetDaemonTaskPRAuthors (GET /api/daemon/tasks/{taskId}/pr-authors) returns
// the agents recorded as authors of a stored PR's head and the agent that runs
// the task asking. The PR must be linked to the task's own issue, so a run
// reads authorship only for a PR of the issue it works on. 400: bad repo, pr or
// head. 404: the PR is not stored. 409: the task has no issue, or the issue is
// not linked to the PR. The server returns facts; the broker applies the rule.
func (h *Handler) GetDaemonTaskPRAuthors(w http.ResponseWriter, r *http.Request) {
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	q := r.URL.Query()
	m := signersRepoRe.FindStringSubmatch(q.Get("repo"))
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
	if !task.IssueID.Valid {
		writeError(w, http.StatusConflict, "the task has no issue")
		return
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		slog.Error("pr authors: begin", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read authors")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	wsID := parseUUID(workspaceID)
	candidate := service.MergeCandidate{
		WorkspaceID: wsID, IssueID: task.IssueID, Owner: m[1], Repo: m[2],
		Number: int32(number), HeadSHA: strings.ToLower(head),
	}
	// The server's snapshot must be of the head being merged: an author record
	// of an older head says nothing about the requested one.
	if pull, perr := qtx.GetGitHubPullRequest(ctx, db.GetGitHubPullRequestParams{WorkspaceID: wsID, RepoOwner: m[1], RepoName: m[2], PrNumber: int32(number)}); perr == nil && !strings.EqualFold(pull.HeadSha, head) {
		writeError(w, http.StatusConflict, "the stored pull request is at a different head; wait for the server to catch up")
		return
	}
	result, err := service.PullRequestSigners(ctx, tx, qtx, candidate, CommentProtectionOn)
	switch {
	case errors.Is(err, service.ErrSignersPRNotStored):
		writeError(w, http.StatusNotFound, "pull request not found")
		return
	case errors.Is(err, service.ErrSignersIssueNotLinked):
		writeError(w, http.StatusConflict, "the task's issue is not linked to the pull request")
		return
	case err != nil:
		slog.Error("pr authors: read", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read authors")
		return
	}
	// Signers' author IDs hold the PR opener when commit identities decide the
	// lab set, so add every agent that ran a work step on the issue (or authored
	// a linked PR), whatever the lab mapping says: all of them wrote or may have
	// continued the head.
	rv, err := service.ReviewValuesForWorkspace(ctx, tx, wsID)
	if err == nil {
		var contributors []service.IssueAuthor
		if contributors, err = service.IssueAuthors(ctx, qtx, task.IssueID, rv.AgentValue); err == nil {
			for _, a := range contributors {
				if !slices.Contains(result.AuthorAgentIDs, a.AgentID) {
					result.AuthorAgentIDs = append(result.AuthorAgentIDs, a.AgentID)
				}
			}
		}
	}
	if err != nil {
		slog.Error("pr authors: contributors", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read authors")
		return
	}
	slices.Sort(result.AuthorAgentIDs)
	ids := result.AuthorAgentIDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, daemonPRAuthorsResponse{
		MergerAgentID: util.UUIDToString(task.AgentID), AuthorAgentIDs: ids, AuthorSource: result.AuthorSource,
	})
}

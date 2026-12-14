package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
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
	result, err := service.PullRequestSigners(ctx, tx, h.Queries.WithTx(tx), service.MergeCandidate{
		WorkspaceID: parseUUID(workspaceID), IssueID: task.IssueID, Owner: m[1], Repo: m[2],
		Number: int32(number), HeadSHA: strings.ToLower(head),
	}, CommentProtectionOn)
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
	ids := result.AuthorAgentIDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, http.StatusOK, daemonPRAuthorsResponse{
		MergerAgentID: util.UUIDToString(task.AgentID), AuthorAgentIDs: ids, AuthorSource: result.AuthorSource,
	})
}

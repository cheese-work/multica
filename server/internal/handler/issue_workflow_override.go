package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Per-issue workflow override (CHE-1986). An issue follows its own workflow
// when issue.workflow_id is set, otherwise its project's. issueworkflow.ForIssue
// is the one resolver.

// SetIssueWorkflowRequest sets or clears an issue's workflow override.
type SetIssueWorkflowRequest struct {
	// WorkflowID is the workflow the issue follows; an explicit null returns
	// it to its project's workflow. A body without the field is rejected.
	WorkflowID *string `json:"workflow_id"`
	// ExpectedRevision, when set, refuses the switch if the issue moved on.
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	// DecisionBindingFields carry an owner-approved issue.workflow decision for
	// an agent's widening switch (CHE-5228).
	DecisionBindingFields
}

// UnmarshalJSON tells an omitted workflow_id from an explicit null, which
// both decode to a nil pointer.
func (r *SetIssueWorkflowRequest) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, ok := fields["workflow_id"]; !ok {
		return errors.New("workflow_id is required; send null to follow the project's workflow")
	}
	type plain SetIssueWorkflowRequest
	return json.Unmarshal(data, (*plain)(r))
}

// requireIssueWorkflowManager admits workspace owners and admins, and the lead
// of the issue's project (the zero project outside any), like a project's own
// workflow settings.
func (h *Handler) requireIssueWorkflowManager(w http.ResponseWriter, r *http.Request, workspaceID string, project db.Project) (db.Member, bool) {
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return db.Member{}, false
	}
	if !h.canManageProjectWorkflow(r, member, project) {
		writeError(w, http.StatusForbidden, "only workspace admins and the project lead can set an issue's workflow")
		return db.Member{}, false
	}
	return member, true
}

// SetIssueWorkflow sets or clears an issue's workflow override. The switch is
// administrative: no handoff, no run, the assignee stays. It is refused when
// the issue's current status is not in the workflow it would follow, and while
// the issue has a live task, because a deferred retry keeps its old workflow
// step and would pass the stale-step check under the new workflow.
func (h *Handler) SetIssueWorkflow(w http.ResponseWriter, r *http.Request) {
	loaded, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var req SetIssueWorkflowRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	var target pgtype.UUID
	if req.WorkflowID != nil {
		if !h.requireProjectWorkflowsV1(w, r) {
			return
		}
		id, ok := parseUUIDOrBadRequest(w, *req.WorkflowID, "workflow_id")
		if !ok {
			return
		}
		target = id
	}
	workspaceID := uuidToString(loaded.WorkspaceID)
	project, err := h.Queries.GetProjectInWorkspace(r.Context(), db.GetProjectInWorkspaceParams{ID: loaded.ProjectID, WorkspaceID: loaded.WorkspaceID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	member, ok := h.requireIssueWorkflowManager(w, r, workspaceID, project)
	if !ok {
		return
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	// The lock order every issue writer takes: catalog (shared, so a workflow
	// edit cannot change the target's steps under this check), project, issue.
	if err := qtx.LockIssueStatusCatalogShared(ctx, loaded.WorkspaceID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	if loaded.ProjectID.Valid {
		if _, err := qtx.LockProjectForIssueWrite(ctx, db.LockProjectForIssueWriteParams{ID: loaded.ProjectID, WorkspaceID: loaded.WorkspaceID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
	}
	issue, err := qtx.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: loaded.ID, WorkspaceID: loaded.WorkspaceID})
	if err != nil {
		writeError(w, http.StatusNotFound, "issue not found")
		return
	}
	if issue.ProjectID != loaded.ProjectID {
		writeJSON(w, http.StatusConflict, map[string]any{"error": errWorkflowChanged.Error() + "; retry", "code": "workflow_changed"})
		return
	}
	if req.ExpectedRevision != nil && issue.Revision != *req.ExpectedRevision {
		writeRevisionConflict(w, "issue", issue.ID, *req.ExpectedRevision, issue.Revision)
		return
	}
	if issue.WorkflowID == target {
		writeJSON(w, http.StatusOK, h.issueResponseWithCategory(ctx, issue))
		return
	}
	// The workflow the issue would follow, whether the override or, once
	// cleared, the project's.
	next, _, err := issueworkflow.ForIssue(ctx, qtx, issue.WorkspaceID, target, issue.ProjectID)
	if writeIssueWorkflowError(r.Context(), w, err) {
		return
	}
	if err != nil {
		slog.Warn("set issue workflow: resolve workflow", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	openCard := false
	if !isInteractiveRequest(r) {
		before, err := issueBinding(ctx, qtx, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID, issue.MaxRunsOverride)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
		// An agent move into Quick is a de-escalation the owners confirm
		// (CHE-7682), whatever the budget does; escalating out of Quick is the
		// agent's own call.
		workspace, err := qtx.GetWorkspace(ctx, issue.WorkspaceID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
		intoQuick := issueworkflow.IsQuick(next, issueworkflow.DecodeQuickFirst(workspace.Settings))
		if intoQuick || (service.RunBudgetModeFromSettings(workspace.Settings) == service.RunBudgetModeBlock && budgetWidens(before, workflowBinding(next, issue.MaxRunsOverride))) {
			// A task token with no decision asks the owners (CHE-5505); one that
			// names a decision spends it.
			if r.Header.Get("X-Actor-Source") == "task_token" && strings.TrimSpace(req.DecisionID) == "" {
				openCard = true
			} else if err := h.verifyBoundRebinding(ctx, qtx, r, issue.WorkspaceID, req.DecisionBindingFields, issue.ID, issue.ProjectID, issue.WorkflowID, target); err != nil {
				writeBoundRebindingError(w, err)
				return
			}
		}
	}
	if err := issueworkflow.CheckStatus(next, issue.Status); err != nil {
		writeIssueWorkflowError(r.Context(), w, err)
		return
	}
	if openCard {
		// The live-task check waits for the approval: the asking run is itself
		// live. Release the issue locks before the card takes its own.
		params, err := issueWorkflowSetParams(ctx, qtx, issue, target)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
		if err := tx.Rollback(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
		opened, err := h.openIssueWorkflowSetCard(ctx, issue, params)
		if err != nil {
			writeDecisionError(w, err, "issue workflow request")
			return
		}
		writeJSON(w, http.StatusAccepted, opened)
		return
	}
	live, err := qtx.HasLiveTaskForIssue(ctx, issue.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	if live {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "the issue has a task that can still run; wait for it to finish or cancel it, then change the workflow",
			"code":  "issue_has_live_task",
		})
		return
	}
	updated, err := qtx.SetIssueWorkflow(ctx, db.SetIssueWorkflowParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID, WorkflowID: target})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	if err := recordQuickEntryOnBind(ctx, qtx, issue, next, "member", member.UserID); err != nil {
		slog.Warn("set issue workflow: record quick_entry", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	h.publishIssueSnapshots(ctx, []db.Issue{updated}, "member", uuidToString(member.UserID))
	writeJSON(w, http.StatusOK, h.issueResponseWithCategory(ctx, updated))
}

// recordQuickEntryOnBind writes the quick_entry evidence (CHE-7681) when issue
// has just been bound to next and next is the Quick workflow. issue is the row
// as it was before the bind, so its override, title and project give the
// binding the issue had.
func recordQuickEntryOnBind(ctx context.Context, q issueworkflow.EntryQuerier, issue db.Issue, next *issueworkflow.Definition, actorType string, actorID pgtype.UUID) error {
	workspace, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return err
	}
	if !issueworkflow.IsQuick(next, issueworkflow.DecodeQuickFirst(workspace.Settings)) {
		return nil
	}
	prior, err := issueworkflow.PriorRoute(ctx, q, issue)
	if err != nil {
		return err
	}
	if prior == next.ID {
		prior = pgtype.UUID{} // Quick is not a route out of Quick
	}
	return issueworkflow.RecordQuickEntry(ctx, q, issue.WorkspaceID, issue.ID, "", prior, actorType, actorID)
}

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
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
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

// requireIssueWorkflowCaller admits workspace owners/admins and the project
// lead directly (isManager=true), or an authenticated agent task token
// belonging to an active workspace agent (isManager=false, CHE-11864). Non-
// managers are restricted to approved, non-widening switches in project scope.
func (h *Handler) requireIssueWorkflowCaller(w http.ResponseWriter, r *http.Request, workspaceID string, wsUUID pgtype.UUID, project db.Project) (member db.Member, isManager bool, ok bool) {
	member, ok = h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return db.Member{}, false, false
	}
	if h.canManageProjectWorkflow(r, member, project) {
		return member, true, true
	}
	if !isTaskTokenRequest(r) {
		writeError(w, http.StatusForbidden, "only workspace admins and the project lead can set an issue's workflow")
		return db.Member{}, false, false
	}
	agentUUID, err := util.ParseUUID(r.Header.Get("X-Agent-ID"))
	if err != nil {
		writeError(w, http.StatusForbidden, "authenticated workspace agent identity is required to set an issue's workflow")
		return db.Member{}, false, false
	}
	agent, err := h.Queries.GetAgent(r.Context(), agentUUID)
	if err != nil || agent.WorkspaceID != wsUUID || agent.ArchivedAt.Valid {
		writeError(w, http.StatusForbidden, "only workspace admins, the project lead, or an active workspace agent can set an issue's workflow")
		return db.Member{}, false, false
	}
	return member, false, true
}

// isWorkflowApprovedForIssue reports whether target is an approved workflow in
// project's scope (or workspace-approved). Clearing (!target.Valid) is approved
// when the issue sits inside a project whose workflow it will inherit.
func isWorkflowApprovedForIssue(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, project db.Project, target pgtype.UUID) (bool, error) {
	if !target.Valid {
		return project.ID.Valid, nil
	}
	wfRow, err := q.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: target, WorkspaceID: workspaceID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if wfRow.IsDefault {
		return true, nil
	}
	if project.ID.Valid {
		if project.WorkflowID.Valid && wfRow.ID == project.WorkflowID {
			return true, nil
		}
		if split := decodeWorkflowSplit(project.WorkflowSplit); split != nil && split.ArmBWorkflowID == util.UUIDToString(wfRow.ID) {
			return true, nil
		}
	}
	using, err := q.ListProjectsUsingIssueWorkflow(ctx, db.ListProjectsUsingIssueWorkflowParams{
		WorkspaceID: workspaceID,
		WorkflowID:  wfRow.ID,
	})
	if err != nil {
		return false, err
	}
	if len(using) > 0 {
		if !project.ID.Valid {
			return false, nil
		}
		for _, p := range using {
			if p.ID == project.ID {
				return true, nil
			}
		}
		return false, nil
	}
	if !wfRow.OwnerID.Valid {
		return false, nil
	}
	owner, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      wfRow.OwnerID,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return isWorkspaceAdmin(owner), nil
}

func isHumanReviewHandler(h issueworkflow.Handler) bool {
	switch h.Type {
	case issueworkflow.HandlerMember, issueworkflow.HandlerHumanByRole, issueworkflow.HandlerHumanInCharge:
		return true
	}
	return false
}

func isIndependentAgentReviewStep(s issueworkflow.Step) bool {
	switch s.Handler.Type {
	case issueworkflow.HandlerAgent, issueworkflow.HandlerReviewer, issueworkflow.HandlerSquad:
		return true
	case issueworkflow.HandlerSameAs:
		return s.Handler.Step != "in_progress" && s.Handler.Step != "todo"
	}
	return false
}

func preservesBlockingEntryGates(beforeStep, nextStep issueworkflow.Step) bool {
	for _, want := range beforeStep.Entry {
		if want.Mode != issueworkflow.EntryModeBlock {
			continue
		}
		matched := false
		for _, got := range nextStep.Entry {
			if got.Guard == want.Guard && got.Mode == issueworkflow.EntryModeBlock && (want.Overridable() || !got.Overridable()) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// workflowSafetyRefusal returns a refusal reason when nextDef drops or weakens
// human in_review, cross-lab agent_review, blocking entry gates, or enters Quick.
func workflowSafetyRefusal(ctx context.Context, q *db.Queries, workspace db.Workspace, beforeDef, nextDef *issueworkflow.Definition) string {
	if nextDef == nil {
		return "target workflow could not be resolved"
	}
	if issueworkflow.IsQuick(nextDef, issueworkflow.DecodeQuickFirst(workspace.Settings)) {
		return "moving work into Quick requires owner approval"
	}
	if beforeDef != nil {
		if beforeIR, ok := beforeDef.Step("in_review"); ok {
			nextIR, ok := nextDef.Step("in_review")
			if !ok {
				return "target workflow must preserve in_review"
			}
			if isHumanReviewHandler(beforeIR.Handler) && !isHumanReviewHandler(nextIR.Handler) {
				return "target workflow must preserve human in_review"
			}
			if !preservesBlockingEntryGates(beforeIR, nextIR) {
				return "target workflow weakens in_review entry gates"
			}
		}
		if beforeAR, ok := beforeDef.Step("agent_review"); ok && beforeAR.HandsOff() {
			nextAR, ok := nextDef.Step("agent_review")
			if !ok || !isIndependentAgentReviewStep(nextAR) {
				return "target workflow must preserve independent agent_review"
			}
			if !preservesBlockingEntryGates(beforeAR, nextAR) {
				return "target workflow weakens agent_review entry gates"
			}
		}
	}
	if nextAR, ok := nextDef.Step("agent_review"); ok && nextAR.Handler.Type == issueworkflow.HandlerAgent {
		authorAgentIDs := map[string]bool{}
		for _, d := range []*issueworkflow.Definition{beforeDef, nextDef} {
			if d == nil {
				continue
			}
			if step, ok := d.Step("in_progress"); ok && step.Handler.Type == issueworkflow.HandlerAgent && step.Handler.ID != "" {
				authorAgentIDs[step.Handler.ID] = true
			}
		}
		if authorAgentIDs[nextAR.Handler.ID] {
			return "target workflow assigns an author agent as agent_review reviewer"
		}
		if len(authorAgentIDs) > 0 {
			rv := service.ReviewValuesFromSettings(workspace.Settings)
			if revLab := resolveWorkflowAgentLab(ctx, q, rv, nextAR.Handler.ID); revLab != "" && revLab != service.LabUnknown {
				for authorID := range authorAgentIDs {
					if authorLab := resolveWorkflowAgentLab(ctx, q, rv, authorID); authorLab != "" && authorLab == revLab {
						return "target workflow pairs same-lab agents across in_progress and agent_review"
					}
				}
			}
		}
	}
	return ""
}

func resolveWorkflowAgentLab(ctx context.Context, q *db.Queries, rv service.ReviewValues, rawAgentID string) string {
	id, err := util.ParseUUID(rawAgentID)
	if err != nil {
		return ""
	}
	agent, err := q.GetAgent(ctx, id)
	if err != nil || !agent.RuntimeID.Valid {
		return ""
	}
	rt, err := q.GetAgentRuntime(ctx, agent.RuntimeID)
	if err != nil {
		return ""
	}
	return rv.AgentValue(rt.Provider, agent.Model.String)
}

// workflowSwitchPolicy summarizes whether a non-interactive caller's target
// workflow is approved, non-widening, and safety-preserving (CHE-11864).
type workflowSwitchPolicy struct {
	before                   budgetBinding
	after                    budgetBinding
	intoQuick                bool
	capWidens                bool
	approved                 bool
	safetyRefusal            string
	runBudgetBlock           bool
	nonWideningAgentApproved bool
}

func evaluateWorkflowSwitchPolicy(
	ctx context.Context,
	q *db.Queries,
	r *http.Request,
	workspaceID pgtype.UUID,
	project db.Project,
	beforeDef, nextDef *issueworkflow.Definition,
	target pgtype.UUID,
	override pgtype.Int4,
	isManager bool,
	decisionID string,
) (workflowSwitchPolicy, error) {
	before := workflowBinding(beforeDef, override)
	after := workflowBinding(nextDef, override)
	workspace, err := q.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return workflowSwitchPolicy{}, err
	}
	intoQuick := issueworkflow.IsQuick(nextDef, issueworkflow.DecodeQuickFirst(workspace.Settings))
	capWidens := before.budgeted && (!after.budgeted || after.cap > before.cap)
	approved := true
	safetyRefusal := ""
	if !isManager || isTaskTokenRequest(r) {
		approved, err = isWorkflowApprovedForIssue(ctx, q, workspaceID, project, target)
		if err != nil {
			return workflowSwitchPolicy{}, err
		}
		safetyRefusal = workflowSafetyRefusal(ctx, q, workspace, beforeDef, nextDef)
	}
	nonWideningAgentApproved := isTaskTokenRequest(r) && strings.TrimSpace(decisionID) == "" &&
		!intoQuick && !capWidens && approved && safetyRefusal == ""
	return workflowSwitchPolicy{
		before:                   before,
		after:                    after,
		intoQuick:                intoQuick,
		capWidens:                capWidens,
		approved:                 approved,
		safetyRefusal:            safetyRefusal,
		runBudgetBlock:           service.RunBudgetModeFromSettings(workspace.Settings) == service.RunBudgetModeBlock,
		nonWideningAgentApproved: nonWideningAgentApproved,
	}, nil
}

func (p workflowSwitchPolicy) writeNonManagerRefusal(w http.ResponseWriter) {
	if !p.approved {
		writeError(w, http.StatusForbidden, "target workflow is not approved for this project")
		return
	}
	if p.intoQuick || p.capWidens {
		writeBudgetRebindingRefused(w)
		return
	}
	writeError(w, http.StatusForbidden, p.safetyRefusal)
}

func (p workflowSwitchPolicy) nonManagerAllowed() bool {
	return p.approved && !p.intoQuick && !p.capWidens && p.safetyRefusal == ""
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
	member, isManager, ok := h.requireIssueWorkflowCaller(w, r, workspaceID, loaded.WorkspaceID, project)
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
	before, err := issueBinding(ctx, qtx, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID, issue.MaxRunsOverride)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	beforeDef, _, berr := issueworkflow.ForIssue(ctx, qtx, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if berr != nil && !errors.Is(berr, issueworkflow.ErrOverrideMissing) {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	if errors.Is(berr, issueworkflow.ErrOverrideMissing) {
		beforeDef = nil
	}
	if !isManager || !isInteractiveRequest(r) {
		policy, perr := evaluateWorkflowSwitchPolicy(ctx, qtx, r, issue.WorkspaceID, project, beforeDef, next, target, issue.MaxRunsOverride, isManager, req.DecisionID)
		if perr != nil {
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
		if !isManager {
			if !policy.nonManagerAllowed() {
				policy.writeNonManagerRefusal(w)
				return
			}
		} else if !policy.nonWideningAgentApproved && (policy.intoQuick || (policy.runBudgetBlock && budgetWidens(before, policy.after))) {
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
	if !isInteractiveRequest(r) && strings.TrimSpace(req.DecisionID) == "" {
		if err := service.PreserveRunBudgetOnWorkflowSwitch(ctx, qtx, issue, beforeDef, next); err != nil {
			slog.Warn("set issue workflow: preserve run budget", append(logger.RequestAttrs(r), "error", err)...)
			writeError(w, http.StatusInternalServerError, "failed to set workflow")
			return
		}
	}
	updated, err := qtx.SetIssueWorkflow(ctx, db.SetIssueWorkflowParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID, WorkflowID: target})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	actorType, actorID := h.resolveActor(r, uuidToString(member.UserID), workspaceID)
	if actorType == "" || actorID == "" {
		actorType, actorID = "member", uuidToString(member.UserID)
	}
	actorUUID, _ := util.ParseUUID(actorID)
	if err := recordQuickEntryOnBind(ctx, qtx, issue, next, actorType, actorUUID); err != nil {
		slog.Warn("set issue workflow: record quick_entry", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	var beforeEffectiveID, nextEffectiveID pgtype.UUID
	if beforeDef != nil {
		beforeEffectiveID = beforeDef.ID
	}
	if next != nil {
		nextEffectiveID = next.ID
	}
	detailsMap := map[string]string{
		"from_workflow_id":           uuidToString(issue.WorkflowID),
		"to_workflow_id":             uuidToString(target),
		"from_effective_workflow_id": uuidToString(beforeEffectiveID),
		"to_effective_workflow_id":   uuidToString(nextEffectiveID),
	}
	if actorType == "agent" && actorID != "" {
		detailsMap["acting_agent_id"] = actorID
	}
	detailsJSON, _ := json.Marshal(detailsMap)
	if _, err := qtx.CreateActivity(ctx, db.CreateActivityParams{
		ID:          dbid.NewV7(),
		WorkspaceID: issue.WorkspaceID,
		IssueID:     issue.ID,
		ActorType:   pgtype.Text{String: actorType, Valid: true},
		ActorID:     actorUUID,
		Action:      "issue_workflow_changed",
		Details:     detailsJSON,
	}); err != nil {
		slog.Warn("set issue workflow: create activity", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set workflow")
		return
	}
	slog.Info("set issue workflow",
		append(logger.RequestAttrs(r),
			"issue_id", uuidToString(issue.ID),
			"actor_type", actorType,
			"actor_id", actorID,
			"from_workflow_id", uuidToString(issue.WorkflowID),
			"to_workflow_id", uuidToString(target),
		)...,
	)
	h.publishIssueSnapshots(ctx, []db.Issue{updated}, actorType, actorID)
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

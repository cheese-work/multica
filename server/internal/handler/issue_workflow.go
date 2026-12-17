package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/workflowlint"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Project workflow API (MUL-7420).
//
// Reading and creating workflows is open to any member: every client needs
// them to render a project's board, and a new workflow affects no project
// until someone switches one to it. Editing and deleting a workflow, handoffs
// included, is open to its owner (the member who created it) and to workspace
// owners/admins (MUL-8120). The Default workflow has no owner, so only
// owners/admins change it. Which workflow a project uses is open to
// owners/admins and to the project's lead.

// requireProjectWorkflowsV1 gates adopting workflows behind the
// project_workflows_v1 flag. Reads, edits of existing workflows and switching
// a project back to Default stay open, so turning the flag off never strands
// a project on a workflow nobody can maintain.
func (h *Handler) requireProjectWorkflowsV1(w http.ResponseWriter, r *http.Request) bool {
	if featureflags.ProjectWorkflowsV1Enabled(r.Context(), h.FeatureFlags) {
		return true
	}
	writeFeatureDisabled(w, "project_workflows_disabled", "Project workflows are not enabled")
	return false
}

func isWorkspaceAdmin(member db.Member) bool {
	return roleAllowed(member.Role, "owner", "admin")
}

// canEditIssueWorkflow reports whether member may edit or delete workflow:
// workspace owners and admins, and the member who owns it.
func (h *Handler) canEditIssueWorkflow(r *http.Request, member db.Member, workflow db.IssueWorkflow) bool {
	if isWorkspaceAdmin(member) {
		return true
	}
	return workflow.OwnerID == member.UserID && h.requestIsUser(r, workflow.OwnerID)
}

// canManageProjectWorkflow reports whether member may change a project's own
// workflow settings: owners and admins, and the member who leads the project.
func (h *Handler) canManageProjectWorkflow(r *http.Request, member db.Member, project db.Project) bool {
	if isWorkspaceAdmin(member) {
		return true
	}
	return project.LeadType.Valid && project.LeadType.String == "member" && project.LeadID == member.UserID && h.requestIsUser(r, project.LeadID)
}

type IssueWorkflowHandlerPayload struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	Step   string `json:"step,omitempty"`
	Preset string `json:"preset,omitempty"`
}

// IssueWorkflowStepPayload is one status of a workflow, in board order, with
// what happens when an issue enters it.
type IssueWorkflowStepPayload struct {
	StatusKey     string                      `json:"status_key"`
	Handler       IssueWorkflowHandlerPayload `json:"handler"`
	Instructions  string                      `json:"instructions"`
	NextStatusKey string                      `json:"next_status_key,omitempty"`
	BackStatusKey string                      `json:"back_status_key,omitempty"`
	// AdvanceOnCIGreen moves an issue on this step to its next status when a
	// linked PR's checks pass on the current head.
	AdvanceOnCIGreen bool `json:"advance_on_ci_green,omitempty"`
	// Edges are the step's guarded exits; see issueworkflow.Edge.
	Edges []issueworkflow.Edge `json:"edges,omitempty"`
	// SubWorkflow makes the step a sub-workflow node; see issueworkflow.SubWorkflow.
	SubWorkflow *issueworkflow.SubWorkflow `json:"sub_workflow,omitempty"`
	// Entry are the step's entry gates; see issueworkflow.EntryGate. Omitted
	// keeps the stored gates, [] clears them.
	Entry []issueworkflow.EntryGate `json:"entry,omitempty"`
	// DynamicAssignment and LintWaive: see issueworkflow.Step.
	DynamicAssignment bool                       `json:"dynamic_assignment,omitempty"`
	LintWaive         []issueworkflow.LintWaiver `json:"lint_waive,omitempty"`
	// WaitsOnOpenDecision: see issueworkflow.Step. A write that omits it keeps
	// the stored value; false clears it. A response carries it only when set.
	WaitsOnOpenDecision *bool `json:"waits_on_open_decision,omitempty"`
	// KeepOtherAssignee: see issueworkflow.Step. TEMPORARY, replaced by
	// per-issue workflows (CHE-5024).
	KeepOtherAssignee bool `json:"keep_other_assignee,omitempty"`
	// ChainSameOwner: see issueworkflow.Step.
	ChainSameOwner bool `json:"chain_same_owner,omitempty"`
	// AutoClose: see issueworkflow.Step.
	AutoClose *issueworkflow.AutoClose `json:"auto_close,omitempty"`
	// RouteByInstructions leaves where the issue goes next to the handler's
	// reading of the instructions, with no next or send-back status. A write
	// that omits it keeps what the step had: a client that predates the field
	// sends whole steps without it (MUL-11131).
	RouteByInstructions *bool `json:"route_by_instructions,omitempty"`
}

type IssueWorkflowResponse struct {
	ID          string                     `json:"id"`
	WorkspaceID string                     `json:"workspace_id"`
	Name        string                     `json:"name"`
	Description string                     `json:"description"`
	IsDefault   bool                       `json:"is_default"`
	OwnerID     *string                    `json:"owner_id"`
	Steps       []IssueWorkflowStepPayload `json:"steps"`
	ProjectIDs  []string                   `json:"project_ids"`
	CreatedAt   string                     `json:"created_at"`
	UpdatedAt   string                     `json:"updated_at"`
	// Version is updated_at at full precision. updated_at has one-second
	// resolution, which two quick saves can share. A save names the version it
	// edited in expected_version.
	Version string `json:"version"`
	// MaxRunsPerIssue is the run cap the workflow sets; null means the
	// platform default applies (issueworkflow.DefaultMaxRunsPerIssue).
	MaxRunsPerIssue *int `json:"max_runs_per_issue"`
	// IncludeChildPRs says whether a parent's PR guards also read the PRs of
	// its direct children.
	IncludeChildPRs bool `json:"include_child_prs"`
	// LintFindings are the findings of the last save, stored with the workflow
	// and read back with it. A save with an unwaived error is refused unless
	// it carries lint_override.
	LintFindings []workflowlint.Finding `json:"lint_findings,omitempty"`
	// LintOverrideReason and LintOverriddenAt record the last save that went
	// through despite unwaived lint errors.
	LintOverrideReason *string `json:"lint_override_reason,omitempty"`
	LintOverriddenAt   *string `json:"lint_overridden_at,omitempty"`
	// StartStatusKey is where new issues of the workflow start; empty means
	// todo (CHE-3113).
	StartStatusKey string `json:"start_status_key"`
}

// StatusMappingRequirement names a status some issues are on that the target
// workflow does not list. SuggestedStatusKey is the server's default choice.
type StatusMappingRequirement struct {
	StatusKey          string `json:"status_key"`
	IssueCount         int64  `json:"issue_count"`
	SuggestedStatusKey string `json:"suggested_status_key"`
}

// StatusIssueCount is a status some issues are on that the target workflow
// also lists, so they keep it.
type StatusIssueCount struct {
	StatusKey  string `json:"status_key"`
	IssueCount int64  `json:"issue_count"`
}

type workflowMappingPlan struct {
	Required       []StatusMappingRequirement `json:"required"`
	Unchanged      []StatusIssueCount         `json:"unchanged"`
	TotalIssues    int64                      `json:"total_issues"`
	AffectedIssues int64                      `json:"affected_issues"`
}

func stepToPayload(s issueworkflow.Step) IssueWorkflowStepPayload {
	p := IssueWorkflowStepPayload{
		StatusKey:           s.StatusKey,
		Handler:             IssueWorkflowHandlerPayload{Type: s.Handler.Type, ID: s.Handler.ID, Step: s.Handler.Step, Preset: s.Handler.Preset},
		Instructions:        s.Instructions,
		NextStatusKey:       s.NextStatusKey,
		BackStatusKey:       s.BackStatusKey,
		RouteByInstructions: routeFlag(s.RouteByInstructions),

		AdvanceOnCIGreen: s.AdvanceOnCIGreen,
		Edges:            s.Edges,
		SubWorkflow:      s.SubWorkflow,
		Entry:            s.Entry,

		DynamicAssignment: s.DynamicAssignment,
		LintWaive:         s.LintWaive,
		KeepOtherAssignee: s.KeepOtherAssignee,
		ChainSameOwner:    s.ChainSameOwner,
		AutoClose:         s.AutoClose,
	}
	if s.WaitsOnOpenDecision {
		set := true
		p.WaitsOnOpenDecision = &set
	}
	return p
}

// routeByInstructionsConflict refuses a write that asks for routing by
// instructions and also names a fixed next or send-back status. The step
// normalizer would drop the fixed routes without a word; a fixed route is a
// workflow author's decision, so a write that asks for both fails instead of
// silently clearing one (CHE-12848). Guarded edges, entry gates and CI
// advance are never cleared by route_by_instructions and keep precedence in
// issueworkflow.Definition.NextStatus.
func routeByInstructionsConflict(statusKey string, sent *bool, next, back string) string {
	if sent == nil || !*sent {
		return ""
	}
	var named []string
	if strings.TrimSpace(next) != "" {
		named = append(named, "next_status_key")
	}
	if strings.TrimSpace(back) != "" {
		named = append(named, "back_status_key")
	}
	if len(named) == 0 {
		return ""
	}
	return fmt.Sprintf("step %q sets route_by_instructions and %s; clear %s or turn route_by_instructions off", statusKey, strings.Join(named, " and "), strings.Join(named, " and "))
}

func routeFlag(v bool) *bool {
	if !v {
		return nil
	}
	return &v
}

// payloadToStep turns a written step into a workflow step. prev is the
// workflow's steps before the write, for a step that omits
// route_by_instructions.
func payloadToStep(statusKey string, in IssueWorkflowStepPayload, prev []issueworkflow.Step) issueworkflow.Step {
	s := issueworkflow.Step{
		StatusKey:     statusKey,
		Handler:       issueworkflow.Handler{Type: in.Handler.Type, ID: in.Handler.ID, Step: in.Handler.Step, Preset: in.Handler.Preset},
		Instructions:  in.Instructions,
		NextStatusKey: in.NextStatusKey,
		BackStatusKey: in.BackStatusKey,

		AdvanceOnCIGreen: in.AdvanceOnCIGreen,
		Edges:            in.Edges,
		SubWorkflow:      in.SubWorkflow,
		Entry:            in.Entry,

		DynamicAssignment:   in.DynamicAssignment,
		LintWaive:           in.LintWaive,
		WaitsOnOpenDecision: in.WaitsOnOpenDecision != nil && *in.WaitsOnOpenDecision,
		KeepOtherAssignee:   in.KeepOtherAssignee,
		ChainSameOwner:      in.ChainSameOwner,
		AutoClose:           in.AutoClose,
	}
	s.RouteByInstructions = routesByInstructions(s, in.RouteByInstructions, prev)
	return s
}

// routesByInstructions is a written step's route_by_instructions: the value
// sent, or when omitted, the step's stored value. A client that predates the
// field resends a routed step with no next or back status, so it stays
// routed; naming one asks for set routes.
func routesByInstructions(s issueworkflow.Step, sent *bool, prev []issueworkflow.Step) bool {
	if sent != nil {
		return *sent
	}
	if strings.TrimSpace(s.NextStatusKey) != "" || strings.TrimSpace(s.BackStatusKey) != "" {
		return false
	}
	for _, p := range prev {
		if p.StatusKey == strings.TrimSpace(s.StatusKey) {
			return p.RouteByInstructions
		}
	}
	return false
}

func issueWorkflowToResponse(row db.IssueWorkflow, def issueworkflow.Definition, projectIDs []string) IssueWorkflowResponse {
	if projectIDs == nil {
		projectIDs = []string{}
	}
	steps := make([]IssueWorkflowStepPayload, len(def.Steps))
	for i, s := range def.Steps {
		steps[i] = stepToPayload(s)
	}
	return IssueWorkflowResponse{
		ID:          uuidToString(row.ID),
		WorkspaceID: uuidToString(row.WorkspaceID),
		Name:        row.Name,
		Description: row.Description,
		IsDefault:   row.IsDefault,
		OwnerID:     uuidToPtr(row.OwnerID),
		Steps:       steps,
		ProjectIDs:  projectIDs,
		CreatedAt:   timestampToString(row.CreatedAt),
		UpdatedAt:   timestampToString(row.UpdatedAt),
		Version:     issueWorkflowVersion(row.UpdatedAt),

		MaxRunsPerIssue: maxRunsPtr(row.MaxRunsPerIssue),
		IncludeChildPRs: row.IncludeChildPrs,
		StartStatusKey:  row.StartStatusKey.String,

		LintOverrideReason: textPtr(row.LintOverrideReason),
		LintOverriddenAt:   timestampToPtr(row.LintOverriddenAt),
		LintFindings:       storedLintFindings(row.LintFindings),
	}
}

// storedLintFindings reads back the findings saved with a workflow. A value
// that does not decode reads as none: it is a display field, not a gate.
func storedLintFindings(raw []byte) []workflowlint.Finding {
	var out []workflowlint.Finding
	if len(raw) == 0 || json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func maxRunsPtr(v pgtype.Int4) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int32)
	return &n
}

// runRuleParams turns a write's rule fields into query arguments and rejects a
// cap outside 0..issueworkflow.MaxRunsPerIssueLimit.
func runRuleParams(req IssueWorkflowWriteRequest) (maxRuns pgtype.Int4, includeChildPRs pgtype.Bool, msg string) {
	if req.MaxRunsPerIssue != nil {
		if *req.MaxRunsPerIssue < 0 || *req.MaxRunsPerIssue > issueworkflow.MaxRunsPerIssueLimit {
			return maxRuns, includeChildPRs, fmt.Sprintf("max_runs_per_issue must be between 0 and %d", issueworkflow.MaxRunsPerIssueLimit)
		}
		maxRuns = pgtype.Int4{Int32: int32(*req.MaxRunsPerIssue), Valid: true}
	}
	if req.IncludeChildPRs != nil {
		includeChildPRs = pgtype.Bool{Bool: *req.IncludeChildPRs, Valid: true}
	}
	return maxRuns, includeChildPRs, ""
}

// issueWorkflowVersion is the token a save sends back to say which version it edited.
func issueWorkflowVersion(updatedAt pgtype.Timestamptz) string {
	return updatedAt.Time.UTC().Format(time.RFC3339Nano)
}

// projectIDsByWorkflow groups the workspace's projects by the workflow row
// they use, so a list response can say where each workflow applies. Projects
// without a workflow, or pointing at a deleted one, count for Default.
// Projects the caller may not see (visible returns false) are left out.
func (h *Handler) projectIDsByWorkflow(ctx context.Context, wsUUID pgtype.UUID, rows []db.IssueWorkflow, visible func(db.Project) bool) (map[string][]string, error) {
	// Archived projects still run on their workflow, so they count as users.
	projects, err := h.Queries.ListProjects(ctx, db.ListProjectsParams{WorkspaceID: wsUUID, IncludeArchived: true})
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	defaultID := ""
	for _, row := range rows {
		id := uuidToString(row.ID)
		known[id] = true
		if row.IsDefault {
			defaultID = id
		}
	}
	out := map[string][]string{}
	for _, p := range projects {
		if !visible(p) {
			continue
		}
		key := uuidToString(p.WorkflowID)
		if !p.WorkflowID.Valid || !known[key] {
			key = defaultID
		}
		if key != "" {
			out[key] = append(out[key], uuidToString(p.ID))
		}
	}
	return out, nil
}

// workflowStatusCatalog loads the workspace catalog keyed by status key,
// including archived rows so validation can say why a key is unusable.
func (h *Handler) workflowStatusCatalog(ctx context.Context, q *db.Queries, wsUUID pgtype.UUID) (map[string]issueworkflow.CatalogEntry, error) {
	return loadWorkflowStatusCatalog(ctx, q, wsUUID)
}

func loadWorkflowStatusCatalog(ctx context.Context, q *db.Queries, wsUUID pgtype.UUID) (map[string]issueworkflow.CatalogEntry, error) {
	if err := issuestatus.Ensure(ctx, q, wsUUID); err != nil {
		return nil, err
	}
	rows, err := q.ListIssueStatusEntries(ctx, db.ListIssueStatusEntriesParams{WorkspaceID: wsUUID})
	if err != nil {
		return nil, err
	}
	out := make(map[string]issueworkflow.CatalogEntry, len(rows))
	for _, row := range rows {
		// The lifecycle category, not the legacy wire value: a switch maps
		// in_progress onto in_review because both are "started".
		category, _ := issuestatus.ParseCategory(row.Category)
		out[row.Key] = issueworkflow.CatalogEntry{
			Key:      row.Key,
			Name:     row.Name,
			Category: category,
			Archived: row.ArchivedAt.Valid,
		}
	}
	return out, nil
}

// readWorkflowStatusCatalog reads the full workspace catalog without writes.
// A missing built-in means the catalog has not been seeded yet.
func readWorkflowStatusCatalog(ctx context.Context, q *db.Queries, wsUUID pgtype.UUID) (map[string]issueworkflow.CatalogEntry, error) {
	rows, err := q.ListIssueStatusEntries(ctx, db.ListIssueStatusEntriesParams{WorkspaceID: wsUUID, IncludeArchived: true})
	if err != nil {
		return nil, err
	}
	out := make(map[string]issueworkflow.CatalogEntry, len(rows))
	for _, row := range rows {
		category, _ := issuestatus.ParseCategory(row.Category)
		out[row.Key] = issueworkflow.CatalogEntry{
			Key: row.Key, Name: row.Name, Category: category, Archived: row.ArchivedAt.Valid,
		}
	}
	for _, key := range issuestatus.Canonical() {
		if _, ok := out[key]; !ok {
			return nil, decisionCodedRefusal{http.StatusConflict, "status_catalog_unseeded", "workspace status catalog is not seeded"}
		}
	}
	return out, nil
}

func (h *Handler) ListIssueWorkflows(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	// Default is stored the first time workflows are read with the feature
	// on, so every client sees the same Default from then on.
	if featureflags.ProjectWorkflowsV1Enabled(r.Context(), h.FeatureFlags) {
		if _, err := issueworkflow.EnsureDefault(r.Context(), h.Queries, wsUUID); err != nil {
			slog.Warn("ListIssueWorkflows ensure default failed", append(logger.RequestAttrs(r), "error", err)...)
			writeError(w, http.StatusInternalServerError, "failed to list workflows")
			return
		}
	}
	rows, err := h.Queries.ListIssueWorkflows(r.Context(), wsUUID)
	if err != nil {
		slog.Warn("ListIssueWorkflows failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to list workflows")
		return
	}
	hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}
	byWorkflow, err := h.projectIDsByWorkflow(r.Context(), wsUUID, rows, func(p db.Project) bool { return hidden.CanSeeProject(p.ID) })
	if err != nil {
		slog.Warn("ListIssueWorkflows projects failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to list workflows")
		return
	}
	resp := make([]IssueWorkflowResponse, 0, len(rows))
	for _, row := range rows {
		def, err := issueworkflow.Decode(row)
		if err != nil {
			slog.Warn("ListIssueWorkflows decode failed", append(logger.RequestAttrs(r), "workflow_id", uuidToString(row.ID), "error", err)...)
			continue
		}
		resp = append(resp, issueWorkflowToResponse(row, def, byWorkflow[uuidToString(row.ID)]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": resp, "total": len(resp)})
}

func (h *Handler) GetIssueWorkflow(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	row, err := h.Queries.GetIssueWorkflow(r.Context(), db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	h.writeIssueWorkflow(w, r, http.StatusOK, row)
}

func (h *Handler) writeIssueWorkflow(w http.ResponseWriter, r *http.Request, status int, row db.IssueWorkflow) {
	writeJSON(w, status, h.issueWorkflowResponse(r.Context(), row, h.workflowProjectVisibility(r, row)))
}

// workflowProjectVisibility reports which projects the caller may see in a
// workflow response. Writes reach here after committing, so a failed access
// lookup lists no private project rather than failing the response.
func (h *Handler) workflowProjectVisibility(r *http.Request, row db.IssueWorkflow) func(db.Project) bool {
	visible := func(p db.Project) bool { return p.Visibility != projectaccess.VisibilityPrivate }
	if hidden, err := h.hiddenProjects(r, uuidToString(row.WorkspaceID)); err == nil {
		visible = func(p db.Project) bool { return hidden.CanSeeProject(p.ID) }
	}
	return visible
}

func (h *Handler) issueWorkflowResponse(ctx context.Context, row db.IssueWorkflow, visible func(db.Project) bool) IssueWorkflowResponse {
	def, err := issueworkflow.Decode(row)
	if err != nil {
		def = issueworkflow.Definition{}
	}
	rows, err := h.Queries.ListIssueWorkflows(ctx, row.WorkspaceID)
	if err != nil {
		rows = []db.IssueWorkflow{row}
	}
	byWorkflow, err := h.projectIDsByWorkflow(ctx, row.WorkspaceID, rows, visible)
	if err != nil {
		byWorkflow = map[string][]string{}
	}
	return issueWorkflowToResponse(row, def, byWorkflow[uuidToString(row.ID)])
}

// NewWorkflowStatus creates a catalog status as part of a workflow write, so
// a column can be added without the status settings page.
type NewWorkflowStatus struct {
	Name     string `json:"name"`
	Category string `json:"category"`
	Color    string `json:"color"`
	// Icon is presentation-only geometry (see validIssueStatusIcon). Empty
	// keeps the category default, which is what every status created before
	// this field existed carries.
	Icon string `json:"icon,omitempty"`
}

// IssueWorkflowStepInput names a step by an existing status key or by a
// status to create, with its handoff. Next and back statuses must name
// existing statuses.
type IssueWorkflowStepInput struct {
	StatusKey     string                       `json:"status_key,omitempty"`
	NewStatus     *NewWorkflowStatus           `json:"new_status,omitempty"`
	Handler       *IssueWorkflowHandlerPayload `json:"handler,omitempty"`
	Instructions  string                       `json:"instructions,omitempty"`
	NextStatusKey string                       `json:"next_status_key,omitempty"`
	BackStatusKey string                       `json:"back_status_key,omitempty"`
	// AdvanceOnCIGreen: see IssueWorkflowStepPayload.
	AdvanceOnCIGreen bool                 `json:"advance_on_ci_green,omitempty"`
	Edges            []issueworkflow.Edge `json:"edges,omitempty"`
	// SubWorkflow: see IssueWorkflowStepPayload.
	SubWorkflow *issueworkflow.SubWorkflow `json:"sub_workflow,omitempty"`
	// Entry: see IssueWorkflowStepPayload.
	Entry []issueworkflow.EntryGate `json:"entry,omitempty"`
	// DynamicAssignment and LintWaive: see IssueWorkflowStepPayload.
	DynamicAssignment bool                       `json:"dynamic_assignment,omitempty"`
	LintWaive         []issueworkflow.LintWaiver `json:"lint_waive,omitempty"`
	// WaitsOnOpenDecision: see IssueWorkflowStepPayload.
	WaitsOnOpenDecision *bool `json:"waits_on_open_decision,omitempty"`
	// KeepOtherAssignee: see IssueWorkflowStepPayload.
	KeepOtherAssignee bool `json:"keep_other_assignee,omitempty"`
	// ChainSameOwner: see IssueWorkflowStepPayload.
	ChainSameOwner bool `json:"chain_same_owner,omitempty"`
	// AutoClose: see IssueWorkflowStepPayload.
	AutoClose *issueworkflow.AutoClose `json:"auto_close,omitempty"`
	// RouteByInstructions omitted keeps the step's stored value.
	RouteByInstructions *bool `json:"route_by_instructions,omitempty"`
}

type IssueWorkflowWriteRequest struct {
	// DecisionBindingFields let an agent task token write only the steps; see
	// DecisionBindingFields.
	DecisionBindingFields
	Name        *string `json:"name"`
	Description *string `json:"description"`
	// Steps replace the workflow's steps and handoffs. Todo, done and
	// cancelled are added when missing; backlog and blocked are listed only
	// when included. Fixed statuses take their fixed places.
	Steps *[]IssueWorkflowStepInput `json:"steps"`
	// StatusMapping moves issues off statuses an edit removes, keyed by the
	// removed status. Required for every removed status that issues of the
	// workflow's projects still use.
	StatusMapping map[string]string `json:"status_mapping,omitempty"`
	// DryRun validates the edit and returns the mapping plan without writing.
	DryRun bool `json:"dry_run,omitempty"`
	// ExpectedVersion is the version of the workflow the editor started from.
	// When set and the stored workflow has moved on, the edit is refused with
	// 409 workflow_changed_elsewhere instead of replacing the newer one. Clients
	// that predate the field omit it and keep last-writer-wins.
	ExpectedVersion *string `json:"expected_version,omitempty"`
	// MaxRunsPerIssue caps the runs one issue can use before the workflow
	// blocks it. Omitted (null) keeps the stored value; 0 clears it back to the
	// platform default; 1..1000 sets it.
	MaxRunsPerIssue *int `json:"max_runs_per_issue,omitempty"`
	// IncludeChildPRs sets whether a parent's PR guards read its children's
	// PRs. Omitted keeps the stored value (true for a new workflow).
	IncludeChildPRs *bool `json:"include_child_prs,omitempty"`
	// LintOverride saves the steps despite unwaived lint errors. It must give
	// the reason, which the workflow stores. Not accepted from an agent task.
	LintOverride *string `json:"lint_override,omitempty"`
	// StartStatusKey names the status where new issues of the workflow start
	// (CHE-3113). Omitted keeps the stored value; "" clears it back to todo.
	// It must be an unstarted or started step of the workflow.
	StartStatusKey *string `json:"start_status_key,omitempty"`
}

var newStatusDefaultColor = map[string]string{
	"unstarted": "#94a3b8",
	"started":   "#3b82f6",
	"done":      "#22c55e",
	"closed":    "#64748b",
}

// errStatusCreateForbidden reports a workflow write that would add a status
// to the workspace catalog for a caller who may not: statuses are shared by
// every board, so only owners/admins create them (MUL-8120). Reusing an
// existing status, by key or by name, stays open.
var errStatusCreateForbidden = errors.New("only workspace admins can create statuses")

// resolveStepInputs turns the request's steps into workflow steps, creating
// the new statuses they name. allowCreate is false for callers who may not
// add statuses; a step naming one that does not exist yet then fails with
// errStatusCreateForbidden.
func resolveStepInputs(ctx context.Context, qtx *db.Queries, wsUUID pgtype.UUID, inputs []IssueWorkflowStepInput, allowCreate bool, prev []issueworkflow.Step) ([]issueworkflow.Step, []db.IssueStatus, string, error) {
	steps := make([]issueworkflow.Step, 0, len(inputs))
	var created []db.IssueStatus
	for _, in := range inputs {
		if msg := routeByInstructionsConflict(in.StatusKey, in.RouteByInstructions, in.NextStatusKey, in.BackStatusKey); msg != "" {
			return nil, nil, msg, nil
		}
		step := issueworkflow.Step{
			StatusKey:     in.StatusKey,
			Instructions:  in.Instructions,
			NextStatusKey: in.NextStatusKey,
			BackStatusKey: in.BackStatusKey,

			AdvanceOnCIGreen: in.AdvanceOnCIGreen,
			Edges:            in.Edges,
			SubWorkflow:      in.SubWorkflow,
			Entry:            in.Entry,

			DynamicAssignment:   in.DynamicAssignment,
			LintWaive:           in.LintWaive,
			WaitsOnOpenDecision: in.WaitsOnOpenDecision != nil && *in.WaitsOnOpenDecision,
			KeepOtherAssignee:   in.KeepOtherAssignee,
			ChainSameOwner:      in.ChainSameOwner,
			AutoClose:           in.AutoClose,
		}
		if in.Handler != nil {
			step.Handler = issueworkflow.Handler{Type: in.Handler.Type, ID: in.Handler.ID, Step: in.Handler.Step, Preset: in.Handler.Preset}
		}
		if in.NewStatus != nil {
			entry, isNew, msg, err := createWorkflowStatus(ctx, qtx, wsUUID, *in.NewStatus, allowCreate)
			if msg != "" || err != nil {
				return nil, nil, msg, err
			}
			if isNew {
				created = append(created, entry)
			}
			step.StatusKey = entry.Key
		}
		step.RouteByInstructions = routesByInstructions(step, in.RouteByInstructions, prev)
		steps = append(steps, step)
	}
	return steps, created, "", nil
}

// keepStoredEntry gives a step that omits entry the gates stored for its
// status, so a client that predates the field cannot drop them by saving. An
// explicit empty list clears.
func keepStoredEntry(steps, stored []issueworkflow.Step) {
	for i := range steps {
		if steps[i].Entry != nil {
			continue
		}
		for _, old := range stored {
			if old.StatusKey == steps[i].StatusKey {
				steps[i].Entry = old.Entry
				break
			}
		}
	}
}

// keepStoredWaits gives a step whose input omits waits_on_open_decision the
// value stored for its status, so a client that predates the field cannot drop
// it by saving. An explicit false clears. steps and inputs are index-aligned,
// as resolveStepInputs returns one step per input.
func keepStoredWaits(steps []issueworkflow.Step, inputs []IssueWorkflowStepInput, stored []issueworkflow.Step) {
	for i := range steps {
		if i >= len(inputs) || inputs[i].WaitsOnOpenDecision != nil {
			continue
		}
		for _, old := range stored {
			if old.StatusKey == steps[i].StatusKey {
				steps[i].WaitsOnOpenDecision = old.WaitsOnOpenDecision
				break
			}
		}
	}
}

func createWorkflowStatus(ctx context.Context, qtx *db.Queries, wsUUID pgtype.UUID, in NewWorkflowStatus, allowCreate bool) (db.IssueStatus, bool, string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return db.IssueStatus{}, false, "status name must be 1-64 characters", nil
	}
	category, ok := issuestatus.ParseCategory(in.Category)
	if !ok {
		category = "started"
	}
	if !validIssueStatusIcon(in.Icon) {
		return db.IssueStatus{}, false, "invalid status icon", nil
	}
	color := newStatusDefaultColor[category]
	if strings.TrimSpace(in.Color) != "" {
		c, err := normalizeColor(in.Color)
		if err != nil {
			return db.IssueStatus{}, false, err.Error(), nil
		}
		color = c
	}
	// A status with this name already exists: reuse it instead of failing,
	// so the same template applied twice lands on the same statuses.
	entries, err := qtx.ListIssueStatusEntries(ctx, db.ListIssueStatusEntriesParams{WorkspaceID: wsUUID, IncludeArchived: false})
	if err != nil {
		return db.IssueStatus{}, false, "", err
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return e, false, "", nil
		}
	}
	if !allowCreate {
		return db.IssueStatus{}, false, "", errStatusCreateForbidden
	}
	entry, msg, err := createIssueStatusEntryLocked(ctx, qtx, wsUUID, category, db.CreateIssueStatusEntryParams{
		WorkspaceID: wsUUID,
		Name:        name,
		Category:    category,
		Color:       color,
		Icon:        in.Icon,
	})
	if err != nil && isUniqueViolation(err) {
		return db.IssueStatus{}, false, fmt.Sprintf("a status named %q already exists", name), nil
	}
	return entry, err == nil && msg == "", msg, err
}

// validateHandoffHandlers checks that each concrete handler exists in the
// workspace and that the caller may hand work to it — the same gate an
// assignment passes. Only changed handlers are checked, so an edit never
// fails on a handler someone else picked.
func (h *Handler) validateHandoffHandlers(ctx context.Context, r *http.Request, workspaceID string, steps, previous []issueworkflow.Step) (int, string) {
	before := map[issueworkflow.Handler]bool{}
	for _, s := range previous {
		before[s.Handler] = true
	}
	for _, s := range steps {
		if before[s.Handler] {
			continue
		}
		if status, msg := h.validateHandoffHandler(ctx, r, workspaceID, s); status != 0 {
			return status, msg
		}
	}
	return 0, ""
}

// validateHandoffHandler checks one step's handler like
// validateHandoffHandlers.
func (h *Handler) validateHandoffHandler(ctx context.Context, r *http.Request, workspaceID string, s issueworkflow.Step) (int, string) {
	switch s.Handler.Type {
	case issueworkflow.HandlerAgent, issueworkflow.HandlerSquad, issueworkflow.HandlerMember:
		id, err := parseUUIDString(s.Handler.ID)
		if err != nil {
			return http.StatusBadRequest, "invalid handler id"
		}
		return h.validateAssigneePair(ctx, r, workspaceID, pgtype.Text{String: s.Handler.Type, Valid: true}, id)
	case issueworkflow.HandlerSameAs:
		// The id is the fallback agent; it is optional.
		if s.Handler.ID == "" {
			return 0, ""
		}
		id, err := parseUUIDString(s.Handler.ID)
		if err != nil {
			return http.StatusBadRequest, "invalid handler id"
		}
		return h.validateAssigneePair(ctx, r, workspaceID, pgtype.Text{String: issueworkflow.HandlerAgent, Valid: true}, id)
	}
	return 0, ""
}

func parseUUIDString(s string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(s); err != nil || !id.Valid {
		return pgtype.UUID{}, errors.New("invalid uuid")
	}
	return id, nil
}

func (h *Handler) CreateIssueWorkflow(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	if !h.requireProjectWorkflowsV1(w, r) {
		return
	}
	var req IssueWorkflowWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Steps != nil && refuseMachineWorkflowWrite(w, r) {
		return
	}
	maxRuns, includeChildPRs, ruleMsg := runRuleParams(req)
	if ruleMsg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", ruleMsg)
		return
	}
	var name, description string
	if req.Name != nil {
		name = *req.Name
	}
	if req.Description != nil {
		description = *req.Description
	}
	var inputs []IssueWorkflowStepInput
	if req.Steps != nil {
		inputs = *req.Steps
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if err := qtx.LockIssueStatusCatalog(ctx, wsUUID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	// Store Default before creating statuses for this workflow, so they
	// never join Default's snapshot.
	if _, err := issueworkflow.EnsureDefault(ctx, qtx, wsUUID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	steps, createdStatuses, msg, err := resolveStepInputs(ctx, qtx, wsUUID, inputs, isWorkspaceAdmin(member), nil)
	if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	if errors.Is(err, errStatusCreateForbidden) {
		writeErrorCode(w, http.StatusForbidden, "status_create_forbidden", err.Error())
		return
	}
	if err != nil {
		slog.Warn("CreateIssueWorkflow statuses failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	name, description, steps = issueworkflow.Normalize(name, description, steps)
	catalog, err := h.workflowStatusCatalog(ctx, qtx, wsUUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load issue statuses")
		return
	}
	if err := issueworkflow.Validate(name, description, steps, false, catalog); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", err.Error())
		return
	}
	if msg, err := h.refuseNewPRMergedEdge(ctx, qtx, wsUUID, nil, steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	} else if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	if msg, err := h.subWorkflowTargetsMessage(ctx, qtx, wsUUID, pgtype.UUID{}, steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	} else if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	if msg, err := missingWebhookEndpoint(ctx, qtx, wsUUID, pgtype.UUID{}, steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	} else if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	if status, msg := h.validateHandoffHandlers(ctx, r, workspaceID, steps, nil); status != 0 {
		writeErrorCode(w, status, "invalid_handoff", msg)
		return
	}
	raw, err := issueworkflow.EncodeSteps(steps)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	row, err := qtx.CreateIssueWorkflow(ctx, db.CreateIssueWorkflowParams{
		WorkspaceID:      wsUUID,
		Name:             name,
		Description:      description,
		InitialStatusKey: issueworkflow.StartStatus,
		Steps:            raw,
		OwnerID:          member.UserID,
		MaxRunsPerIssue:  maxRuns,
		IncludeChildPrs:  includeChildPRs,
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeErrorCode(w, http.StatusConflict, "workflow_name_taken", "a workflow with this name already exists")
			return
		}
		slog.Warn("CreateIssueWorkflow failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	if len(createdStatuses) > 0 {
		h.publishIssueStatusChanged(workspaceID, member, "created", false)
	}
	h.publishIssueWorkflowChanged(workspaceID, member, "created")
	h.writeIssueWorkflow(w, r, http.StatusCreated, row)
}

// mappingPlan computes which statuses issues of projectIDs are on that
// allowed() rejects, with a suggested target for each.
func mappingPlan(counts []db.CountProjectIssuesByStatusRow, allowed func(string) bool, suggest func(string) string) workflowMappingPlan {
	plan := workflowMappingPlan{Required: []StatusMappingRequirement{}, Unchanged: []StatusIssueCount{}}
	for _, c := range counts {
		plan.TotalIssues += c.IssueCount
		if allowed(c.Status) {
			plan.Unchanged = append(plan.Unchanged, StatusIssueCount{StatusKey: c.Status, IssueCount: c.IssueCount})
			continue
		}
		plan.AffectedIssues += c.IssueCount
		plan.Required = append(plan.Required, StatusMappingRequirement{
			StatusKey:          c.Status,
			IssueCount:         c.IssueCount,
			SuggestedStatusKey: suggest(c.Status),
		})
	}
	sort.Slice(plan.Required, func(i, j int) bool { return plan.Required[i].StatusKey < plan.Required[j].StatusKey })
	return plan
}

// checkMapping verifies a mapping covers every required status with a target
// the destination accepts. It returns the first problem as a message.
func checkMapping(plan workflowMappingPlan, mapping map[string]string, targetAllowed func(string) bool) string {
	for _, req := range plan.Required {
		target, ok := mapping[req.StatusKey]
		if !ok || target == "" {
			return fmt.Sprintf("choose a destination status for the %d issue(s) on %q", req.IssueCount, req.StatusKey)
		}
		if !targetAllowed(target) {
			return fmt.Sprintf("destination status %q for %q is not part of the target workflow", target, req.StatusKey)
		}
	}
	return ""
}

func writeMappingRequired(w http.ResponseWriter, plan workflowMappingPlan, msg string) {
	writeJSON(w, http.StatusConflict, map[string]any{
		"error": msg,
		"code":  "workflow_status_mapping_required",
		"plan":  plan,
	})
}

// remapIssues applies a validated mapping inside the caller's transaction.
// An issue it moves into a done or closed status ends its wakeups, as any
// status write does; the returned runs are for the caller's post-commit
// broadcast. Each moved issue gets its status_changed row in the same
// transaction, attributed to the member who made the workflow change.
func remapIssues(ctx context.Context, qtx *db.Queries, wsUUID pgtype.UUID, projectIDs []pgtype.UUID, plan workflowMappingPlan, mapping map[string]string, actorID string) ([]db.Issue, []db.AgentTaskQueue, error) {
	trigger := service.StatusTrigger{
		Cause:   service.StatusCause{Kind: service.StatusCauseWorkflowRemap, By: service.StatusCauseActor{Type: "member", ID: actorID}},
		Channel: "unknown",
	}
	var changed []db.Issue
	var cancelled []db.AgentTaskQueue
	for _, req := range plan.Required {
		rows, err := qtx.RemapProjectIssueStatus(ctx, db.RemapProjectIssueStatusParams{
			WorkspaceID: wsUUID,
			ProjectIds:  projectIDs,
			FromStatus:  req.StatusKey,
			ToStatus:    mapping[req.StatusKey],
		})
		if err != nil {
			return nil, nil, err
		}
		for _, issue := range rows {
			if _, err := service.RecordStatusChange(ctx, qtx, issue, req.StatusKey, issue.Status, trigger, nil); err != nil {
				return nil, nil, fmt.Errorf("record status change: %w", err)
			}
			retired, err := service.RetireOutgoingStepWakeups(ctx, qtx, req.StatusKey, issue)
			if err != nil {
				return nil, nil, err
			}
			cancelled = append(cancelled, retired...)
			stopped, err := service.StopClosedIssueWakeups(ctx, qtx, issue)
			if err != nil {
				return nil, nil, err
			}
			cancelled = append(cancelled, stopped...)
		}
		changed = append(changed, rows...)
	}
	return changed, cancelled, nil
}

func (h *Handler) UpdateIssueWorkflow(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	var req IssueWorkflowWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	maxRuns, includeChildPRs, ruleMsg := runRuleParams(req)
	if ruleMsg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", ruleMsg)
		return
	}
	if req.LintOverride != nil && strings.TrimSpace(*req.LintOverride) == "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", "lint_override needs a reason")
		return
	}
	machine := isMachineCredentialActor(r)
	// A machine credential writes the budget fields only with a workflow.budget
	// decision (CHE-5228), alone: a budget write carries no step or name edit.
	// Every other machine write is refused with passkey_action_required (CHE-3482).
	budgetWrite := machine && (req.MaxRunsPerIssue != nil || req.IncludeChildPRs != nil)
	if budgetWrite && strings.TrimSpace(req.DecisionID) == "" {
		writeBudgetRequiresDecision(w)
		return
	}
	if !budgetWrite && h.refuseMachineWorkflowUpdate(w, r, wsUUID, idUUID, req.Steps) {
		return
	}
	carriesMore := req.Name != nil || req.Description != nil || req.StartStatusKey != nil || len(req.StatusMapping) > 0 || req.DryRun
	if budgetWrite && (req.Steps != nil || carriesMore) {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", "a decision-bound budget write carries the budget fields and the decision only")
		return
	}
	ctx := r.Context()

	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	// The exclusive catalog lock keeps a status archive from racing the step
	// validation below, and serializes concurrent edits of one workspace's
	// workflows.
	if err := qtx.LockIssueStatusCatalog(ctx, wsUUID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	current, err := qtx.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	// A bound agent write is authorized by its decision, checked below.
	if !machine && !h.canEditIssueWorkflow(r, member, current) {
		writeError(w, http.StatusForbidden, "only the workflow owner and workspace admins can change this workflow")
		return
	}
	if budgetWrite {
		h.updateBoundBudget(w, r, tx, qtx, member, current, req)
		return
	}
	// The budget fields are budget authority (CHE-2798 S1b, CHE-5228): an
	// interactive session changes them directly, anyone else through a
	// workflow.budget decision. A write that leaves them as stored keeps its
	// usual authorization. The budget start has no write path here.
	changesBudget := (req.MaxRunsPerIssue != nil && maxRuns.Int32 != current.MaxRunsPerIssue.Int32) ||
		(req.IncludeChildPRs != nil && includeChildPRs.Bool != current.IncludeChildPrs)
	if changesBudget && !isInteractiveRequest(r) {
		writeBudgetRequiresDecision(w)
		return
	}
	// Read under the exclusive catalog lock, so no other save can slip between
	// this check and the write below.
	if req.ExpectedVersion != nil && *req.ExpectedVersion != issueWorkflowVersion(current.UpdatedAt) {
		writeErrorCode(w, http.StatusConflict, "workflow_changed_elsewhere", "the workflow was changed by someone else since you opened it")
		return
	}
	var projects []db.Project
	if current.IsDefault {
		projects, err = qtx.ListProjectsUsingDefaultIssueWorkflow(ctx, wsUUID)
	} else {
		projects, err = qtx.ListProjectsUsingIssueWorkflow(ctx, db.ListProjectsUsingIssueWorkflowParams{WorkspaceID: wsUUID, WorkflowID: current.ID})
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	currentSteps, err := issueworkflow.DecodeSteps(current.Steps)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read workflow")
		return
	}
	name, description, steps := current.Name, current.Description, currentSteps
	if req.Name != nil && !current.IsDefault {
		name = *req.Name
	}
	if req.Description != nil {
		description = *req.Description
	}
	var createdStatuses []db.IssueStatus
	if req.Steps != nil {
		var msg string
		steps, createdStatuses, msg, err = resolveStepInputs(ctx, qtx, wsUUID, *req.Steps, isWorkspaceAdmin(member) && !machine, currentSteps)
		if msg != "" {
			writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
			return
		}
		if errors.Is(err, errStatusCreateForbidden) {
			writeErrorCode(w, http.StatusForbidden, "status_create_forbidden", err.Error())
			return
		}
		if err != nil {
			slog.Warn("UpdateIssueWorkflow statuses failed", append(logger.RequestAttrs(r), "error", err)...)
			writeError(w, http.StatusInternalServerError, "failed to save workflow")
			return
		}
	}
	keepStoredEntry(steps, currentSteps)
	if req.Steps != nil {
		keepStoredWaits(steps, *req.Steps, currentSteps)
	}
	name, description, steps = issueworkflow.Normalize(name, description, steps)
	catalog, err := h.workflowStatusCatalog(ctx, qtx, wsUUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load issue statuses")
		return
	}
	if err := issueworkflow.Validate(name, description, steps, current.IsDefault, catalog); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", err.Error())
		return
	}
	if msg, err := h.refuseNewPRMergedEdge(ctx, qtx, wsUUID, currentSteps, steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	} else if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	// The start status is checked against the steps this save leaves, so a
	// step edit cannot strand it.
	startStatus := pgtype.Text{}
	startKey := current.StartStatusKey.String
	if req.StartStatusKey != nil {
		startKey = strings.TrimSpace(*req.StartStatusKey)
		startStatus = pgtype.Text{String: startKey, Valid: true}
	}
	if err := issueworkflow.ValidateStartStatus(startKey, steps, catalog); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", err.Error())
		return
	}
	if msg, err := h.subWorkflowTargetsMessage(ctx, qtx, wsUUID, current.ID, steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	} else if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	if msg, err := missingWebhookEndpoint(ctx, qtx, wsUUID, current.ID, steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	} else if msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_workflow", msg)
		return
	}
	if status, msg := h.validateHandoffHandlers(ctx, r, workspaceID, steps, currentSteps); status != 0 {
		writeErrorCode(w, status, "invalid_handoff", msg)
		return
	}

	// Issues that override to this workflow are not remapped; an edit cannot
	// drop a status one of them still holds.
	if !current.IsDefault {
		held, err := qtx.ListOverrideIssueStatusesForWorkflow(ctx, db.ListOverrideIssueStatusesForWorkflowParams{WorkspaceID: wsUUID, WorkflowID: current.ID})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save workflow")
			return
		}
		after := issueworkflow.Definition{Steps: steps}
		for _, status := range held {
			if !after.Has(status) {
				writeErrorCode(w, http.StatusConflict, "workflow_in_use", fmt.Sprintf("issues that use this workflow are on %q; move them first", status))
				return
			}
		}
	}

	// Default accepts every status, so editing it never moves issues; issues
	// on a status it drops stay there and show under hidden columns.
	plan := workflowMappingPlan{Required: []StatusMappingRequirement{}, Unchanged: []StatusIssueCount{}}
	projectIDs := make([]pgtype.UUID, len(projects))
	for i, p := range projects {
		projectIDs[i] = p.ID
	}
	if !current.IsDefault && len(projectIDs) > 0 {
		next := issueworkflow.Definition{ID: current.ID, Name: name, Steps: steps}
		counts, err := qtx.CountProjectIssuesByStatus(ctx, db.CountProjectIssuesByStatusParams{WorkspaceID: wsUUID, ProjectIds: projectIDs})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save workflow")
			return
		}
		categoryOf := func(key string) string { return catalog[key].Category }
		plan = mappingPlan(counts, next.Has, func(key string) string { return issueworkflow.MoveTarget(next, key, categoryOf) })
		if req.DryRun {
			writeJSON(w, http.StatusOK, map[string]any{"dry_run": true, "plan": plan})
			return
		}
		if msg := checkMapping(plan, req.StatusMapping, next.Has); msg != "" {
			writeMappingRequired(w, plan, msg)
			return
		}
	} else if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"dry_run": true, "plan": plan})
		return
	}
	if machine {
		if err := h.verifyWorkflowWrite(ctx, tx, qtx, r, wsUUID, current.ID, req.DecisionBindingFields, currentSteps, steps); err != nil {
			writeDecisionError(w, err, "workflow write")
			return
		}
	}
	// Lint gate: every save lints the workflow as it would be left, and an
	// unwaived error refuses the save unless it carries a reason. A dry run
	// writes nothing, so it is not gated. It runs after the authority checks,
	// so a 403 or 409 is never masked by a 422.
	lintChecked := !req.DryRun
	var lintFindings []workflowlint.Finding
	var lintOverride pgtype.Text
	if lintChecked {
		proposed := issueworkflow.Definition{ID: current.ID, Name: name, IsDefault: current.IsDefault, Steps: steps, IncludeChildPRs: current.IncludeChildPrs}
		proposed.MaxRunsPerIssue = int(current.MaxRunsPerIssue.Int32)
		if maxRuns.Valid {
			proposed.MaxRunsPerIssue = int(maxRuns.Int32)
		}
		lintFindings, err = h.lintProposed(ctx, wsUUID, uuidToString(member.UserID), member.Role, current, proposed, catalog, projects, false)
		if err != nil {
			slog.Warn("UpdateIssueWorkflow lint failed", append(logger.RequestAttrs(r), "error", err)...)
			writeError(w, http.StatusInternalServerError, "failed to lint workflow")
			return
		}
		if errs := unwaivedErrors(lintFindings); len(errs) > 0 {
			if req.LintOverride == nil {
				writeLintRefusal(w, errs)
				return
			}
			lintOverride = pgtype.Text{String: strings.TrimSpace(*req.LintOverride), Valid: true}
		}
	}

	raw, err := issueworkflow.EncodeSteps(steps)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	findingsRaw, err := json.Marshal(storableFindings(lintFindings))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	row, err := qtx.UpdateIssueWorkflow(ctx, db.UpdateIssueWorkflowParams{
		ID:               current.ID,
		WorkspaceID:      wsUUID,
		Name:             name,
		Description:      description,
		InitialStatusKey: issueworkflow.StartStatus,
		Steps:            raw,
		MaxRunsPerIssue:  maxRuns,
		IncludeChildPrs:  includeChildPRs,

		LintChecked:        lintChecked,
		LintOverrideReason: lintOverride,
		LintFindings:       findingsRaw,
		StartStatusKey:     startStatus,
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeErrorCode(w, http.StatusConflict, "workflow_name_taken", "a workflow with this name already exists")
			return
		}
		slog.Warn("UpdateIssueWorkflow failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	if lintOverride.Valid {
		// The row keeps only the last override; this log keeps every one with
		// the version it let through.
		if err := qtx.InsertIssueWorkflowLintOverride(ctx, db.InsertIssueWorkflowLintOverrideParams{
			WorkspaceID: wsUUID, WorkflowID: row.ID, Version: row.UpdatedAt,
			Reason: lintOverride.String, ActorID: member.UserID,
		}); err != nil {
			slog.Warn("UpdateIssueWorkflow override log failed", append(logger.RequestAttrs(r), "error", err)...)
			writeError(w, http.StatusInternalServerError, "failed to save workflow")
			return
		}
	}
	changed, cancelledWakeups, err := remapIssues(ctx, qtx, wsUUID, projectIDs, plan, req.StatusMapping, uuidToString(member.UserID))
	if err != nil {
		slog.Warn("UpdateIssueWorkflow remap failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to move issues to the new statuses")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	// Remapping is an administrative move: snapshots only, so it neither
	// notifies subscribers per issue nor looks like a handoff.
	h.publishIssueSnapshots(ctx, changed, "member", uuidToString(member.UserID))
	h.broadcastCancelledWakeups(ctx, wsUUID, cancelledWakeups)
	if len(createdStatuses) > 0 {
		h.publishIssueStatusChanged(workspaceID, member, "created", false)
	}
	h.publishIssueWorkflowChanged(workspaceID, member, "updated")
	resp := h.issueWorkflowResponse(ctx, row, h.workflowProjectVisibility(r, row))
	if lintChecked {
		// The saver sees every finding of this save; the stored readback
		// leaves the agent-derived ones out.
		resp.LintFindings = lintFindings
	}
	writeJSON(w, http.StatusOK, resp)
}

// updateBoundBudget applies an agent's workflow.budget write: the owner's card
// named the budget before and after, and the digests prove this write is that
// change and nothing wider. It commits qtx's transaction.
func (h *Handler) updateBoundBudget(w http.ResponseWriter, r *http.Request, tx pgx.Tx, qtx *db.Queries, member db.Member, current db.IssueWorkflow, req IssueWorkflowWriteRequest) {
	ctx := r.Context()
	id := uuidToString(current.ID)
	liveCap, liveChildren := storedBudget(current)
	afterCap, afterChildren := budgetAfter(current, req.MaxRunsPerIssue, req.IncludeChildPRs)
	if err := h.verifyBoundDigests(ctx, qtx, r, current.WorkspaceID, req.DecisionBindingFields, workflowBudgetField,
		decisionaction.WorkflowBudgetDigest(id, liveCap, liveChildren), decisionaction.WorkflowBudgetDigest(id, afterCap, afterChildren)); err != nil {
		writeDecisionError(w, err, "workflow budget write")
		return
	}
	row, err := qtx.UpdateIssueWorkflow(ctx, budgetUpdateParams(current, req.MaxRunsPerIssue, req.IncludeChildPRs))
	if err != nil {
		slog.Warn("UpdateIssueWorkflow budget failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save workflow")
		return
	}
	h.publishIssueWorkflowChanged(uuidToString(current.WorkspaceID), member, "updated")
	h.writeIssueWorkflow(w, r, http.StatusOK, row)
}

func (h *Handler) DeleteIssueWorkflow(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete workflow")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if err := qtx.LockIssueStatusCatalog(ctx, wsUUID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete workflow")
		return
	}
	row, err := qtx.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	if !h.canEditIssueWorkflow(r, member, row) {
		writeError(w, http.StatusForbidden, "only the workflow owner and workspace admins can change this workflow")
		return
	}
	if row.IsDefault {
		writeErrorCode(w, http.StatusBadRequest, "workflow_is_default", "the Default workflow cannot be deleted")
		return
	}
	projects, err := qtx.ListProjectsUsingIssueWorkflow(ctx, db.ListProjectsUsingIssueWorkflowParams{WorkspaceID: wsUUID, WorkflowID: idUUID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete workflow")
		return
	}
	if !isInteractiveRequest(r) {
		widens, err := workflowDeleteWidensBudget(ctx, qtx, row, len(projects) > 0)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to delete workflow")
			return
		}
		if widens {
			writeBudgetRebindingRefused(w)
			return
		}
	}
	if len(projects) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":         fmt.Sprintf("%d project(s) still use this workflow; switch them to another workflow first", len(projects)),
			"code":          "workflow_in_use",
			"project_count": len(projects),
		})
		return
	}
	overrides, err := qtx.CountIssuesOverridingToIssueWorkflow(ctx, db.CountIssuesOverridingToIssueWorkflowParams{WorkspaceID: wsUUID, WorkflowID: idUUID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete workflow")
		return
	}
	if overrides > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":       fmt.Sprintf("%d issue(s) still use this workflow; switch them to another workflow first", overrides),
			"code":        "workflow_in_use",
			"issue_count": overrides,
		})
		return
	}
	n, err := qtx.DeleteIssueWorkflow(ctx, db.DeleteIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete workflow")
		return
	}
	if n == 0 {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete workflow")
		return
	}
	h.publishIssueWorkflowChanged(workspaceID, member, "deleted")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) publishIssueWorkflowChanged(workspaceID string, actor db.Member, action string) {
	h.publish(protocol.EventIssueWorkflowChanged, workspaceID, "member", uuidToString(actor.UserID), map[string]any{
		"action": action,
	})
}

// publishProjectWorkflowUpdate announces a project whose workflow settings
// changed and returns the project as the API shapes it.
func (h *Handler) publishProjectWorkflowUpdate(ctx context.Context, workspaceID string, member db.Member, project db.Project) ProjectResponse {
	resp := projectToResponse(project)
	h.fillProjectIssueStats(ctx, &resp, project)
	resp.ResourceCount = h.loadProjectResourceCount(ctx, project.ID)
	h.publish(protocol.EventProjectUpdated, workspaceID, "member", uuidToString(member.UserID), map[string]any{"project": resp})
	return resp
}

// loadProjectForWorkflowWrite resolves the {id} project and checks that the
// caller may change its workflow settings.
func (h *Handler) loadProjectForWorkflowWrite(w http.ResponseWriter, r *http.Request) (db.Project, db.Member, string, bool) {
	return h.loadProjectIDForWorkflowWrite(w, r, chi.URLParam(r, "id"))
}

// loadProjectIDForWorkflowWrite is loadProjectForWorkflowWrite for a project
// id the request body names.
func (h *Handler) loadProjectIDForWorkflowWrite(w http.ResponseWriter, r *http.Request, id string) (db.Project, db.Member, string, bool) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return db.Project{}, db.Member{}, "", false
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return db.Project{}, db.Member{}, "", false
	}
	projectUUID, ok := parseUUIDOrBadRequest(w, id, "project id")
	if !ok {
		return db.Project{}, db.Member{}, "", false
	}
	project, err := h.Queries.GetProjectInWorkspace(r.Context(), db.GetProjectInWorkspaceParams{ID: projectUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "project not found")
		return db.Project{}, db.Member{}, "", false
	}
	if !h.requireProjectVisible(w, r, workspaceID, project.ID, http.StatusNotFound, "project not found") {
		return db.Project{}, db.Member{}, "", false
	}
	if !h.canManageProjectWorkflow(r, member, project) {
		writeError(w, http.StatusForbidden, "only workspace admins and the project lead can change this project's workflow")
		return db.Project{}, db.Member{}, "", false
	}
	return project, member, workspaceID, true
}

type SetProjectWorkflowRequest struct {
	// WorkflowID is the workflow to use; null switches back to the workspace
	// Default workflow.
	WorkflowID    *string           `json:"workflow_id"`
	StatusMapping map[string]string `json:"status_mapping,omitempty"`
	DryRun        bool              `json:"dry_run,omitempty"`
}

// SetProjectWorkflow switches the workflow a project uses. Issues on statuses
// the new workflow does not list move to the statuses the caller maps them to,
// in the same transaction. The move is administrative: it neither reassigns
// issues nor starts runs.
func (h *Handler) SetProjectWorkflow(w http.ResponseWriter, r *http.Request) {
	loaded, member, workspaceID, ok := h.loadProjectForWorkflowWrite(w, r)
	if !ok {
		return
	}
	wsUUID := loaded.WorkspaceID
	var req SetProjectWorkflowRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var targetID pgtype.UUID
	if req.WorkflowID != nil && *req.WorkflowID != "" {
		if !h.requireProjectWorkflowsV1(w, r) {
			return
		}
		id, ok := parseUUIDOrBadRequest(w, *req.WorkflowID, "workflow_id")
		if !ok {
			return
		}
		targetID = id
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to change workflow")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	// Shared catalog lock: a workflow edit (exclusive) cannot change the
	// target's steps between the census and the remap below.
	if err := qtx.LockIssueStatusCatalogShared(ctx, wsUUID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to change workflow")
		return
	}
	project, err := qtx.LockProjectForWorkflowChange(ctx, db.LockProjectForWorkflowChangeParams{ID: loaded.ID, WorkspaceID: wsUUID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to change workflow")
		return
	}
	target, targetID, err := loadSwitchTarget(ctx, qtx, wsUUID, targetID)
	if errors.Is(err, errSwitchTargetMissing) {
		writeError(w, http.StatusBadRequest, "workflow not found in this workspace")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read workflow")
		return
	}
	var host db.Issue
	openCard, quickCard := false, false
	if !isInteractiveRequest(r) {
		verdict, err := projectSwitchWidensBudget(ctx, qtx, project, target)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to change workflow")
			return
		}
		// A task token that names its run asks the owners for a switch that
		// widens a run budget (CHE-10137) or lands in Quick (CHE-7734); any other
		// credential is refused.
		var hosted bool
		if verdict.refused() && r.Header.Get("X-Actor-Source") == "task_token" {
			host, hosted = h.runIssue(r)
		}
		switch {
		case hosted:
			openCard = true
			quickCard = verdict.intoQuick
		case verdict.refused():
			writeProjectSwitchRefused(w)
			return
		}
	}
	if !openCard && refuseCardOnlyWrite(w, r) {
		return
	}
	switchPlan, err := planProjectSwitch(ctx, qtx, project, target)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load issue statuses")
		return
	}
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"dry_run": true, "plan": switchPlan.plan})
		return
	}
	if msg := checkMapping(switchPlan.plan, req.StatusMapping, switchPlan.accepts); msg != "" {
		writeMappingRequired(w, switchPlan.plan, msg)
		return
	}
	if openCard {
		params, err := projectWorkflowQuickParams(ctx, qtx, switchPlan, target, targetID, req.StatusMapping)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to change workflow")
			return
		}
		// Release the project and catalog locks before the card takes its own.
		if err := tx.Rollback(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to change workflow")
			return
		}
		var opened RunBudgetActionResponse
		if quickCard {
			opened, err = h.openProjectWorkflowQuickCard(ctx, host, project, params)
		} else {
			opened, err = h.openProjectWorkflowSetCard(ctx, host, []projectSwitchSeal{{project: project, params: params}})
		}
		if err != nil {
			writeDecisionError(w, err, "project workflow request")
			return
		}
		writeJSON(w, http.StatusAccepted, opened)
		return
	}
	updated, changed, cancelledWakeups, err := applyProjectSwitch(ctx, qtx, switchPlan, targetID, req.StatusMapping, uuidToString(member.UserID))
	if err != nil {
		slog.Warn("SetProjectWorkflow failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to move issues to the new statuses")
		return
	}
	if err := h.writeAudit(ctx, qtx, r, projectSwitchAudit(project, updated, len(changed))); err != nil {
		writeAuditFailure(w, r, err, "project.workflow.update")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to change workflow")
		return
	}
	h.publishIssueSnapshots(ctx, changed, "member", uuidToString(member.UserID))
	h.broadcastCancelledWakeups(ctx, wsUUID, cancelledWakeups)
	resp := h.publishProjectWorkflowUpdate(ctx, workspaceID, member, updated)
	writeJSON(w, http.StatusOK, map[string]any{
		"project":        resp,
		"updated_issues": len(changed),
		"plan":           switchPlan.plan,
	})
}

var errSwitchTargetMissing = errors.New("workflow not found in this workspace")

// loadSwitchTarget resolves the workflow a project switch names: nil for
// Default, and the Default row is the same as none, so the returned id is zero
// then.
func loadSwitchTarget(ctx context.Context, q *db.Queries, wsUUID, targetID pgtype.UUID) (*issueworkflow.Definition, pgtype.UUID, error) {
	if !targetID.Valid {
		return nil, targetID, nil
	}
	row, err := q.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: targetID, WorkspaceID: wsUUID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, targetID, errSwitchTargetMissing
	}
	if err != nil {
		return nil, targetID, err
	}
	def, err := issueworkflow.Decode(row)
	if err != nil {
		return nil, targetID, err
	}
	if def.IsDefault {
		return nil, pgtype.UUID{}, nil
	}
	return &def, targetID, nil
}

// projectSwitchPlan is what switching a project's workflow does to its issues,
// read under the catalog and project locks the caller holds.
type projectSwitchPlan struct {
	project db.Project
	plan    workflowMappingPlan
	// accepts says whether the new workflow takes a status an issue can move to.
	accepts func(string) bool
}

func planProjectSwitch(ctx context.Context, q *db.Queries, project db.Project, target *issueworkflow.Definition) (projectSwitchPlan, error) {
	catalog, err := loadWorkflowStatusCatalog(ctx, q, project.WorkspaceID)
	if err != nil {
		return projectSwitchPlan{}, err
	}
	// The Default workflow accepts every catalog status, archived included:
	// issues already on an archived status keep it, as they always have.
	allowed := func(key string) bool {
		if target == nil {
			_, ok := catalog[key]
			return ok
		}
		return target.Has(key)
	}
	accepts := func(key string) bool {
		if target == nil {
			entry, ok := catalog[key]
			return ok && !entry.Archived
		}
		return target.Has(key)
	}
	counts, err := q.CountProjectIssuesByStatus(ctx, db.CountProjectIssuesByStatusParams{WorkspaceID: project.WorkspaceID, ProjectIds: []pgtype.UUID{project.ID}})
	if err != nil {
		return projectSwitchPlan{}, err
	}
	categoryOf := func(key string) string { return catalog[key].Category }
	plan := mappingPlan(counts, allowed, func(key string) string {
		if target == nil {
			return issuestatus.Todo
		}
		return issueworkflow.MoveTarget(*target, key, categoryOf)
	})
	return projectSwitchPlan{project: project, plan: plan, accepts: accepts}, nil
}

// applyProjectSwitch writes the switch and moves the issues the mapping names,
// in the caller's transaction. The returned wakeups are for its post-commit
// broadcast.
func applyProjectSwitch(ctx context.Context, q *db.Queries, sw projectSwitchPlan, targetID pgtype.UUID, mapping map[string]string, actorID string) (db.Project, []db.Issue, []db.AgentTaskQueue, error) {
	updated, err := q.SetProjectWorkflow(ctx, db.SetProjectWorkflowParams{ID: sw.project.ID, WorkspaceID: sw.project.WorkspaceID, WorkflowID: targetID})
	if err != nil {
		return db.Project{}, nil, nil, err
	}
	changed, cancelled, err := remapIssues(ctx, q, sw.project.WorkspaceID, []pgtype.UUID{sw.project.ID}, sw.plan, mapping, actorID)
	if err != nil {
		return db.Project{}, nil, nil, err
	}
	return updated, changed, cancelled, nil
}

func projectSwitchAudit(before, after db.Project, remapped int) auditInput {
	return auditInput{
		Kind:        "project.workflow.update",
		WorkspaceID: before.WorkspaceID,
		TargetID:    before.ID,
		Before:      map[string]any{"workflow_id": optionalUUIDString(before.WorkflowID)},
		After:       map[string]any{"workflow_id": optionalUUIDString(after.WorkflowID), "issues_remapped": remapped},
	}
}

// SetIssueWorkflowHandoffRequest is a column's handoff. CopyForProjectID,
// when set, leaves the workflow as it is and saves the handoff on a copy of
// it that only that project uses.
type SetIssueWorkflowHandoffRequest struct {
	IssueWorkflowStepPayload
	CopyForProjectID string `json:"copy_for_project_id,omitempty"`
	// DecisionBindingFields let an agent task token write the handoff.
	DecisionBindingFields
}

// SetIssueWorkflowHandoff saves what a workflow does when an issue enters
// one of its columns: who it is handed to, the instructions their run gets,
// and where the handler moves it next. It applies to every project using the
// workflow, unless the caller asks for a copy for one project: the project
// then switches to the copy in the same transaction. The copy lists the same
// statuses, so no issue moves.
func (h *Handler) SetIssueWorkflowHandoff(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	var req SetIssueWorkflowHandoffRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if refuseMachineWorkflowWrite(w, r) {
		return
	}
	machine := isMachineCredentialActor(r)
	if machine && req.CopyForProjectID != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_handoff", "a decision-bound write cannot copy the workflow for a project")
		return
	}
	if msg := routeByInstructionsConflict(chi.URLParam(r, "status"), req.RouteByInstructions, req.NextStatusKey, req.BackStatusKey); msg != "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_handoff", msg)
		return
	}
	handsOff := issueworkflow.NormalizeHandoff(payloadToStep(chi.URLParam(r, "status"), req.IssueWorkflowStepPayload, nil))
	if (handsOff.HandsOff() || req.CopyForProjectID != "") && !h.requireProjectWorkflowsV1(w, r) {
		return
	}
	var copyFor pgtype.UUID
	if req.CopyForProjectID != "" {
		copyFor, ok = parseUUIDOrBadRequest(w, req.CopyForProjectID, "copy_for_project_id")
		if !ok {
			return
		}
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if err := qtx.LockIssueStatusCatalog(ctx, wsUUID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	current, err := qtx.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	// A bound agent write is authorized by its decision, checked below.
	if !machine && !h.canEditIssueWorkflow(r, member, current) {
		writeError(w, http.StatusForbidden, "only the workflow owner and workspace admins can change this workflow")
		return
	}
	def, err := issueworkflow.Decode(current)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read workflow")
		return
	}
	step := issueworkflow.NormalizeHandoff(payloadToStep(chi.URLParam(r, "status"), req.IssueWorkflowStepPayload, def.Steps))
	// The handoff form knows nothing of edges or a sub-workflow: keep the step's own.
	if stored, ok := def.Step(step.StatusKey); ok {
		if step.Edges == nil {
			step.Edges = stored.Edges
		}
		if step.SubWorkflow == nil {
			step.SubWorkflow = stored.SubWorkflow
		}
		if step.Entry == nil {
			step.Entry = stored.Entry
		}
		if step.AutoClose == nil {
			step.AutoClose = stored.AutoClose
		}
		if req.WaitsOnOpenDecision == nil {
			step.WaitsOnOpenDecision = stored.WaitsOnOpenDecision
		}
	}
	if err := issueworkflow.ValidateHandoff(step, def); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_handoff", err.Error())
		return
	}
	if status, msg := h.validateHandoffHandlers(ctx, r, workspaceID, []issueworkflow.Step{step}, def.Steps); status != 0 {
		writeErrorCode(w, status, "invalid_handoff", msg)
		return
	}
	previous := slices.Clone(def.Steps)
	for i, s := range def.Steps {
		if s.StatusKey == step.StatusKey {
			def.Steps[i] = step
		}
	}
	if machine {
		if err := h.verifyWorkflowWrite(ctx, tx, qtx, r, wsUUID, def.ID, req.DecisionBindingFields, previous, def.Steps); err != nil {
			writeDecisionError(w, err, "workflow write")
			return
		}
	}
	// A copy is a new workflow and starts with no endpoints, so every webhook
	// edge it would carry is unbacked.
	endpointsOn := current.ID
	if copyFor.Valid {
		endpointsOn = pgtype.UUID{}
	}
	if msg, err := missingWebhookEndpoint(ctx, qtx, wsUUID, endpointsOn, def.Steps); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	} else if msg != "" {
		if copyFor.Valid {
			msg += " (a project copy does not inherit endpoints)"
		}
		writeErrorCode(w, http.StatusBadRequest, "invalid_handoff", msg)
		return
	}
	raw, err := issueworkflow.EncodeSteps(def.Steps)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	if copyFor.Valid {
		h.saveHandoffOnProjectCopy(w, r, qtx, tx, member, workspaceID, current, raw, copyFor)
		return
	}
	row, err := qtx.UpdateIssueWorkflow(ctx, db.UpdateIssueWorkflowParams{
		ID:               current.ID,
		WorkspaceID:      wsUUID,
		Name:             current.Name,
		Description:      current.Description,
		InitialStatusKey: issueworkflow.StartStatus,
		Steps:            raw,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	h.publishIssueWorkflowChanged(workspaceID, member, "updated")
	h.writeIssueWorkflow(w, r, http.StatusOK, row)
}

// saveHandoffOnProjectCopy finishes SetIssueWorkflowHandoff for a copy:
// steps already carry the new handoff. The caller holds the exclusive catalog
// lock in tx.
func (h *Handler) saveHandoffOnProjectCopy(w http.ResponseWriter, r *http.Request, qtx *db.Queries, tx pgx.Tx, member db.Member, workspaceID string, source db.IssueWorkflow, steps []byte, projectID pgtype.UUID) {
	ctx := r.Context()
	if source.IsDefault {
		writeErrorCode(w, http.StatusBadRequest, "invalid_handoff", "the Default workflow cannot be copied for one project")
		return
	}
	project, err := qtx.LockProjectForWorkflowChange(ctx, db.LockProjectForWorkflowChangeParams{ID: projectID, WorkspaceID: source.WorkspaceID})
	if err != nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	if project.WorkflowID != source.ID {
		writeErrorCode(w, http.StatusConflict, "invalid_handoff", "the project does not use this workflow")
		return
	}
	// The copy switches the project's workflow, which only admins and the
	// project's lead may do.
	if !h.canManageProjectWorkflow(r, member, project) {
		writeError(w, http.StatusForbidden, "only workspace admins and the project lead can change this project's workflow")
		return
	}
	existing, err := qtx.ListIssueWorkflows(ctx, source.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	taken := make(map[string]bool, len(existing))
	for _, row := range existing {
		taken[strings.ToLower(row.Name)] = true
	}
	row, err := qtx.CreateIssueWorkflow(ctx, db.CreateIssueWorkflowParams{
		WorkspaceID:      source.WorkspaceID,
		Name:             projectCopyName(source.Name, project.Title, taken),
		Description:      source.Description,
		InitialStatusKey: issueworkflow.StartStatus,
		Steps:            steps,
		OwnerID:          member.UserID,
		MaxRunsPerIssue:  source.MaxRunsPerIssue,
		IncludeChildPrs:  pgtype.Bool{Bool: source.IncludeChildPrs, Valid: true},
	})
	if err != nil {
		slog.Warn("SetIssueWorkflowHandoff copy failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	if !isInteractiveRequest(r) {
		def, err := issueworkflow.Decode(row)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save handoff")
			return
		}
		verdict, err := projectSwitchWidensBudget(ctx, qtx, project, &def)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save handoff")
			return
		}
		if verdict.refused() {
			writeBudgetRebindingRefused(w)
			return
		}
	}
	updated, err := qtx.SetProjectWorkflow(ctx, db.SetProjectWorkflowParams{ID: project.ID, WorkspaceID: source.WorkspaceID, WorkflowID: row.ID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save handoff")
		return
	}
	h.publishIssueWorkflowChanged(workspaceID, member, "created")
	h.publishProjectWorkflowUpdate(ctx, workspaceID, member, updated)
	h.writeIssueWorkflow(w, r, http.StatusCreated, row)
}

// projectCopyName names a workflow copied for one project, "Workflow
// (Project)", numbered when that name is taken and cut to the name limit.
func projectCopyName(workflow, project string, taken map[string]bool) string {
	for n := 1; ; n++ {
		suffix := " (" + project + ")"
		if n > 1 {
			suffix = " (" + project + " " + strconv.Itoa(n) + ")"
		}
		base := []rune(workflow)
		room := issueworkflow.MaxNameRunes - utf8.RuneCountInString(suffix)
		if room < 1 {
			suffix = " " + strconv.Itoa(n)
			room = issueworkflow.MaxNameRunes - len(suffix)
		}
		if room < len(base) {
			base = base[:room]
		}
		name := strings.TrimSpace(string(base)) + suffix
		if !taken[strings.ToLower(name)] {
			return name
		}
	}
}

// PreviewIssueWorkflowBriefRequest is a handoff being edited. ProjectID, when
// set, names the project the preview is for.
type PreviewIssueWorkflowBriefRequest struct {
	IssueWorkflowStepPayload
	ProjectID string `json:"project_id,omitempty"`
	// Steps, when set, is the editor's unsaved workflow: its existing
	// statuses with their handoffs, so the preview's map matches the draft —
	// a column the draft removed is gone from it (MUL-11131).
	Steps []IssueWorkflowStepPayload `json:"steps,omitempty"`
}

// PreviewIssueWorkflowBrief renders the brief a column's handler would
// receive, for a handoff being edited before it is saved.
func (h *Handler) PreviewIssueWorkflowBrief(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	idUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workflow id")
	if !ok {
		return
	}
	var req PreviewIssueWorkflowBriefRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	ctx := r.Context()
	row, err := h.Queries.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	def, err := issueworkflow.Decode(row)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read workflow")
		return
	}
	projectName := ""
	if req.ProjectID != "" {
		if id, err := parseUUIDString(req.ProjectID); err == nil {
			hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
			if !ok {
				return
			}
			// A project the caller may not see is previewed like an unknown one.
			if p, err := h.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: id, WorkspaceID: wsUUID}); err == nil && hidden.CanSeeProject(p.ID) {
				projectName = p.Title
			}
		}
	}
	if len(req.Steps) > 0 {
		draft := make([]issueworkflow.Step, 0, len(req.Steps))
		for _, s := range req.Steps {
			draft = append(draft, issueworkflow.NormalizeHandoff(payloadToStep(s.StatusKey, s, def.Steps)))
		}
		// The brief names every step's handler; check them as for the step.
		if status, msg := h.validateHandoffHandlers(ctx, r, workspaceID, draft, def.Steps); status != 0 {
			writeError(w, status, msg)
			return
		}
		def.Steps = issueworkflow.Arrange(draft)
	}
	step := issueworkflow.NormalizeHandoff(payloadToStep(req.StatusKey, req.IssueWorkflowStepPayload, def.Steps))
	if !def.Has(step.StatusKey) {
		writeError(w, http.StatusBadRequest, "status_key is not a column of this workflow")
		return
	}
	// The brief names the draft's handler, so an unchecked id would let the
	// caller read the name of a user outside this workspace.
	if status, msg := h.validateHandoffHandlers(ctx, r, workspaceID, []issueworkflow.Step{step}, def.Steps); status != 0 {
		writeError(w, status, msg)
		return
	}
	for i, s := range def.Steps {
		if s.StatusKey == step.StatusKey {
			def.Steps[i] = step
		}
	}
	resolver := issuestatus.NewResolver(wsUUID)
	brief := issueworkflow.Brief(issueworkflow.BriefInput{
		Workflow:        def,
		ProjectName:     projectName,
		StatusKey:       step.StatusKey,
		IssueIdentifier: h.getIssuePrefix(ctx, wsUUID) + "-123",
		StatusName: func(key string) string {
			return resolver.Name(ctx, h.Queries, key)
		},
		EffectiveStatus: func(key string) string {
			return resolver.Effective(ctx, h.Queries, key)
		},
		StatusCategory: func(key string) string {
			return resolver.Category(ctx, h.Queries, key)
		},
		StatusDescription: func(key string) string {
			return resolver.Description(ctx, h.Queries, key)
		},
		HandlerName: func(s issueworkflow.Step) string {
			switch s.Handler.Type {
			case issueworkflow.HandlerAgent, issueworkflow.HandlerSquad, issueworkflow.HandlerMember:
				id, err := parseUUIDString(s.Handler.ID)
				if err != nil {
					return s.Handler.Type
				}
				return h.actorDisplayName(ctx, wsUUID, s.Handler.Type, id)
			case issueworkflow.HandlerProjectLead:
				return "the project lead"
			case issueworkflow.HandlerCreator:
				return "the issue creator"
			}
			return ""
		},
	})
	writeJSON(w, http.StatusOK, map[string]any{"brief": brief})
}

// WorkflowHandoffRun is an active run of the agent or squad a handoff takes
// the issue from.
type WorkflowHandoffRun struct {
	TaskID    string  `json:"task_id"`
	AgentID   string  `json:"agent_id"`
	Status    string  `json:"status"`
	StartedAt *string `json:"started_at"`
}

type WorkflowHandoffPreviewResponse struct {
	Handoff      bool   `json:"handoff"`
	WorkflowName string `json:"workflow_name,omitempty"`
	FromStatus   string `json:"from_status"`
	ToStatus     string `json:"to_status"`
	HandlerType  string `json:"handler_type,omitempty"`
	HandlerID    string `json:"handler_id,omitempty"`
	// Override is true when the move names its own assignee; the step's own
	// handler then rides in StepHandlerType and StepHandlerID.
	Override bool `json:"override,omitempty"`
	// KeptForStep is true when the override is the issue's sticky assignee for
	// this step.
	KeptForStep          bool                 `json:"kept_for_step,omitempty"`
	StepHandlerType      string               `json:"step_handler_type,omitempty"`
	StepHandlerID        string               `json:"step_handler_id,omitempty"`
	PreviousAssigneeType *string              `json:"previous_assignee_type"`
	PreviousAssigneeID   *string              `json:"previous_assignee_id"`
	PreviousRuns         []WorkflowHandoffRun `json:"previous_runs"`
	Brief                string               `json:"brief,omitempty"`
	// RunSuppressed is true when the move assigns the handler without starting
	// a run, as a coded move to blocked does when it routes to a decision or a
	// cancel. The handler then receives no brief.
	RunSuppressed bool `json:"run_suppressed,omitempty"`
}

// PreviewWorkflowHandoff says what moving an issue to a status would do under
// its project's workflow, for the confirmation shown before a handoff: who
// the issue would go to, which runs of its current agent are still active,
// and the brief the new handler would receive. With project_id it previews
// moving the issue into that project and entering the step it lands on
// (status then optional). It writes nothing.
func (h *Handler) PreviewWorkflowHandoff(w http.ResponseWriter, r *http.Request) {
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	status := r.URL.Query().Get("status")
	projectParam := r.URL.Query().Get("project_id")
	if status == "" && projectParam == "" {
		writeError(w, http.StatusBadRequest, "status is required")
		return
	}
	params := db.UpdateIssueParams{
		ProjectID:    issue.ProjectID,
		AssigneeType: issue.AssigneeType,
		AssigneeID:   issue.AssigneeID,
	}
	if status != "" {
		params.Status = pgtype.Text{String: status, Valid: true}
	}
	enterOnMove := false
	if projectParam != "" {
		projectID, ok := parseUUIDOrBadRequest(w, projectParam, "project_id")
		if !ok {
			return
		}
		if _, err := h.Queries.GetProjectInWorkspace(r.Context(), db.GetProjectInWorkspaceParams{ID: projectID, WorkspaceID: issue.WorkspaceID}); err != nil {
			writeError(w, http.StatusNotFound, "project not found")
			return
		}
		if !h.requireProjectVisible(w, r, uuidToString(issue.WorkspaceID), projectID, http.StatusNotFound, "project not found") {
			return
		}
		params.ProjectID = projectID
		enterOnMove = true
	}
	var override *HandoffAssigneeRequest
	if t, id := r.URL.Query().Get("handoff_assignee_type"), r.URL.Query().Get("handoff_assignee_id"); t != "" || id != "" {
		override = &HandoffAssigneeRequest{Type: t, ID: id}
	}
	// A coded move to blocked routes before the workflow reads it, as the write does.
	reenterStep := false
	runSuppressed := false
	if q := r.URL.Query(); q.Has("reason_code") || q.Has("blocked_on") {
		routed, ok := h.previewBlockedReason(w, r, issue, status)
		if !ok {
			return
		}
		if routed.status != status {
			status = routed.status
			params.Status = pgtype.Text{String: status, Valid: true}
		}
		if routed.assignee != nil {
			override = routed.assignee
		}
		reenterStep = routed.reenter
		runSuppressed = routed.suppressRun
	}
	handoffAssignee, ok := parseHandoffAssignee(w, override)
	if !ok {
		return
	}
	hand, err := h.applyIssueWorkflow(r.Context(), h.Queries, issue, &params, status != "", false, enterOnMove, workflowCaller{handoffAssignee: handoffAssignee, enterCurrent: reenterStep})
	if err != nil {
		if writeIssueWorkflowError(r.Context(), w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve project workflow")
		return
	}
	if hand != nil && hand.override {
		// A named assignee is shown only when the write would accept it.
		if code, msg := h.validateAssigneePair(r.Context(), r, uuidToString(issue.WorkspaceID), params.AssigneeType, params.AssigneeID); code != 0 {
			writeHandoffAssigneeRefusal(w, hand, code, msg)
			return
		}
	}
	if params.Status.Valid {
		status = params.Status.String
	} else {
		status = issue.Status
	}
	resp := WorkflowHandoffPreviewResponse{
		FromStatus:           issue.Status,
		ToStatus:             status,
		PreviousAssigneeType: textToPtr(issue.AssigneeType),
		PreviousAssigneeID:   uuidToPtr(issue.AssigneeID),
		PreviousRuns:         []WorkflowHandoffRun{},
	}
	if hand == nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.WorkflowName = hand.def.Name
	resp.Handoff = true
	resp.HandlerType = params.AssigneeType.String
	resp.HandlerID = uuidToString(params.AssigneeID)
	if hand.override {
		resp.Override = true
		resp.KeptForStep = hand.kept
		resp.StepHandlerType = hand.stepHandler.Type
		resp.StepHandlerID = uuidToString(hand.stepHandler.ID)
	}
	next := issue
	next.Status = status
	next.ProjectID = params.ProjectID
	next.AssigneeType = params.AssigneeType
	next.AssigneeID = params.AssigneeID
	if runSuppressed {
		resp.RunSuppressed = true
	} else {
		resp.Brief = h.workflowHandoffBrief(r.Context(), next, hand)
	}
	if issue.AssigneeType != params.AssigneeType || issue.AssigneeID != params.AssigneeID {
		for _, task := range h.assigneeActiveRuns(r.Context(), h.Queries, issue) {
			started := task.StartedAt
			if !started.Valid {
				started = task.CreatedAt
			}
			resp.PreviousRuns = append(resp.PreviousRuns, WorkflowHandoffRun{
				TaskID:    uuidToString(task.ID),
				AgentID:   uuidToString(task.AgentID),
				Status:    task.Status,
				StartedAt: timestampToPtr(started),
			})
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// writeBudgetRequiresDecision refuses a direct budget write from a credential
// that is not an interactive session and names the path that works.
func writeBudgetRequiresDecision(w http.ResponseWriter) {
	writeErrorCode(w, http.StatusForbidden, "budget_requires_decision",
		"changing a workflow's run budget needs the owner's approval: run `multica config propose workflow.budget <workflow-id> --max-runs N` and submit it with `multica decision request`, or use an interactive web or desktop session")
}

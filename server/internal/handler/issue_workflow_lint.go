package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowlint"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Workflow lint API (CHE-3658). One engine, workflowlint; these endpoints load
// the outside state it needs (agents, runtimes, catalog, usage) and run it.

// WorkflowLintResponse is the lint result for one workflow. The counts skip
// waived findings, which are returned but do not fail a run.
type WorkflowLintResponse struct {
	WorkflowID string                 `json:"workflow_id"`
	Workflow   string                 `json:"workflow"`
	Findings   []workflowlint.Finding `json:"findings"`
	Errors     int                    `json:"errors"`
	Warnings   int                    `json:"warnings"`
	Infos      int                    `json:"infos"`
}

func lintResponse(row db.IssueWorkflow, findings []workflowlint.Finding) WorkflowLintResponse {
	resp := WorkflowLintResponse{WorkflowID: uuidToString(row.ID), Workflow: row.Name, Findings: findings}
	if resp.Findings == nil {
		resp.Findings = []workflowlint.Finding{}
	}
	for _, f := range findings {
		if f.Waived {
			continue
		}
		switch f.Level {
		case workflowlint.LevelError:
			resp.Errors++
		case workflowlint.LevelWarning:
			resp.Warnings++
		case workflowlint.LevelInfo:
			resp.Infos++
		}
	}
	return resp
}

// workflowLintEnv loads what the agent, runtime, usage and instruction rules
// look at, once for every workflow in rows. A nil catalog is loaded from the
// pool; a save passes the catalog its own transaction already holds, because
// loading it again through the pool would wait on the transaction's
// uncommitted status seed and never return.
func (h *Handler) workflowLintEnv(ctx context.Context, wsUUID pgtype.UUID, rows []db.IssueWorkflow, userID, role string, catalog map[string]issueworkflow.CatalogEntry) (workflowlint.Env, map[string][]string, error) {
	env := workflowlint.Env{Live: true}
	if catalog == nil {
		var err error
		catalog, err = h.workflowStatusCatalog(ctx, h.Queries, wsUUID)
		if err != nil {
			return env, nil, err
		}
	}
	env.Statuses = make(map[string]string, len(catalog))
	for key, entry := range catalog {
		env.Statuses[key] = entry.Name
	}

	agents, err := h.Queries.ListAllAgents(ctx, wsUUID)
	if err != nil {
		return env, nil, err
	}
	runtimes, err := h.Queries.ListAgentRuntimes(ctx, wsUUID)
	if err != nil {
		return env, nil, err
	}
	runtimeByID := make(map[string]db.AgentRuntime, len(runtimes))
	for _, rt := range runtimes {
		runtimeByID[uuidToString(rt.ID)] = rt
	}
	targetsByAgent, ok := h.loadInvocationTargetsByAgent(ctx, agents)
	if !ok {
		return env, nil, errors.New("load agent invocation targets")
	}
	env.Agents = make(map[string]workflowlint.Agent, len(agents))
	for _, a := range agents {
		rt, hasRuntime := runtimeByID[uuidToString(a.RuntimeID)]
		if lintAgentHidden(a, targetsByAgent[uuidToString(a.ID)], rt, userID, role) {
			env.Agents[uuidToString(a.ID)] = workflowlint.Agent{Hidden: true}
			continue
		}
		la := workflowlint.Agent{
			Model:    a.Model.String,
			Archived: a.ArchivedAt.Valid,
			Paused:   a.SchedulingPausedAt.Valid,
		}
		if hasRuntime {
			la.Provider, la.RuntimeID, la.RuntimeOnline = rt.Provider, uuidToString(rt.ID), rt.Status == "online"
			la.RuntimeVersion = runtimeVersion(rt.Metadata)
			la.SandboxIsolated = runtimeSandboxIsolated(rt.Metadata)
		}
		env.Agents[uuidToString(a.ID)] = la
	}

	ws, err := h.Queries.GetWorkspace(ctx, wsUUID)
	if err != nil {
		return env, nil, err
	}
	var settings map[string]any
	_ = json.Unmarshal(ws.Settings, &settings)
	env.PRMergeStatus = prMergeStatusSetting(ws)
	env.AuthorRoutes = map[string]bool{}
	for typ := range capabilityrouting.FromSettings(settings) {
		env.AuthorRoutes[typ] = true
	}

	env.AuthorAgents = map[string][]string{}
	for typ, entry := range capabilityrouting.FromSettings(settings) {
		env.AuthorAgents[entry.Author] = append(env.AuthorAgents[entry.Author], typ)
	}
	for _, types := range env.AuthorAgents {
		slices.Sort(types)
	}
	env.RouterAgents = routerAgentRoles(routingAgentFromSettings(settings))
	if err := h.loadLintPresets(ctx, wsUUID, rows, &env); err != nil {
		return env, nil, err
	}

	defs := decodeRows(rows)
	env.Workflows = make(map[string]workflowlint.WorkflowRef, len(rows))
	for _, row := range rows {
		id := uuidToString(row.ID)
		var def *issueworkflow.Definition
		if d, ok := defs[id]; ok {
			def = &d
		}
		env.Workflows[id] = workflowlint.RefOf(def, env.Agents)
	}

	// Lint reads only how many projects use each workflow (Usage.Projects), never
	// their ids, so private projects count: a workflow used by a private project
	// must not look unused.
	byWorkflow, err := h.projectIDsByWorkflow(ctx, wsUUID, rows, func(db.Project) bool { return true })
	if err != nil {
		return env, nil, err
	}
	return env, byWorkflow, nil
}

// runtimeSandboxIsolated reads daemon_sandbox.isolated from the metadata a
// daemon reported; nil when the runtime reports none.
func runtimeSandboxIsolated(metadata []byte) *bool {
	var m struct {
		DaemonSandbox *struct {
			Isolated *bool `json:"isolated"`
		} `json:"daemon_sandbox"`
	}
	if json.Unmarshal(metadata, &m) != nil || m.DaemonSandbox == nil {
		return nil
	}
	return m.DaemonSandbox.Isolated
}

// runtimeVersion reads the agent CLI version a daemon reported in the
// runtime's metadata, for example "codex-cli 0.155.1".
func runtimeVersion(metadata []byte) string {
	var m struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(metadata, &m)
	return m.Version
}

// lintRows lints each row with env. A row that does not decode is reported as
// an error finding rather than failing the whole run.
func lintRows(rows []db.IssueWorkflow, defs map[string]issueworkflow.Definition, env workflowlint.Env, byWorkflow map[string][]string) []WorkflowLintResponse {
	referenced := map[string]bool{}
	for _, def := range defs {
		for _, s := range def.Steps {
			if s.SubWorkflow != nil {
				referenced[s.SubWorkflow.WorkflowID] = true
			}
		}
	}
	out := make([]WorkflowLintResponse, 0, len(rows))
	for _, row := range rows {
		id := uuidToString(row.ID)
		def, ok := defs[id]
		if !ok {
			out = append(out, lintResponse(row, []workflowlint.Finding{{
				Rule: "WF000", Level: workflowlint.LevelError, Workflow: row.Name,
				Message: "The stored steps do not decode.", Hint: "Rewrite the workflow steps.",
			}}))
			continue
		}
		env := env
		env.Usage = &workflowlint.Usage{Projects: len(byWorkflow[id]), ReferencedByWorkflow: referenced[id]}
		out = append(out, lintResponse(row, workflowlint.LintWith(def, env)))
	}
	return out
}

func decodeRows(rows []db.IssueWorkflow) map[string]issueworkflow.Definition {
	defs := make(map[string]issueworkflow.Definition, len(rows))
	for _, row := range rows {
		if def, err := issueworkflow.Decode(row); err == nil {
			defs[uuidToString(row.ID)] = def
		}
	}
	return defs
}

func (h *Handler) lintWorkflows(w http.ResponseWriter, r *http.Request, wsUUID pgtype.UUID, member db.Member, rows []db.IssueWorkflow, all []db.IssueWorkflow) ([]WorkflowLintResponse, bool) {
	// Usage and cross-references are judged against every workflow of the
	// workspace, whichever subset is linted.
	defs := decodeRows(all)
	env, byWorkflow, err := h.workflowLintEnv(r.Context(), wsUUID, all, requestUserID(r), member.Role, nil)
	if err != nil {
		slog.Warn("workflow lint env failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to lint workflows")
		return nil, false
	}
	return lintRows(rows, defs, env, byWorkflow), true
}

// LintIssueWorkflow lints one workflow. Any workspace member may read it.
func (h *Handler) LintIssueWorkflow(w http.ResponseWriter, r *http.Request) {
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
	row, err := h.Queries.GetIssueWorkflow(r.Context(), db.GetIssueWorkflowParams{ID: idUUID, WorkspaceID: wsUUID})
	if err != nil {
		writeError(w, http.StatusNotFound, "workflow not found")
		return
	}
	all, err := h.Queries.ListIssueWorkflows(r.Context(), wsUUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lint workflows")
		return
	}
	res, ok := h.lintWorkflows(w, r, wsUUID, member, []db.IssueWorkflow{row}, all)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, res[0])
}

// LintIssueWorkflows lints every workflow of the workspace.
func (h *Handler) LintIssueWorkflows(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	rows, err := h.Queries.ListIssueWorkflows(r.Context(), wsUUID)
	if err != nil {
		slog.Warn("LintIssueWorkflows list failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to lint workflows")
		return
	}
	res, ok := h.lintWorkflows(w, r, wsUUID, member, rows, rows)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": res, "total": len(res)})
}

// lintProposed lints a proposed workflow with the caller's live-runtime policy.
// Save callers pass live=false because a save does not judge current runtime
// availability; candidate previews pass live=true.
func (h *Handler) lintProposed(ctx context.Context, wsUUID pgtype.UUID, userID, role string, current db.IssueWorkflow, proposed issueworkflow.Definition, catalog map[string]issueworkflow.CatalogEntry, projects []db.Project, live bool) ([]workflowlint.Finding, error) {
	findings, _, err := h.lintProposedWithAgents(ctx, wsUUID, userID, role, current, proposed, catalog, projects, live)
	return findings, err
}

// lintProposedWithAgents is lintProposed that also returns the agent view the
// engine judged, so a caller can tell which handlers the reader may not see.
func (h *Handler) lintProposedWithAgents(ctx context.Context, wsUUID pgtype.UUID, userID, role string, current db.IssueWorkflow, proposed issueworkflow.Definition, catalog map[string]issueworkflow.CatalogEntry, projects []db.Project, live bool) ([]workflowlint.Finding, map[string]workflowlint.Agent, error) {
	all, err := h.Queries.ListIssueWorkflows(ctx, wsUUID)
	if err != nil {
		return nil, nil, err
	}
	env, byWorkflow, err := h.workflowLintEnv(ctx, wsUUID, all, userID, role, catalog)
	if err != nil {
		return nil, nil, err
	}
	env.Live = live
	id := uuidToString(current.ID)
	projectIDs := make([]string, len(projects))
	for i, p := range projects {
		projectIDs[i] = uuidToString(p.ID)
	}
	byWorkflow[id] = projectIDs
	defs := decodeRows(all)
	defs[id] = proposed
	row := current
	row.Name = proposed.Name
	return lintRows([]db.IssueWorkflow{row}, defs, env, byWorkflow)[0].Findings, env.Agents, nil
}

// agentDerivedRules are the rules that judge an agent or its runtime: a
// finding names a provider, version or state the reader of a stored workflow
// may not be allowed to see.
var agentDerivedRules = map[string]bool{"WF004": true, "WF005": true, "WF006": true, "WF012": true}

// storableFindings are the findings kept with a saved workflow and read back by
// every workspace member. They are judged for the saver's view, so the
// agent-derived ones stay out; the lint endpoint judges those per reader.
func storableFindings(findings []workflowlint.Finding) []workflowlint.Finding {
	out := make([]workflowlint.Finding, 0, len(findings))
	for _, f := range findings {
		if !agentDerivedRules[f.Rule] {
			out = append(out, f)
		}
	}
	return out
}

func unwaivedErrors(findings []workflowlint.Finding) []workflowlint.Finding {
	var out []workflowlint.Finding
	for _, f := range findings {
		if f.Level == workflowlint.LevelError && !f.Waived {
			out = append(out, f)
		}
	}
	return out
}

// writeLintRefusal answers a save that has unwaived lint errors and no
// lint_override: 422 with each error and its fix hint.
func writeLintRefusal(w http.ResponseWriter, errs []workflowlint.Finding) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error":    fmt.Sprintf("the workflow has %d lint error(s); fix them, or save again with lint_override and a reason", len(errs)),
		"code":     "workflow_lint_errors",
		"findings": errs,
	})
}

// lintAgentHidden says whether the caller may not see the agent or the runtime
// it is bound to. The lint engine then reports nothing about that agent, so a
// finding cannot disclose a private agent's provider, version or state. The
// rules match ListAgents and ListAgentRuntimes.
func lintAgentHidden(agent db.Agent, targets []db.AgentInvocationTarget, rt db.AgentRuntime, userID, role string) bool {
	if !memberAllowedToViewAgent(agent, targets, userID, role) {
		return true
	}
	if roleAllowed(role, "owner", "admin") || uuidToString(rt.OwnerID) == userID || rt.Visibility == "public" {
		return false
	}
	if rt.Visibility == "private" {
		for _, id := range rt.SharedWith {
			if uuidToString(id) == userID {
				return false
			}
		}
	}
	return true
}

// routerAgentRoles maps each Router agent of cfg (primary, fallback and every
// per-status override) to its role, for WF018. Routing off gives an empty map.
func routerAgentRoles(cfg RoutingAgentConfig) map[string]string {
	roles := map[string]string{}
	canon := func(raw string) string {
		if id, err := util.ParseUUID(raw); err == nil && id.Valid {
			return uuidToString(id)
		}
		return ""
	}
	if cfg.AgentID == "" {
		return roles
	}
	add := func(raw, role string) {
		if id := canon(raw); id != "" {
			if _, seen := roles[id]; !seen {
				roles[id] = role
			}
		}
	}
	keys := make([]string, 0, len(cfg.Overrides))
	for key := range cfg.Overrides {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		add(cfg.Overrides[key], "overrides."+key)
	}
	add(cfg.AgentID, "primary")
	add(cfg.FallbackAgentID, "fallback")
	return roles
}

// loadLintPresets fills Agent.Presets for the agents the workflows give a step
// preset to (WF017). Other agents keep nil and are not checked.
func (h *Handler) loadLintPresets(ctx context.Context, wsUUID pgtype.UUID, rows []db.IssueWorkflow, env *workflowlint.Env) error {
	want := map[string]bool{}
	for _, row := range rows {
		def, err := issueworkflow.Decode(row)
		if err != nil {
			continue
		}
		for _, s := range def.Steps {
			if s.Handler.Type == issueworkflow.HandlerAgent && s.Handler.ID != "" && s.Handler.Preset != "" {
				want[s.Handler.ID] = true
			}
		}
	}
	for id := range want {
		a, ok := env.Agents[id]
		if !ok || a.Hidden {
			continue
		}
		agentID, err := util.ParseUUID(id)
		if err != nil {
			continue
		}
		presets, err := h.Queries.ListAgentPresets(ctx, db.ListAgentPresetsParams{WorkspaceID: wsUUID, AgentID: agentID})
		if err != nil {
			return err
		}
		a.Presets = make([]string, 0, len(presets))
		for _, p := range presets {
			a.Presets = append(a.Presets, p.Name)
		}
		env.Agents[id] = a
	}
	return nil
}

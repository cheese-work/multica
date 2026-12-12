package handler

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/workflowlint"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ConfigDriftResponse is the workspace config drift report (CHE-12670).
type ConfigDriftResponse struct {
	Findings []workflowlint.Finding `json:"findings"`
	Warnings int                    `json:"warnings"`
}

// LintConfigDrift reports settings that disagree with each other or with the
// workflows: an author that is also a routing override target (WFD01), an
// active workflow that names a retired or unset agent (WFD02), and todo issues
// held in a paused project (WFD03). Read-only; any workspace member may read
// it, and it judges agents and projects for the caller's own view.
func (h *Handler) LintConfigDrift(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	fail := func(what string, err error) {
		slog.Warn("config drift "+what+" failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to lint config drift")
	}
	ctx := r.Context()
	rows, err := h.Queries.ListIssueWorkflows(ctx, wsUUID)
	if err != nil {
		fail("list workflows", err)
		return
	}
	env, byWorkflow, err := h.workflowLintEnv(ctx, wsUUID, rows, requestUserID(r), member.Role, nil)
	if err != nil {
		fail("env", err)
		return
	}
	ws, err := h.Queries.GetWorkspace(ctx, wsUUID)
	if err != nil {
		fail("workspace", err)
		return
	}
	var settings map[string]any
	_ = json.Unmarshal(ws.Settings, &settings)

	in := workflowlint.DriftInput{
		Authors:   map[string][]string{},
		Overrides: routingAgentFromSettings(settings).Overrides,
		Agents:    env.Agents,
	}
	for typ, entry := range capabilityrouting.FromSettings(settings) {
		in.Authors[entry.Author] = append(in.Authors[entry.Author], typ)
	}
	defs := decodeRows(rows)
	for _, row := range rows {
		id := uuidToString(row.ID)
		def, ok := defs[id]
		if !ok {
			continue
		}
		in.Workflows = append(in.Workflows, workflowlint.DriftWorkflow{
			ID: id, Name: row.Name, Active: row.IsDefault || len(byWorkflow[id]) > 0, Def: def,
		})
	}

	// Preset names, read only for agents an active step gives a preset to.
	in.Presets = map[string]map[string]bool{}
	for _, wf := range in.Workflows {
		if !wf.Active {
			continue
		}
		for _, step := range wf.Def.Steps {
			agentID, preset := step.Handler.ID, step.Handler.Preset
			if step.Handler.Type != issueworkflow.HandlerAgent || preset == "" || in.Presets[agentID] != nil {
				continue
			}
			aid, err := util.ParseUUID(agentID)
			if err != nil || !aid.Valid {
				continue
			}
			presets, err := h.Queries.ListAgentPresets(ctx, db.ListAgentPresetsParams{WorkspaceID: wsUUID, AgentID: aid})
			if err != nil {
				fail("list presets", err)
				return
			}
			names := map[string]bool{}
			for _, p := range presets {
				names[p.Name] = true
			}
			in.Presets[agentID] = names
		}
	}

	hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}
	paused, err := h.Queries.ListProjects(ctx, db.ListProjectsParams{WorkspaceID: wsUUID, Status: strToText("paused")})
	if err != nil {
		fail("list projects", err)
		return
	}
	for _, p := range paused {
		if !hidden.CanSeeProject(p.ID) {
			continue
		}
		n, err := h.Queries.CountIssues(ctx, db.CountIssuesParams{WorkspaceID: wsUUID, ProjectID: p.ID, Status: strToText("todo")})
		if err != nil {
			fail("count issues", err)
			return
		}
		in.PausedProjects = append(in.PausedProjects, workflowlint.DriftProject{ID: util.UUIDToString(p.ID), Name: p.Title, TodoIssues: int(n)})
	}
	sort.Slice(in.PausedProjects, func(i, j int) bool { return in.PausedProjects[i].ID < in.PausedProjects[j].ID })

	findings := workflowlint.LintDrift(in)
	if findings == nil {
		findings = []workflowlint.Finding{}
	}
	writeJSON(w, http.StatusOK, ConfigDriftResponse{Findings: findings, Warnings: len(findings)})
}

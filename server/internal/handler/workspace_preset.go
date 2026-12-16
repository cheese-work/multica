package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/agentpreset"
	"github.com/multica-ai/multica/server/internal/logger"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// workspacePresetTarget is one target as the API and the stored JSON show it.
// context_args null inherits the agent's; [] clears them. preferred_hosts is
// always an array.
type workspacePresetTarget struct {
	Provider       string   `json:"provider"`
	Model          string   `json:"model"`
	ThinkingLevel  string   `json:"thinking_level"`
	ServiceTier    string   `json:"service_tier"`
	ContextArgs    []string `json:"context_args"`
	PreferredHosts []string `json:"preferred_hosts"`
}

type workspacePresetResponse struct {
	Name               string                  `json:"name"`
	Label              string                  `json:"label"`
	Targets            []workspacePresetTarget `json:"targets"`
	RequiredTags       []string                `json:"required_tags"`
	IsDefault          bool                    `json:"is_default"`
	UserEdited         bool                    `json:"user_edited"`
	AgentOverrideCount int64                   `json:"agent_override_count"`
	CreatedAt          string                  `json:"created_at"`
	UpdatedAt          string                  `json:"updated_at"`
}

func targetsFromPreset(ts []agentpreset.Target) []workspacePresetTarget {
	out := make([]workspacePresetTarget, len(ts))
	for i, t := range ts {
		out[i] = workspacePresetTarget{
			Provider: t.Provider, Model: t.Model, ThinkingLevel: t.ThinkingLevel, ServiceTier: t.ServiceTier,
			ContextArgs: t.ContextArgs, PreferredHosts: t.PreferredHosts,
		}
		if out[i].PreferredHosts == nil {
			out[i].PreferredHosts = []string{}
		}
	}
	return out
}

func (t workspacePresetTarget) toTarget() agentpreset.Target {
	return agentpreset.Target{
		Provider: t.Provider, Model: t.Model, ThinkingLevel: t.ThinkingLevel, ServiceTier: t.ServiceTier,
		ContextArgs: t.ContextArgs, PreferredHosts: t.PreferredHosts,
	}
}

// workspacePresetFromRow decodes a stored row. An unreadable targets column
// yields no targets: the preset then never resolves and the claim falls back.
func workspacePresetFromRow(row db.WorkspacePreset) agentpreset.WorkspacePreset {
	p := agentpreset.WorkspacePreset{
		Name: row.Name, Label: row.Label, RequiredTags: row.RequiredTags,
		IsDefault: row.IsDefault, UserEdited: row.UserEdited,
	}
	var stored []workspacePresetTarget
	if err := json.Unmarshal(row.Targets, &stored); err != nil {
		slog.Warn("unreadable workspace preset targets", "preset", row.Name, "error", err)
		return p
	}
	for _, t := range stored {
		p.Targets = append(p.Targets, t.toTarget())
	}
	return p
}

func workspacePresetToResponse(row db.WorkspacePreset, overrides int64) workspacePresetResponse {
	p := workspacePresetFromRow(row)
	tags := p.RequiredTags
	if tags == nil {
		tags = []string{}
	}
	return workspacePresetResponse{
		Name: p.Name, Label: p.Label, Targets: targetsFromPreset(p.Targets), RequiredTags: tags,
		IsDefault: p.IsDefault, UserEdited: p.UserEdited, AgentOverrideCount: overrides,
		CreatedAt: timestampToString(row.CreatedAt), UpdatedAt: timestampToString(row.UpdatedAt),
	}
}

// workspacePresetAuditFields is what the audit row records: the scalars, and
// the target order as one string.
func workspacePresetAuditFields(row *db.WorkspacePreset) map[string]any {
	if row == nil {
		return nil
	}
	p := workspacePresetFromRow(*row)
	order := make([]string, len(p.Targets))
	for i, t := range p.Targets {
		order[i] = t.Provider + "/" + t.Model
	}
	return map[string]any{
		"name": p.Name, "label": p.Label, "is_default": p.IsDefault,
		"targets":       strings.Join(order, " > "),
		"required_tags": strings.Join(p.RequiredTags, ","),
	}
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// ListWorkspacePresets lists the workspace's presets with the number of agents
// that override each by name. Any member may read.
func (h *Handler) ListWorkspacePresets(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found"); !ok {
		return
	}
	ws := parseUUID(workspaceID)
	rows, err := h.Queries.ListWorkspacePresets(r.Context(), ws)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list presets")
		return
	}
	counts, err := h.Queries.CountAgentPresetOverrides(r.Context(), ws)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list presets")
		return
	}
	overrides := make(map[string]int64, len(counts))
	for _, c := range counts {
		overrides[c.Name] = c.Agents
	}
	out := make([]workspacePresetResponse, len(rows))
	for i, row := range rows {
		out[i] = workspacePresetToResponse(row, overrides[row.Name])
	}
	writeJSON(w, http.StatusOK, out)
}

type createWorkspacePresetRequest struct {
	Name         string                  `json:"name"`
	Label        string                  `json:"label"`
	Targets      []workspacePresetTarget `json:"targets"`
	RequiredTags []string                `json:"required_tags"`
	IsDefault    bool                    `json:"is_default"`
}

// CreateWorkspacePreset adds a workspace preset. Unknown fields are refused at
// every level, so identity and permission fields cannot ride along.
func (h *Handler) CreateWorkspacePreset(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
		return
	}
	var req createWorkspacePresetRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	p := agentpreset.WorkspacePreset{Name: req.Name, Label: req.Label, RequiredTags: req.RequiredTags, IsDefault: req.IsDefault}
	for _, t := range req.Targets {
		p.Targets = append(p.Targets, t.toTarget())
	}
	if err := agentpreset.ValidateWorkspacePreset(p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	targets, err := json.Marshal(targetsFromPreset(p.Targets))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create preset")
		return
	}
	ws := parseUUID(workspaceID)

	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create preset")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	if p.IsDefault {
		if err := qtx.ClearWorkspacePresetDefault(r.Context(), ws); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to create preset")
			return
		}
	}
	row, err := qtx.CreateWorkspacePreset(r.Context(), db.CreateWorkspacePresetParams{
		WorkspaceID: ws, Name: p.Name, Label: p.Label, Targets: targets, RequiredTags: nonNilTags(p.RequiredTags),
		IsDefault: p.IsDefault, UserEdited: true, CreatedBy: parseUUID(requestUserID(r)),
	})
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "a preset with that name already exists")
			return
		}
		slog.Warn("CreateWorkspacePreset failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to create preset")
		return
	}
	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "workspace.preset.create", WorkspaceID: ws, TargetID: ws, After: workspacePresetAuditFields(&row),
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.preset.create")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create preset")
		return
	}
	writeJSON(w, http.StatusCreated, workspacePresetToResponse(row, 0))
}

func nonNilTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

var patchableWorkspacePresetFields = []string{"label", "targets", "required_tags", "is_default"}

// UpdateWorkspacePreset is a PATCH: an omitted field is unchanged. Targets are
// replaced as a whole, which is how an admin reorders them. The name cannot be
// changed; delete and create instead.
func (h *Handler) UpdateWorkspacePreset(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
		return
	}
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || fields == nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	for k := range fields {
		if !slices.Contains(patchableWorkspacePresetFields, k) {
			writeError(w, http.StatusBadRequest, "unknown preset field: "+k)
			return
		}
	}
	ws := parseUUID(workspaceID)
	name := chi.URLParam(r, "name")

	// The row is read under FOR UPDATE inside the write transaction, so two
	// PATCHes to different fields queue up and each applies to the other's result.
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update preset")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	row, err := qtx.GetWorkspacePresetByNameForUpdate(r.Context(), db.GetWorkspacePresetByNameForUpdateParams{WorkspaceID: ws, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "preset not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load preset")
		return
	}

	p := workspacePresetFromRow(row)
	if raw, set := fields["label"]; set {
		if err := json.Unmarshal(raw, &p.Label); err != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			writeError(w, http.StatusBadRequest, "label must be a string")
			return
		}
	}
	if raw, set := fields["targets"]; set {
		var ts []workspacePresetTarget
		if err := decodeStrictJSON(raw, &ts); err != nil {
			writeError(w, http.StatusBadRequest, "targets must be an array of targets: "+err.Error())
			return
		}
		p.Targets = nil
		for _, t := range ts {
			p.Targets = append(p.Targets, t.toTarget())
		}
	}
	if raw, set := fields["required_tags"]; set {
		var tags []string
		if err := json.Unmarshal(raw, &tags); err != nil {
			writeError(w, http.StatusBadRequest, "required_tags must be an array of strings")
			return
		}
		p.RequiredTags = tags
	}
	if raw, set := fields["is_default"]; set {
		if err := json.Unmarshal(raw, &p.IsDefault); err != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			writeError(w, http.StatusBadRequest, "is_default must be true or false")
			return
		}
	}
	if err := agentpreset.ValidateWorkspacePreset(p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	targets, err := json.Marshal(targetsFromPreset(p.Targets))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update preset")
		return
	}

	if p.IsDefault && !row.IsDefault {
		if err := qtx.ClearWorkspacePresetDefault(r.Context(), ws); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update preset")
			return
		}
	}
	updated, err := qtx.UpdateWorkspacePreset(r.Context(), db.UpdateWorkspacePresetParams{
		WorkspaceID: ws, Name: name, Label: p.Label, Targets: targets, RequiredTags: nonNilTags(p.RequiredTags), IsDefault: p.IsDefault,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update preset")
		return
	}
	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "workspace.preset.update", WorkspaceID: ws, TargetID: ws,
		Before: workspacePresetAuditFields(&row), After: workspacePresetAuditFields(&updated),
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.preset.update")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update preset")
		return
	}
	counts, err := h.Queries.CountAgentPresetOverrides(r.Context(), ws)
	var overrides int64
	if err == nil {
		for _, c := range counts {
			if c.Name == name {
				overrides = c.Agents
			}
		}
	}
	writeJSON(w, http.StatusOK, workspacePresetToResponse(updated, overrides))
}

// DeleteWorkspacePreset removes a workspace preset. Queued runs that name it
// fall back at their claim, like any unknown preset.
func (h *Handler) DeleteWorkspacePreset(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	if _, ok := h.requireWorkspaceRole(w, r, workspaceID, "workspace not found", "owner", "admin"); !ok {
		return
	}
	ws := parseUUID(workspaceID)
	name := chi.URLParam(r, "name")
	tx, err := h.TxStarter.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete preset")
		return
	}
	defer tx.Rollback(r.Context())
	qtx := h.Queries.WithTx(tx)
	row, err := qtx.GetWorkspacePresetByName(r.Context(), db.GetWorkspacePresetByNameParams{WorkspaceID: ws, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "preset not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete preset")
		return
	}
	if _, err := qtx.DeleteWorkspacePreset(r.Context(), db.DeleteWorkspacePresetParams{WorkspaceID: ws, Name: name}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete preset")
		return
	}
	if err := h.writeAudit(r.Context(), qtx, r, auditInput{
		Kind: "workspace.preset.delete", WorkspaceID: ws, TargetID: ws, Before: workspacePresetAuditFields(&row),
	}); err != nil {
		writeAuditFailure(w, r, err, "workspace.preset.delete")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete preset")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

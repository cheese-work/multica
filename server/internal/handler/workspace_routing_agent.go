package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/bgagents"
	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Routing agent (CHE-3627): a workspace setting naming the agent that handles
// routing-only workflow steps, a fallback for when it is unusable, and
// per-status overrides. It lives in workspace.settings under one key; only the
// dedicated route changes it, and every change is audited. The stored shape and
// its readers live in the service package.
const (
	routingAgentKey      = service.RoutingAgentSettingsKey
	routingAgentActivity = "routing_agent_changed"
)

var defaultRoutingStatuses = service.DefaultRoutingStatuses

type RoutingAgentConfig = service.RoutingAgentConfig

func routingAgentFromSettings(settings map[string]any) RoutingAgentConfig {
	return service.RoutingAgentFromSettings(settings)
}

func loadRoutingAgent(ctx context.Context, q *db.Queries, ws pgtype.UUID) (RoutingAgentConfig, error) {
	row, err := q.GetWorkspace(ctx, ws)
	if err != nil {
		return RoutingAgentConfig{}, err
	}
	var settings map[string]any
	_ = json.Unmarshal(row.Settings, &settings)
	return routingAgentFromSettings(settings), nil
}

// routingAgentFor returns the agent that should handle a step entering status,
// or an invalid id when the step keeps its own handler. The configured agent
// is skipped when archived or unreachable, then the fallback is tried. A read error routes
// nothing: the step's own handler is always a safe owner.
func routingAgentFor(ctx context.Context, q *db.Queries, ws, issueWorkflowID pgtype.UUID, project db.Project, status string) pgtype.UUID {
	cfg, err := loadRoutingAgent(ctx, q, ws)
	if err != nil || cfg.AgentID == "" {
		return pgtype.UUID{}
	}
	primary := cfg.AgentFor(service.WorkflowScope(ctx, q, issueWorkflowID, project), status)
	if primary == "" {
		return pgtype.UUID{}
	}
	for _, candidate := range []string{primary, cfg.FallbackAgentID} {
		id, err := util.ParseUUID(candidate)
		if err != nil {
			continue
		}
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: ws})
		// An unreachable agent is skipped like an archived one: next slot (CHE-4117).
		if err == nil && !agent.ArchivedAt.Valid && service.BackgroundAgentReachable(ctx, q, bgagents.Routing, ws, candidate) {
			return id
		}
	}
	return pgtype.UUID{}
}

// reconcileRoutingAgent makes a generic settings save keep the stored value.
func reconcileRoutingAgent(stored, incoming map[string]any) {
	delete(incoming, routingAgentKey)
	if v, ok := stored[routingAgentKey]; ok {
		incoming[routingAgentKey] = v
	}
}

func (h *Handler) GetRoutingAgent(w http.ResponseWriter, r *http.Request) {
	member, ok := h.requireWorkspaceMember(w, r, workspaceIDFromURL(r, "id"), "workspace not found")
	if !ok {
		return
	}
	cfg, err := loadRoutingAgent(r.Context(), h.Queries, member.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load routing agent")
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

// UpdateRoutingAgent replaces the setting. Human owner/admin only: a task
// token or cloud PAT gets 403 even when its owner holds the role.
func (h *Handler) UpdateRoutingAgent(w http.ResponseWriter, r *http.Request) {
	id := workspaceIDFromURL(r, "id")
	actorType, _ := h.resolveActor(r, requestUserID(r), id)
	if isGovernedFieldMachineActor(r, actorType) {
		writeError(w, http.StatusForbidden, "this endpoint is only available to human actors")
		return
	}
	member, ok := h.requireWorkspaceRole(w, r, id, "workspace not found", "owner", "admin")
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var next RoutingAgentConfig
	if err := dec.Decode(&next); err != nil {
		writeError(w, http.StatusBadRequest, "invalid routing agent body: "+err.Error())
		return
	}
	if msg := h.validateRoutingAgent(r.Context(), member.WorkspaceID, &next); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if err := h.saveRoutingAgent(r, member, next); err != nil {
		if failedAudit(w, r, err, "workspace.routing_agent.update") {
			return
		}
		slog.Warn("update routing agent failed", append(logger.RequestAttrs(r), "error", err, "workspace_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to update routing agent")
		return
	}
	slog.Info("routing agent updated", append(logger.RequestAttrs(r), "workspace_id", id, "actor_id", requestUserID(r))...)
	if ws, err := h.Queries.GetWorkspace(r.Context(), member.WorkspaceID); err == nil {
		h.publish(protocol.EventWorkspaceUpdated, id, "member", requestUserID(r), map[string]any{"workspace": h.workspaceToResponse(ws)})
	}
	writeJSON(w, http.StatusOK, next)
}

// validateRoutingAgent canonicalizes next in place and returns the first
// problem, or "".
func (h *Handler) validateRoutingAgent(ctx context.Context, ws pgtype.UUID, next *RoutingAgentConfig) string {
	return validateRoutingAgentQ(ctx, h.Queries, ws, next)
}

// validateRoutingAgentQ is validateRoutingAgent over any query handle, so the
// approval transaction can run the same rules.
func validateRoutingAgentQ(ctx context.Context, q *db.Queries, ws pgtype.UUID, next *RoutingAgentConfig) string {
	canon := func(field, raw string) (string, string) {
		id, err := util.ParseUUID(raw)
		if err != nil {
			return "", field + " must be an agent id"
		}
		if _, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: id, WorkspaceID: ws}); err != nil {
			return "", field + " not in this workspace: " + raw
		}
		return uuidToString(id), ""
	}
	var msg string
	if next.AgentID != "" {
		if next.AgentID, msg = canon("agent_id", next.AgentID); msg != "" {
			return msg
		}
	}
	if next.FallbackAgentID != "" {
		if next.AgentID == "" {
			return "fallback_agent_id needs agent_id"
		}
		if next.FallbackAgentID, msg = canon("fallback_agent_id", next.FallbackAgentID); msg != "" {
			return msg
		}
		if next.FallbackAgentID == next.AgentID {
			return "fallback_agent_id must differ from agent_id"
		}
	}
	statuses := make([]string, 0, len(next.Statuses))
	for _, s := range next.Statuses {
		s = strings.TrimSpace(s)
		if s == "" {
			return "statuses must be status keys"
		}
		if !slices.Contains(statuses, s) {
			statuses = append(statuses, s)
		}
	}
	next.Statuses = statuses
	if len(next.Statuses) == 0 {
		next.Statuses = slices.Clone(defaultRoutingStatuses)
	}
	overrides := make(map[string]string, len(next.Overrides))
	for key, raw := range next.Overrides {
		if msg := checkOverrideKey(ctx, q, ws, key); msg != "" {
			return msg
		}
		if overrides[key], msg = canon("overrides."+key, raw); msg != "" {
			return msg
		}
	}
	next.Overrides = overrides
	return ""
}

// checkOverrideKey accepts "<status>" or "<workflow id>:<status>" for a
// workflow of this workspace.
func checkOverrideKey(ctx context.Context, q *db.Queries, ws pgtype.UUID, key string) string {
	const bad = "overrides must be keyed by <status> or <workflow id>:<status>"
	scope, status, scoped := strings.Cut(key, ":")
	if !scoped {
		status = key
	}
	if strings.TrimSpace(status) == "" || status != strings.TrimSpace(status) {
		return bad
	}
	if !scoped {
		return ""
	}
	id, err := util.ParseUUID(scope)
	if err != nil {
		return bad
	}
	if _, err := q.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{ID: id, WorkspaceID: ws}); err != nil {
		return "overrides." + key + ": workflow not in this workspace"
	}
	return ""
}

// saveRoutingAgent writes the key and its audit record in one transaction
// under the workspace row lock, so a change without a record does not happen.
func (h *Handler) saveRoutingAgent(r *http.Request, member db.Member, next RoutingAgentConfig) error {
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	storedJSON, err := q.LockWorkspaceSettings(ctx, member.WorkspaceID)
	if err != nil {
		return err
	}
	var stored map[string]any
	_ = json.Unmarshal(storedJSON, &stored) // stored settings that are not an object start over as one
	if stored == nil {
		stored = map[string]any{}
	}
	prev := routingAgentFromSettings(stored)
	if err := setRoutingJob(stored, next); err != nil {
		return err
	}
	settings, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if _, err := q.UpdateWorkspace(ctx, db.UpdateWorkspaceParams{ID: member.WorkspaceID, Settings: settings}); err != nil {
		return err
	}
	details, err := json.Marshal(map[string]any{"from": prev, "to": next})
	if err != nil {
		return err
	}
	if _, err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID: dbid.NewV7(), WorkspaceID: member.WorkspaceID, ActorType: strToText("member"), ActorID: member.UserID,
		Action: routingAgentActivity, Details: details,
	}); err != nil {
		return err
	}
	if err := h.writeAudit(ctx, q, r, auditInput{
		Kind:        "workspace.routing_agent.update",
		WorkspaceID: member.WorkspaceID,
		TargetID:    member.WorkspaceID,
		Before:      routingAgentAuditFields(prev),
		After:       routingAgentAuditFields(next),
	}); err != nil {
		return auditWriteError{err}
	}
	return tx.Commit(ctx)
}

// routingJob is cfg as the background_agents.routing job: empty fields are
// dropped, and nil means routing is off (no agent), so the job is removed.
func routingJob(cfg RoutingAgentConfig) (map[string]any, error) {
	if cfg.AgentID == "" {
		return nil, nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var job map[string]any
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	if cfg.FallbackAgentID == "" {
		delete(job, "fallback_agent_id")
	}
	if len(cfg.Overrides) == 0 {
		delete(job, "overrides")
	}
	return job, nil
}

// setRoutingJob stores cfg as background_agents.routing in settings, keeping
// the other jobs, and drops background_agents when nothing is left.
func setRoutingJob(settings map[string]any, cfg RoutingAgentConfig) error {
	job, err := routingJob(cfg)
	if err != nil {
		return err
	}
	jobs := bgValue(settings[backgroundAgentsKey])
	if jobs == nil {
		jobs = map[string]any{}
	}
	if job == nil {
		delete(jobs, service.RoutingJobKey)
	} else {
		jobs[service.RoutingJobKey] = job
	}
	if len(jobs) == 0 {
		delete(settings, backgroundAgentsKey)
	} else {
		settings[backgroundAgentsKey] = jobs
	}
	return nil
}

// MigrateRoutingAgentSetting copies settings.routing_agent into
// background_agents.routing and clears the old key once a read-back shows the
// same chain (CHE-4116). It is safe to run on every start: a workspace without
// the old key is untouched, and a value already at the new key wins over the
// old one. It returns how many workspaces it changed.
func (h *Handler) MigrateRoutingAgentSetting(ctx context.Context) (int, error) {
	ids, err := h.Queries.ListWorkspaceIDsWithLegacyRoutingAgent(ctx)
	if err != nil {
		return 0, err
	}
	migrated := 0
	for _, id := range ids {
		done, err := h.migrateRoutingAgentOf(ctx, id)
		if err != nil {
			return migrated, fmt.Errorf("workspace %s: %w", uuidToString(id), err)
		}
		if done {
			migrated++
		}
	}
	return migrated, nil
}

func (h *Handler) migrateRoutingAgentOf(ctx context.Context, ws pgtype.UUID) (bool, error) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	storedJSON, err := q.LockWorkspaceSettings(ctx, ws)
	if err != nil {
		return false, err
	}
	var stored map[string]any
	_ = json.Unmarshal(storedJSON, &stored)
	legacy, ok := stored[routingAgentKey]
	if !ok {
		return false, nil // another start already moved it
	}
	if bgValue(stored[backgroundAgentsKey])[service.RoutingJobKey] == nil {
		if err := setRoutingJob(stored, routingAgentFromSettings(map[string]any{backgroundAgentsKey: map[string]any{service.RoutingJobKey: legacy}})); err != nil {
			return false, err
		}
		if err := writeSettings(ctx, q, ws, stored); err != nil {
			return false, err
		}
		// Clear the old key only once the new key reads back as the old value.
		row, err := q.GetWorkspace(ctx, ws)
		if err != nil {
			return false, err
		}
		var back map[string]any
		_ = json.Unmarshal(row.Settings, &back)
		// Compare the stored form of both sides: routing off stores no job, so a
		// routing-off value with custom statuses reads back as the defaults.
		want, got := routingAgentFromSettings(map[string]any{backgroundAgentsKey: map[string]any{service.RoutingJobKey: legacy}}), routingAgentFromSettings(back)
		wantJob, _ := routingJob(want)
		gotJob, _ := routingJob(got)
		if !reflect.DeepEqual(wantJob, gotJob) {
			return false, errors.New("read-back differs from the old value; old key kept")
		}
	}
	delete(stored, routingAgentKey)
	if err := writeSettings(ctx, q, ws, stored); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func writeSettings(ctx context.Context, q *db.Queries, ws pgtype.UUID, settings map[string]any) error {
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = q.UpdateWorkspace(ctx, db.UpdateWorkspaceParams{ID: ws, Settings: raw})
	return err
}

func rawToAny(raw json.RawMessage) any {
	var v any
	_ = json.Unmarshal(raw, &v)
	return v
}

// routingJobRaw is the stored background_agents.routing bytes, or nil.
func routingJobRaw(stored map[string]json.RawMessage) json.RawMessage {
	var jobs map[string]json.RawMessage
	_ = json.Unmarshal(stored[backgroundAgentsKey], &jobs)
	return jobs[service.RoutingJobKey]
}

// setRoutingJobRaw is setRoutingJob over raw stored keys: the other jobs keep
// their exact bytes.
func setRoutingJobRaw(stored map[string]json.RawMessage, cfg RoutingAgentConfig) error {
	job, err := routingJob(cfg)
	if err != nil {
		return err
	}
	jobs := map[string]json.RawMessage{}
	_ = json.Unmarshal(stored[backgroundAgentsKey], &jobs) // not an object: start over as one
	delete(jobs, service.RoutingJobKey)
	if job != nil {
		if jobs[service.RoutingJobKey], err = json.Marshal(job); err != nil {
			return err
		}
	}
	if len(jobs) == 0 {
		delete(stored, backgroundAgentsKey)
		return nil
	}
	stored[backgroundAgentsKey], err = json.Marshal(jobs)
	return err
}

// routerAgentSet returns a predicate for the Routers that apply to the workflow
// with this scope (see routerScope): the primary, the fallback, every
// status-wide override and the overrides of that workflow's own steps
// (CHE-12075). An override scoped to another workflow (<workflow_id>:<status>)
// makes its agent a Router there only, so it never disqualifies that agent as
// an author elsewhere (CHE-12570). Nothing is a Router when routing is off or
// unreadable.
func routerAgentSet(ctx context.Context, q *db.Queries, ws pgtype.UUID, scope string) func(pgtype.UUID) bool {
	cfg, err := loadRoutingAgent(ctx, q, ws)
	if err != nil || cfg.AgentID == "" {
		return func(pgtype.UUID) bool { return false }
	}
	ids := routerAgentIDs(cfg, scope)
	return func(id pgtype.UUID) bool { return ids[id] }
}

// routerAgentIDs is the Router set of cfg for the workflow with this scope; ""
// is an issue with no workflow, which only status-wide overrides reach.
func routerAgentIDs(cfg RoutingAgentConfig, scope string) map[pgtype.UUID]bool {
	ids := map[pgtype.UUID]bool{}
	add := func(raw string) {
		if id, err := util.ParseUUID(raw); err == nil && id.Valid {
			ids[id] = true
		}
	}
	add(cfg.AgentID)
	add(cfg.FallbackAgentID)
	for key, raw := range cfg.Overrides {
		if workflow, _, scoped := strings.Cut(key, ":"); scoped && (scope == "" || workflow != scope) {
			continue
		}
		add(raw)
	}
	return ids
}

// routerScope is the override-key scope of the workflow an issue follows: its
// own workflow, else its project's ("" when it has none).
func routerScope(ctx context.Context, q *db.Queries, ws, workflowID, projectID pgtype.UUID) string {
	var project db.Project
	if !workflowID.Valid && projectID.Valid {
		if p, err := q.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: projectID, WorkspaceID: ws}); err == nil {
			project = p
		}
	}
	return service.WorkflowScope(ctx, q, workflowID, project)
}

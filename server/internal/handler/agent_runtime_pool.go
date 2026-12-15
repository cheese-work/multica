package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Runtime pool of a role agent (CHE-12242, plan CHE-12193 section 3, step 3).
// This file holds the schema-level API only: read and write the pool, its
// mode flag and the runtime tags. Nothing in claim or enqueue reads the pool
// yet; agent.runtime_id stays the primary runtime.

const (
	// maxAgentPoolRuntimes bounds one agent's pool; the claim path wakes every
	// member, so the size is bounded on purpose.
	maxAgentPoolRuntimes = 64
	maxRuntimeTags       = 16
	maxRuntimeTagLen     = 32
)

// runtimeTagPattern is the shape of one normalised tag: lower-case, starts
// with a letter or digit, then letters, digits, dot, colon, dash or underscore.
var runtimeTagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]*$`)

func init() {
	auditKinds["agent.runtime_pool.set"] = auditKindSpec{TargetType: "agent", Allow: []string{"pool_mode", "runtime_ids"}}
	auditKinds["runtime.tags.update"] = auditKindSpec{TargetType: "runtime", Allow: []string{"tags"}}
}

type AgentRuntimePoolMember struct {
	RuntimeID string `json:"runtime_id"`
	Rank      int32  `json:"rank"`
	// RemovedAt is set on a tombstone: the runtime was in the pool and an admin
	// took it out. Active members come first, ordered by rank.
	RemovedAt *string `json:"removed_at"`
}

type AgentRuntimePoolResponse struct {
	AgentID  string                   `json:"agent_id"`
	PoolMode bool                     `json:"pool_mode"`
	Members  []AgentRuntimePoolMember `json:"members"`
}

func poolResponse(agent db.Agent, rows []db.AgentRuntimePool) AgentRuntimePoolResponse {
	resp := AgentRuntimePoolResponse{
		AgentID:  uuidToString(agent.ID),
		PoolMode: agent.PoolMode,
		Members:  make([]AgentRuntimePoolMember, 0, len(rows)),
	}
	for _, row := range rows {
		resp.Members = append(resp.Members, AgentRuntimePoolMember{
			RuntimeID: uuidToString(row.RuntimeID),
			Rank:      row.Rank,
			RemovedAt: timestampToPtr(row.RemovedAt),
		})
	}
	return resp
}

// GetAgentRuntimePool returns the pool of one agent: mode flag, active members
// by rank, then tombstones.
func (h *Handler) GetAgentRuntimePool(w http.ResponseWriter, r *http.Request) {
	agent, ok := h.loadAgentForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	rows, err := h.Queries.ListAgentRuntimePool(r.Context(), agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the runtime pool")
		return
	}
	writeJSON(w, http.StatusOK, poolResponse(agent, rows))
}

type setAgentRuntimePoolRequest struct {
	// PoolMode turns pool behaviour on or off. Absent leaves it unchanged.
	PoolMode *bool `json:"pool_mode"`
	// RuntimeIDs replaces the active pool, in rank order. Absent leaves the
	// members unchanged; an empty list removes every member.
	RuntimeIDs *[]string `json:"runtime_ids"`
}

// poolRefusal is a refused pool write: the HTTP status and a stable code.
type poolRefusal struct {
	status  int
	code    string
	message string
}

// SetAgentRuntimePool writes the pool mode flag and, when runtime_ids is
// present, replaces the active members. The write is atomic: a refusal changes
// nothing. A runtime that leaves the pool keeps its row with removed_at set.
func (h *Handler) SetAgentRuntimePool(w http.ResponseWriter, r *http.Request) {
	existing, ok := h.loadAgentForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	if !h.canManageAgent(w, r, existing) {
		return
	}
	if existing.ArchivedAt.Valid {
		writeErrorCode(w, http.StatusConflict, "agent_archived", "an archived agent has no runtime pool to edit")
		return
	}
	var req setAgentRuntimePoolRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.PoolMode == nil && req.RuntimeIDs == nil {
		writeError(w, http.StatusBadRequest, "pool_mode or runtime_ids is required")
		return
	}
	member, ok := h.workspaceMember(w, r, uuidToString(existing.WorkspaceID))
	if !ok {
		return
	}

	var requested []pgtype.UUID
	if req.RuntimeIDs != nil {
		if len(*req.RuntimeIDs) > maxAgentPoolRuntimes {
			writeErrorCode(w, http.StatusBadRequest, "pool_runtime_limit", "a pool holds at most 64 runtimes")
			return
		}
		seen := map[pgtype.UUID]bool{}
		for _, raw := range *req.RuntimeIDs {
			id, err := parseUUIDStrict(raw)
			if err != nil {
				writeErrorCode(w, http.StatusBadRequest, "pool_runtime_not_found", "runtime_ids holds an id that is not a runtime of this workspace")
				return
			}
			if seen[id] {
				writeErrorCode(w, http.StatusBadRequest, "pool_runtime_duplicate", "a runtime may appear in the pool once")
				return
			}
			seen[id] = true
			requested = append(requested, id)
		}
	}

	// The primary runtime, the owner and the active pool are read before the
	// agent row is locked, and the runtime locks are taken from that read. If
	// any of them moved by the time the agent lock is held, the attempt rolls
	// back and starts over from the locked row, so the validator always sees
	// the primary and the pool that the lock covers.
	for attempt := 0; attempt < maxPoolWriteAttempts; attempt++ {
		next, done := h.setAgentRuntimePoolAttempt(w, r, existing, req, requested, member)
		if done {
			return
		}
		existing = *next
	}
	writeErrorCode(w, http.StatusConflict, "pool_conflict", "the agent changed while the pool was being written; retry")
}

// poolWriteBeforeAgentLockHook is a test seam: it runs after the runtime locks
// and before the agent lock, the window in which a concurrent agent update can
// move the primary runtime. It is nil in production.
var poolWriteBeforeAgentLockHook func()

// maxPoolWriteAttempts bounds the lock-and-reread loop of SetAgentRuntimePool.
const maxPoolWriteAttempts = 3

// setAgentRuntimePoolAttempt runs one transaction of SetAgentRuntimePool. It
// reports done when a response was written. Otherwise it returns the agent as
// locked, which the next attempt starts from.
func (h *Handler) setAgentRuntimePoolAttempt(w http.ResponseWriter, r *http.Request, existing db.Agent, req setAgentRuntimePoolRequest, requested []pgtype.UUID, member db.Member) (next *db.Agent, done bool) {
	done = true
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start the pool update")
		return
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)

	// Lock order: runtimes (by id), then the agent row, as UpdateAgent does.
	currentRows, err := q.ListAgentRuntimePool(ctx, existing.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the runtime pool")
		return
	}
	active := map[pgtype.UUID]bool{}
	var currentActive []pgtype.UUID
	for _, row := range currentRows {
		if !row.RemovedAt.Valid {
			active[row.RuntimeID] = true
			currentActive = append(currentActive, row.RuntimeID)
		}
	}
	effective := currentActive
	if req.RuntimeIDs != nil {
		effective = requested
	}
	lockIDs := append([]pgtype.UUID(nil), effective...)
	if existing.RuntimeID.Valid {
		lockIDs = append(lockIDs, existing.RuntimeID)
	}
	sort.Slice(lockIDs, func(i, j int) bool { return bytes.Compare(lockIDs[i].Bytes[:], lockIDs[j].Bytes[:]) < 0 })
	locked := map[pgtype.UUID]db.AgentRuntime{}
	for _, id := range lockIDs {
		if _, done := locked[id]; done {
			continue
		}
		rt, err := q.LockAgentRuntimeForAccessChange(ctx, id)
		if err != nil || rt.WorkspaceID != existing.WorkspaceID {
			if err == nil || errors.Is(err, pgx.ErrNoRows) {
				if id == existing.RuntimeID && !poolContainsRuntime(effective, id) {
					continue // an unreachable primary is not the caller's input
				}
				writeErrorCode(w, http.StatusBadRequest, "pool_runtime_not_found", "runtime_ids holds an id that is not a runtime of this workspace")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to lock a runtime")
			return
		}
		locked[id] = rt
	}
	// Access is decided for runtimes the pool gains; members it already has
	// stay editable by an admin who cannot use them.
	for _, id := range requested {
		if active[id] {
			continue
		}
		rt := locked[id]
		if !h.canUseRuntimeForAgent(r, member, rt) ||
			(rt.Visibility == "private" && !service.RuntimeAllowsUser(rt, existing.OwnerID)) {
			writeErrorCode(w, http.StatusForbidden, "pool_runtime_access", "you and the agent owner both need access to every runtime in the pool")
			return
		}
	}

	if poolWriteBeforeAgentLockHook != nil {
		poolWriteBeforeAgentLockHook()
	}
	agent, err := q.GetAgentForUpdate(ctx, existing.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock the agent")
		return
	}
	if agent.ArchivedAt.Valid {
		writeErrorCode(w, http.StatusConflict, "agent_archived", "an archived agent has no runtime pool to edit")
		return
	}
	lockedRows, err := q.ListAgentRuntimePool(ctx, agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the runtime pool")
		return
	}
	if agent.RuntimeID != existing.RuntimeID || agent.OwnerID != existing.OwnerID || !samePoolMembers(lockedRows, currentActive) {
		return &agent, false
	}
	var poolRuntimes []db.AgentRuntime
	for _, id := range effective {
		poolRuntimes = append(poolRuntimes, locked[id])
	}
	if primary, ok := locked[agent.RuntimeID]; ok && agent.RuntimeID.Valid {
		poolRuntimes = append(poolRuntimes, primary)
	}
	workspace, err := q.GetWorkspace(ctx, agent.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the workspace")
		return
	}
	values := service.ReviewValuesFromSettings(workspace.Settings)
	if refusal := validatePoolWrite(agent, poolRuntimes, values); refusal != nil {
		writeErrorCode(w, refusal.status, refusal.code, refusal.message)
		return
	}

	before := poolAuditFields(agent, currentActive)
	if req.RuntimeIDs != nil {
		for rank, id := range requested {
			if err := q.UpsertAgentRuntimePoolMember(ctx, db.UpsertAgentRuntimePoolMemberParams{
				AgentID: agent.ID, RuntimeID: id, Rank: int32(rank),
			}); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to write the runtime pool")
				return
			}
		}
		if err := q.TombstoneAgentRuntimePoolMembersNotIn(ctx, db.TombstoneAgentRuntimePoolMembersNotInParams{
			AgentID: agent.ID, KeptRuntimeIds: requested,
		}); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to write the runtime pool")
			return
		}
	}
	if req.PoolMode != nil && *req.PoolMode != agent.PoolMode {
		agent, err = q.SetAgentPoolMode(ctx, db.SetAgentPoolModeParams{ID: agent.ID, PoolMode: *req.PoolMode})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to write the pool mode")
			return
		}
	}
	after := poolAuditFields(agent, effective)
	if err := h.writeAudit(ctx, q, r, auditInput{
		Kind: "agent.runtime_pool.set", WorkspaceID: agent.WorkspaceID, TargetID: agent.ID, Before: before, After: after,
	}); err != nil {
		writeAuditFailure(w, r, err, "agent.runtime_pool.set")
		return
	}
	rows, err := q.ListAgentRuntimePool(ctx, agent.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read the runtime pool")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit the pool update")
		return
	}
	writeJSON(w, http.StatusOK, poolResponse(agent, rows))
	return nil, true
}

// samePoolMembers reports whether the active members of rows are exactly ids,
// in any order.
func samePoolMembers(rows []db.AgentRuntimePool, ids []pgtype.UUID) bool {
	active := map[pgtype.UUID]bool{}
	for _, row := range rows {
		if !row.RemovedAt.Valid {
			active[row.RuntimeID] = true
		}
	}
	if len(active) != len(ids) {
		return false
	}
	for _, id := range ids {
		if !active[id] {
			return false
		}
	}
	return true
}

func poolContainsRuntime(list []pgtype.UUID, id pgtype.UUID) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

func poolAuditFields(agent db.Agent, runtimeIDs []pgtype.UUID) map[string]any {
	ids := make([]string, 0, len(runtimeIDs))
	for _, id := range runtimeIDs {
		ids = append(ids, uuidToString(id))
	}
	return map[string]any{"pool_mode": agent.PoolMode, "runtime_ids": strings.Join(ids, ",")}
}

// validatePoolWrite is the write validator of the pool (plan section 12, step
// 3). runtimes is the pool the agent would have plus its primary runtime. The
// refusals: a pool across providers needs an agent whose configuration holds
// nothing provider-specific, and until step 15 moves the independence
// consumers the pool may produce only one independence value. An agent with
// one provider and one value is never refused here.
func validatePoolWrite(agent db.Agent, runtimes []db.AgentRuntime, values service.ReviewValues) *poolRefusal {
	providers := map[string]bool{}
	valueSet := map[string]bool{}
	for _, rt := range runtimes {
		providers[rt.Provider] = true
		valueSet[values.AgentValue(rt.Provider, agent.Model.String)] = true
	}
	if len(providers) > 1 && !agentConfigIsProviderNeutral(agent) {
		return &poolRefusal{http.StatusUnprocessableEntity, "pool_config_not_neutral",
			"a pool across providers needs an agent without a model, thinking level, service tier, custom arguments, environment, MCP or runtime configuration"}
	}
	if len(valueSet) > 1 {
		return &poolRefusal{http.StatusUnprocessableEntity, "pool_multi_value",
			"the pool would run under more than one " + values.Attribute() + " value; one value per agent until multi-value pools are supported"}
	}
	return nil
}

// agentConfigIsProviderNeutral reports whether nothing in the agent's own
// configuration is tied to one provider. It is conservative: any value in a
// field a provider reads counts, and a sealed field counts as set.
func agentConfigIsProviderNeutral(a db.Agent) bool {
	if strings.TrimSpace(a.Model.String) != "" || strings.TrimSpace(a.ThinkingLevel.String) != "" || strings.TrimSpace(a.ServiceTier.String) != "" {
		return false
	}
	if len(a.CustomEnvSealed) > 0 || len(a.CustomArgsSealed) > 0 || len(a.McpConfigSealed) > 0 {
		return false
	}
	return jsonIsEmpty(a.RuntimeConfig) && jsonIsEmpty(a.CustomEnv) && jsonIsEmpty(a.CustomArgs) && jsonIsEmpty(a.McpConfig)
}

func jsonIsEmpty(raw []byte) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "{}", "[]":
		return true
	}
	return false
}

type setRuntimeTagsRequest struct {
	Tags []string `json:"tags"`
}

// normalizeRuntimeTags trims, lower-cases, de-duplicates and sorts the tags.
// ok is false when a tag is empty, too long or holds a character outside the
// pattern, or when there are too many.
func normalizeRuntimeTags(in []string) ([]string, bool) {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		tag := strings.ToLower(strings.TrimSpace(raw))
		if tag == "" || len(tag) > maxRuntimeTagLen || !runtimeTagPattern.MatchString(tag) {
			return nil, false
		}
		if !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	if len(out) > maxRuntimeTags {
		return nil, false
	}
	sort.Strings(out)
	return out, true
}

// SetRuntimeTags replaces the tags of a runtime. Tags are admin labels that
// preset required_tags match later; the runtime owner or a workspace admin
// may write them.
func (h *Handler) SetRuntimeTags(w http.ResponseWriter, r *http.Request) {
	rt, member, ok := h.loadRuntimeForRequest(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if !h.canEditRuntime(r, member, rt) {
		writeError(w, http.StatusForbidden, "you can only edit your own runtimes")
		return
	}
	var req setRuntimeTagsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Tags == nil {
		writeError(w, http.StatusBadRequest, "tags must be a list of strings")
		return
	}
	tags, ok := normalizeRuntimeTags(req.Tags)
	if !ok {
		writeErrorCode(w, http.StatusBadRequest, "runtime_tags_invalid", "at most 16 tags of 1 to 32 characters: lower-case letters, digits, dot, colon, dash, underscore")
		return
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update runtime tags")
		return
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	current, err := q.LockAgentRuntimeForAccessChange(ctx, rt.ID)
	if err != nil {
		writeError(w, http.StatusNotFound, "runtime not found")
		return
	}
	updated, err := q.SetAgentRuntimeTags(ctx, db.SetAgentRuntimeTagsParams{ID: rt.ID, WorkspaceID: rt.WorkspaceID, Tags: tags})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update runtime tags")
		return
	}
	if err := h.writeAudit(ctx, q, r, auditInput{
		Kind: "runtime.tags.update", WorkspaceID: rt.WorkspaceID, TargetID: rt.ID,
		Before: map[string]any{"tags": strings.Join(current.Tags, ",")},
		After:  map[string]any{"tags": strings.Join(updated.Tags, ",")},
	}); err != nil {
		writeAuditFailure(w, r, err, "runtime.tags.update")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit runtime tags")
		return
	}
	writeJSON(w, http.StatusOK, h.runtimeResponse(updated))
}

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// capability_routing (CHE-7666) is a governed setting: it changes only through
// the workspace.settings.patch card, so a generic settings save keeps the
// stored value, as for the routing agent.
const capabilityRoutingKey = capabilityrouting.SettingsKey

func reconcileCapabilityRouting(stored, incoming map[string]any) {
	delete(incoming, capabilityRoutingKey)
	if v, ok := stored[capabilityRoutingKey]; ok {
		incoming[capabilityRoutingKey] = v
	}
}

// checkCapabilityRoutingAgents refuses a patch whose capability_routing names
// an id that is not an agent of the workspace, or an agent that cannot take
// workspace-routed work: archived, or visibility other than workspace
// (CHE-12272). A private agent is silently skipped at resolve time by
// bgagents.WorkspaceEligible, so a table naming one would route nothing.
func checkCapabilityRoutingAgents(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, patch map[string]json.RawMessage) error {
	return checkCapabilityRoutingValue(ctx, q, workspaceID, patch[capabilityRoutingKey])
}

// validateCapabilityRoutingWrite refuses an ordinary settings save (PUT
// /api/workspaces/{id}, wakeups pause included) that carries a capability_routing
// naming an unroutable agent. reconcileCapabilityRouting would otherwise drop
// the value without a word and the client would believe it saved (CHE-12272).
// A value equal to the stored one is a client round-trip, not a write, so a
// legacy private entry never blocks an unrelated save.
func (h *Handler) validateCapabilityRoutingWrite(ctx context.Context, workspaceID pgtype.UUID, settings any) error {
	incoming, ok := settings.(map[string]any)
	if !ok {
		return nil
	}
	value, present := incoming[capabilityRoutingKey]
	if !present || value == nil {
		return nil
	}
	if row, err := h.Queries.GetWorkspace(ctx, workspaceID); err == nil {
		var stored map[string]any
		if json.Unmarshal(row.Settings, &stored) == nil && reflect.DeepEqual(stored[capabilityRoutingKey], value) {
			return nil
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return settingsInvalid("%v", err)
	}
	return checkCapabilityRoutingValue(ctx, h.Queries, workspaceID, raw)
}

func checkCapabilityRoutingValue(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	cfg, err := capabilityrouting.Parse(raw)
	if err != nil {
		return settingsInvalid("%v", err)
	}
	agents := map[string]db.Agent{}
	for _, id := range cfg.AgentIDs() {
		agentID, err := util.ParseUUID(id)
		var agent db.Agent
		if err == nil {
			agent, err = q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
		}
		if err != nil {
			return settingsInvalid("%s", fmt.Sprintf("%s names %s, which is not an agent of this workspace", capabilityRoutingKey, id))
		}
		agents[id] = agent
	}
	if field, id, reason := capabilityRoutingIneligible(cfg, func(id string) db.Agent { return agents[id] }); field != "" {
		return settingsInvalid("%s names %s (%s): %s", field, id, agents[id].Name, reason)
	}
	return nil
}

type capabilityRoutingSlot struct{ field, id string }

// capabilityRoutingSlots lists every author and reviewers slot of cfg in
// issue-type order.
func capabilityRoutingSlots(cfg capabilityrouting.Config) []capabilityRoutingSlot {
	var slots []capabilityRoutingSlot
	for _, typ := range slices.Sorted(maps.Keys(cfg)) {
		entry := cfg[typ]
		slots = append(slots, capabilityRoutingSlot{fmt.Sprintf("%s.%s.author", capabilityRoutingKey, typ), entry.Author})
		for i, reviewer := range entry.Reviewers {
			slots = append(slots, capabilityRoutingSlot{fmt.Sprintf("%s.%s.reviewers[%d]", capabilityRoutingKey, typ, i), reviewer})
		}
	}
	return slots
}

// capabilityRoutingIneligible returns the first slot holding an agent that
// workspace routing skips, with its id and the reason. field is empty when
// every slot is routable.
func capabilityRoutingIneligible(cfg capabilityrouting.Config, agentOf func(id string) db.Agent) (field, id, reason string) {
	for _, slot := range capabilityRoutingSlots(cfg) {
		if reason := capabilityRoutingAgentRefusal(agentOf(slot.id)); reason != "" {
			return slot.field, slot.id, reason
		}
	}
	return "", "", ""
}

// capabilityRoutingAgentRefusal is why workspace routing would skip a, or "".
// Runtime presence is left out: it is not a property of the agent's setup.
func capabilityRoutingAgentRefusal(a db.Agent) string {
	switch {
	case a.ArchivedAt.Valid:
		return "agent is archived"
	case a.Visibility != "workspace":
		return "visibility must be workspace (a private agent cannot route workspace issues)"
	}
	return ""
}

// capabilityRoutingVisibilityConflict is the 400 message when agent is named in
// the workspace's capability_routing and so cannot leave workspace visibility,
// or "". A read error fails open: the guard only narrows an owner's edit.
func (h *Handler) capabilityRoutingVisibilityConflict(ctx context.Context, agent db.Agent) string {
	row, err := h.Queries.GetWorkspace(ctx, agent.WorkspaceID)
	if err != nil {
		return ""
	}
	var settings map[string]any
	_ = json.Unmarshal(row.Settings, &settings)
	id := util.UUIDToString(agent.ID)
	var slots []string
	for _, slot := range capabilityRoutingSlots(capabilityrouting.FromSettings(settings)) {
		if slot.id == id {
			slots = append(slots, slot.field)
		}
	}
	for _, slot := range routingRulesSlots(capabilityrouting.RulesFromSettings(settings)) {
		if slot.id == id {
			slots = append(slots, slot.field)
		}
	}
	if len(slots) == 0 {
		return ""
	}
	return fmt.Sprintf("agent %s is routed by %s; visibility must be workspace. Remove it from %s first (workspace.settings.patch)", id, strings.Join(slots, ", "), routingSettingsNames(slots))
}

// routingSettingsNames names the routing settings that hold the given slots,
// capability_routing first.
func routingSettingsNames(slots []string) string {
	var names []string
	for _, key := range []string{capabilityRoutingKey, routingRulesKey} {
		if slices.ContainsFunc(slots, func(slot string) bool { return strings.HasPrefix(slot, key) }) {
			names = append(names, key)
		}
	}
	return strings.Join(names, " and ")
}

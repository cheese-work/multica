package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// routing_rules is a governed setting: an ordered list of rules that route an
// issue by project, label, title type or title pattern. A value changes only
// through the workspace.settings.patch card or the owner's Settings editor
// with a passkey. A generic settings save keeps the stored value, and refuses
// a different one with routing_rules_governed instead of dropping it.
const (
	routingRulesKey             = capabilityrouting.RulesKey
	routingRulesGovernedCode    = "routing_rules_governed"
	routingRulesGovernedMessage = routingRulesGovernedCode + ": routing_rules changes only through the workspace.settings.patch decision card or the owner's Settings routing rules editor (passkey); a generic settings save keeps the stored value"
)

// routingRulesGovernedError is a generic settings save that carries a
// routing_rules value different from the stored one.
type routingRulesGovernedError struct{}

func (routingRulesGovernedError) Error() string { return routingRulesGovernedMessage }

// reconcileRoutingRules keeps the stored routing_rules through a generic
// settings save. An absent key keeps the stored value. A value equal to the
// stored one (a client round trip, or null against an unset key) is a no-op.
// A different value is refused: it must never be dropped without a word, or
// the client would believe it saved.
func reconcileRoutingRules(stored, incoming map[string]any) error {
	if value, present := incoming[routingRulesKey]; present && !reflect.DeepEqual(value, stored[routingRulesKey]) {
		return routingRulesGovernedError{}
	}
	delete(incoming, routingRulesKey)
	if v, ok := stored[routingRulesKey]; ok {
		incoming[routingRulesKey] = v
	}
	return nil
}

// checkRoutingRulesAgents is the card-path check of a settings patch: the
// patched routing_rules must be valid and name only routable agents and
// projects and labels of this workspace.
func checkRoutingRulesAgents(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, patch map[string]json.RawMessage) error {
	return checkRoutingRulesValue(ctx, q, workspaceID, patch[routingRulesKey])
}

// checkRoutingRulesValue is the one validator of a routing_rules value for
// every write path. A null or absent value is a removal and always passes.
// Beyond the shape (capabilityrouting.ParseRules) it checks that every agent
// is a workspace agent that workspace routing does not skip (archived, or
// visibility other than workspace: capabilityRoutingAgentRefusal), and that
// every project and label belongs to the workspace.
func checkRoutingRulesValue(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, raw json.RawMessage) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	rules, err := capabilityrouting.ParseRules(raw)
	if err != nil {
		return settingsInvalid("%v", err)
	}
	for _, id := range rules.ProjectIDs() {
		projectID, err := util.ParseUUID(id)
		if err == nil {
			_, err = q.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: projectID, WorkspaceID: workspaceID})
		}
		if err != nil {
			return settingsInvalid("%s names project %s, which is not a project of this workspace", routingRulesKey, id)
		}
	}
	for _, id := range rules.LabelIDs() {
		labelID, err := util.ParseUUID(id)
		if err == nil {
			_, err = q.GetLabel(ctx, db.GetLabelParams{ID: labelID, WorkspaceID: workspaceID})
		}
		if err != nil {
			return settingsInvalid("%s names label %s, which is not a label of this workspace", routingRulesKey, id)
		}
	}
	agents := map[string]db.Agent{}
	for _, id := range rules.AgentIDs() {
		agentID, err := util.ParseUUID(id)
		var agent db.Agent
		if err == nil {
			agent, err = q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
		}
		if err != nil {
			return settingsInvalid("%s names agent %s, which is not an agent of this workspace", routingRulesKey, id)
		}
		agents[id] = agent
	}
	for _, slot := range routingRulesSlots(rules) {
		if reason := capabilityRoutingAgentRefusal(agents[slot.id]); reason != "" {
			return settingsInvalid("%s names %s (%s): %s", slot.field, slot.id, agents[slot.id].Name, reason)
		}
	}
	return nil
}

// routingRulesSlots lists every author and reviewers slot of the rules in rule
// order, named by position and rule id.
func routingRulesSlots(rules capabilityrouting.Rules) []capabilityRoutingSlot {
	var slots []capabilityRoutingSlot
	for i, rule := range rules {
		at := fmt.Sprintf("%s[%d]", routingRulesKey, i)
		slots = append(slots, capabilityRoutingSlot{at + ".action.author", rule.Action.Author})
		for j, reviewer := range rule.Action.Reviewers {
			slots = append(slots, capabilityRoutingSlot{fmt.Sprintf("%s.action.reviewers[%d]", at, j), reviewer})
		}
	}
	return slots
}

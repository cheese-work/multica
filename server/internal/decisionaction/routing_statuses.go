package decisionaction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/multica-ai/multica/server/internal/issuestatus"
)

// The server and "multica config propose" both read the patch through these
// two functions, so the CLI's after digest is the server's.
//
// A workspace settings patch may name background_agents, but only to change
// background_agents.routing.statuses: which workflow steps the routing agent
// wakes for. Agent slots, fallbacks and overrides keep their own validated
// routes (workspace.routing_agent.set and the background agents form), so a
// patch cannot bypass their agent checks. The patch value is laid over the
// stored object, so every other job and routing field keeps its bytes.

const maxRoutingStatuses = 32

// ParseRoutingStatusesPatch returns the statuses of {"routing":{"statuses":[...]}}
// and refuses any other shape, an empty list (it would read as the defaults)
// and a non-canonical or repeated status key.
func ParseRoutingStatusesPatch(raw json.RawMessage) ([]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil, fmt.Errorf("background_agents must be an object")
	}
	if len(top) != 1 || top["routing"] == nil {
		return nil, fmt.Errorf("background_agents may only name routing.statuses")
	}
	var routing map[string]json.RawMessage
	if err := json.Unmarshal(top["routing"], &routing); err != nil || routing == nil {
		return nil, fmt.Errorf("background_agents.routing must be an object")
	}
	if len(routing) != 1 || routing["statuses"] == nil {
		return nil, fmt.Errorf("background_agents.routing may only name statuses")
	}
	var statuses []string
	decoder := json.NewDecoder(bytes.NewReader(routing["statuses"]))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&statuses); err != nil {
		return nil, fmt.Errorf("background_agents.routing.statuses must be a list of status keys")
	}
	if len(statuses) == 0 || len(statuses) > maxRoutingStatuses {
		return nil, fmt.Errorf("background_agents.routing.statuses must list 1 to %d status keys", maxRoutingStatuses)
	}
	seen := make(map[string]bool, len(statuses))
	for _, status := range statuses {
		if !issuestatus.IsKeyShape(status) {
			return nil, fmt.Errorf("background_agents.routing.statuses: %q is not a status key", status)
		}
		if seen[status] {
			return nil, fmt.Errorf("background_agents.routing.statuses: %q is listed twice", status)
		}
		seen[status] = true
	}
	return statuses, nil
}

// MergeRoutingStatuses lays statuses over the stored background_agents value.
// Routing needs a configured agent: a statuses-only routing job would read as
// routing off, so the patch is refused instead of storing it.
func MergeRoutingStatuses(stored json.RawMessage, statuses []string) (json.RawMessage, error) {
	jobs := map[string]json.RawMessage{}
	if len(stored) > 0 {
		if err := json.Unmarshal(stored, &jobs); err != nil || jobs == nil {
			return nil, fmt.Errorf("stored background_agents is not an object")
		}
	}
	routing := map[string]json.RawMessage{}
	if len(jobs["routing"]) > 0 {
		if err := json.Unmarshal(jobs["routing"], &routing); err != nil || routing == nil {
			return nil, fmt.Errorf("stored background_agents.routing is not an object")
		}
	}
	var agentID string
	_ = json.Unmarshal(routing["agent_id"], &agentID)
	if strings.TrimSpace(agentID) == "" {
		return nil, fmt.Errorf("background_agents.routing.statuses needs a routing agent: set one first")
	}
	encoded, err := json.Marshal(statuses)
	if err != nil {
		return nil, err
	}
	routing["statuses"] = encoded
	if jobs["routing"], err = json.Marshal(routing); err != nil {
		return nil, err
	}
	return json.Marshal(jobs)
}

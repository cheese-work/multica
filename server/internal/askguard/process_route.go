package askguard

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// ProcessRouteSettingKey holds the process-ask routing setting (CHE-12195):
// where a plain agent question of the reversible class goes. Only the five
// CHE-584 classes (spend, deploy, publish, irreversible, product_direction)
// interrupt a person; a reversible question is a process ask, and with mode
// route it goes to the configured leader agent instead.
const ProcessRouteSettingKey = "decision_process_routing"

// ProcessRouteMode is the workspace's choice for a process ask.
type ProcessRouteMode string

const (
	// ProcessRouteOff keeps the behaviour of reversible_ask_guard alone. Default.
	ProcessRouteOff ProcessRouteMode = "off"
	// ProcessRouteWarn logs the ask that route would delegate and changes nothing.
	ProcessRouteWarn ProcessRouteMode = "warn"
	// ProcessRouteRoute delegates the ask to the leader agent; no person is asked.
	ProcessRouteRoute ProcessRouteMode = "route"
)

// ProcessRoute is the parsed decision_process_routing setting.
type ProcessRoute struct {
	Mode          ProcessRouteMode
	LeaderAgentID string
}

// ProcessRouteFromSettings reads ProcessRouteSettingKey from a workspace.settings
// value. A missing key is off. A malformed value is an error: callers must not
// guess a mode. Modes warn and route need a leader agent id so the setting never
// names a route that has no destination. When the setting names mode route but
// its leader id is missing or invalid, the error comes with Mode route (and no
// leader) so a caller can refuse the ask instead of falling back to a person.
func ProcessRouteFromSettings(raw []byte) (ProcessRoute, error) {
	off := ProcessRoute{Mode: ProcessRouteOff}
	if len(raw) == 0 {
		return off, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ProcessRoute{}, fmt.Errorf("workspace settings: %w", err)
	}
	value, ok := doc[ProcessRouteSettingKey]
	if !ok {
		return off, nil
	}
	var setting struct {
		Mode          string `json:"mode"`
		LeaderAgentID string `json:"leader_agent_id"`
	}
	if err := json.Unmarshal(value, &setting); err != nil {
		return ProcessRoute{}, fmt.Errorf("%s must be an object with mode and leader_agent_id", ProcessRouteSettingKey)
	}
	route := ProcessRoute{Mode: ProcessRouteMode(setting.Mode), LeaderAgentID: setting.LeaderAgentID}
	switch route.Mode {
	case ProcessRouteOff:
		return ProcessRoute{Mode: ProcessRouteOff}, nil
	case ProcessRouteWarn, ProcessRouteRoute:
	default:
		return ProcessRoute{}, fmt.Errorf("%s.mode must be off, warn or route", ProcessRouteSettingKey)
	}
	if _, err := uuid.Parse(route.LeaderAgentID); err != nil {
		if route.Mode == ProcessRouteRoute {
			return ProcessRoute{Mode: ProcessRouteRoute}, fmt.Errorf("%s.leader_agent_id must be an agent id", ProcessRouteSettingKey)
		}
		return ProcessRoute{}, fmt.Errorf("%s.leader_agent_id must be an agent id", ProcessRouteSettingKey)
	}
	return route, nil
}

package decisionaction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// RoutingStatusesKey is the one nested settings path a settings patch may write
// besides the flat allow-table keys: the status keys the routing agent handles.
// Its siblings under background_agents (agent_id, fallback_agent_id, overrides,
// other jobs) are never named by the patch and keep their stored bytes.
const RoutingStatusesKey = "background_agents.routing.statuses"

// NormalizeRoutingStatuses checks a non-null routing statuses value and returns
// its canonical form: a non-empty array of status keys, trimmed, lower-cased
// and de-duplicated in first-seen order. The server and the config propose
// dry run share it, so both hash the same bytes.
func NormalizeRoutingStatuses(raw json.RawMessage) (json.RawMessage, error) {
	var items []string
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%s must be an array of status keys", RoutingStatusesKey)
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		key := strings.ToLower(strings.TrimSpace(item))
		if key == "" || strings.ContainsAny(key, ": \t\n") {
			return nil, fmt.Errorf("%s must hold plain status keys", RoutingStatusesKey)
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s must name at least one status key", RoutingStatusesKey)
	}
	return json.Marshal(keys)
}

var settingsPathHead = strings.Split(RoutingStatusesKey, ".")

// SettingValue reads a settings key from stored: a flat key directly, or the
// nested RoutingStatusesKey by walking its objects. A missing or non-object
// parent reads as nil.
func SettingValue(stored map[string]json.RawMessage, key string) json.RawMessage {
	if key != RoutingStatusesKey {
		return stored[key]
	}
	level := stored
	for _, part := range settingsPathHead[:len(settingsPathHead)-1] {
		var next map[string]json.RawMessage
		if json.Unmarshal(level[part], &next) != nil || next == nil {
			return nil
		}
		level = next
	}
	return level[settingsPathHead[len(settingsPathHead)-1]]
}

// SetSettingValue writes value (nil or JSON null deletes) at key in stored. The
// nested key needs its routing object to exist and touches no sibling field.
func SetSettingValue(stored map[string]json.RawMessage, key string, value json.RawMessage) error {
	if key != RoutingStatusesKey {
		if len(bytes.TrimSpace(value)) == 0 || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			delete(stored, key)
		} else {
			stored[key] = value
		}
		return nil
	}
	remove := len(bytes.TrimSpace(value)) == 0 || bytes.Equal(bytes.TrimSpace(value), []byte("null"))
	var set func(level map[string]json.RawMessage, path []string) (json.RawMessage, error)
	set = func(level map[string]json.RawMessage, path []string) (json.RawMessage, error) {
		if len(path) == 1 {
			if remove {
				delete(level, path[0])
			} else {
				level[path[0]] = value
			}
			return json.Marshal(level)
		}
		var child map[string]json.RawMessage
		if json.Unmarshal(level[path[0]], &child) != nil || child == nil {
			if remove {
				return nil, nil
			}
			return nil, fmt.Errorf("%s needs an existing %s object", RoutingStatusesKey, strings.Join(settingsPathHead[:len(settingsPathHead)-1], "."))
		}
		out, err := set(child, path[1:])
		if err != nil || out == nil {
			return nil, err
		}
		level[path[0]] = out
		return json.Marshal(level)
	}
	out, err := set(stored, settingsPathHead)
	if err != nil || out == nil {
		return err
	}
	var merged map[string]json.RawMessage
	_ = json.Unmarshal(out, &merged)
	for k, v := range merged {
		stored[k] = v
	}
	return nil
}

// RoutingJobPresent reports whether stored holds a background_agents.routing object.
func RoutingJobPresent(stored map[string]json.RawMessage) bool {
	var jobs map[string]json.RawMessage
	var job map[string]json.RawMessage
	return json.Unmarshal(stored["background_agents"], &jobs) == nil && json.Unmarshal(jobs["routing"], &job) == nil && job != nil
}

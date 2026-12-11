// Package workflowfailover parses the optional governed workflow_failover
// workspace setting: per original agent, an ordered finite list of alternate
// agents, each pinned to the runtime it must run on. The setting is disabled
// by default; a malformed stored value disables it rather than guessing.
package workflowfailover

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	SettingsKey     = "workflow_failover"
	MaxAlternatives = 16
	MaxPrimaries    = 128
)

// Alternative is one failover target. RuntimeID is the runtime the agent must
// still be bound to when the route is used.
type Alternative struct {
	AgentID   string `json:"agent_id"`
	RuntimeID string `json:"runtime_id"`
}

// Config holds canonical lower-case UUIDs. Routes are not followed
// recursively: an alternate's own route is never consulted.
type Config struct {
	Enabled bool                     `json:"enabled"`
	Routes  map[string][]Alternative `json:"routes"`
}

func disabled() Config { return Config{Routes: map[string][]Alternative{}} }

// Validate reports whether raw is a well-formed workflow_failover value.
func Validate(raw []byte) error {
	_, err := Parse(raw)
	return err
}

// Parse reads a workflow_failover value strictly. On error the returned
// Config is disabled.
func Parse(raw []byte) (Config, error) {
	if err := rejectDuplicateKeys(raw); err != nil {
		return disabled(), fmt.Errorf("%s: %w", SettingsKey, err)
	}
	var in struct {
		Enabled *bool                         `json:"enabled"`
		Routes  *map[string][]json.RawMessage `json:"routes"`
	}
	if err := decodeStrict(raw, &in); err != nil {
		return disabled(), fmt.Errorf("%s must be {enabled, routes}: %w", SettingsKey, err)
	}
	if in.Enabled == nil || in.Routes == nil {
		return disabled(), fmt.Errorf("%s requires enabled and routes", SettingsKey)
	}
	if len(*in.Routes) > MaxPrimaries {
		return disabled(), fmt.Errorf("%s routes at most %d primary agents", SettingsKey, MaxPrimaries)
	}
	cfg := Config{Enabled: *in.Enabled, Routes: make(map[string][]Alternative, len(*in.Routes))}
	for rawPrimary, rawList := range *in.Routes {
		primary, ok := canonicalUUID(rawPrimary)
		if !ok {
			return disabled(), fmt.Errorf("%s route key %q must be an agent UUID", SettingsKey, rawPrimary)
		}
		if _, dup := cfg.Routes[primary]; dup {
			return disabled(), fmt.Errorf("%s names primary %s more than once", SettingsKey, primary)
		}
		if len(rawList) == 0 || len(rawList) > MaxAlternatives {
			return disabled(), fmt.Errorf("%s route %s needs 1 to %d alternatives", SettingsKey, primary, MaxAlternatives)
		}
		list := make([]Alternative, 0, len(rawList))
		for _, rawAlt := range rawList {
			var alt struct {
				AgentID   *string `json:"agent_id"`
				RuntimeID *string `json:"runtime_id"`
			}
			if err := decodeStrict(rawAlt, &alt); err != nil {
				return disabled(), fmt.Errorf("%s route %s alternative must be {agent_id, runtime_id}: %w", SettingsKey, primary, err)
			}
			agentID, agentOK := canonicalUUIDPtr(alt.AgentID)
			runtimeID, runtimeOK := canonicalUUIDPtr(alt.RuntimeID)
			if !agentOK || !runtimeOK {
				return disabled(), fmt.Errorf("%s route %s alternatives need an agent_id and a runtime_id UUID", SettingsKey, primary)
			}
			if agentID == primary {
				return disabled(), fmt.Errorf("%s route %s cannot route to itself", SettingsKey, primary)
			}
			if slices.ContainsFunc(list, func(a Alternative) bool { return a.AgentID == agentID }) {
				return disabled(), fmt.Errorf("%s route %s repeats alternative %s", SettingsKey, primary, agentID)
			}
			list = append(list, Alternative{AgentID: agentID, RuntimeID: runtimeID})
		}
		cfg.Routes[primary] = list
	}
	return cfg, nil
}

// FromSettings reads the stored value. Missing or null is disabled with no
// error; a malformed value is disabled with a diagnostic for the operator.
func FromSettings(settings map[string]any) (Config, error) {
	value, ok := settings[SettingsKey]
	if !ok || value == nil {
		return disabled(), nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return disabled(), fmt.Errorf("%s cannot be encoded: %w", SettingsKey, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return disabled(), err
	}
	return cfg, nil
}

// decodeStrict refuses unknown fields and trailing data.
func decodeStrict(raw []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("unexpected trailing data")
	}
	return nil
}

func canonicalUUIDPtr(raw *string) (string, bool) {
	if raw == nil {
		return "", false
	}
	return canonicalUUID(*raw)
}

func canonicalUUID(raw string) (string, bool) {
	var id pgtype.UUID
	if err := id.Scan(raw); err != nil || !id.Valid {
		return "", false
	}
	return id.String(), true
}

// rejectDuplicateKeys refuses any JSON object that repeats a key: encoding/json
// keeps the last value silently, which would hide a duplicate primary route.
func rejectDuplicateKeys(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return err
				}
				key, _ := k.(string)
				if seen[key] {
					return fmt.Errorf("duplicate key %q", key)
				}
				seen[key] = true
				if err := walk(); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := walk(); err != nil {
					return err
				}
			}
		}
		_, err = d.Token()
		return err
	}
	return walk()
}

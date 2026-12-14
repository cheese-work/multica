// Package runguard maps the consolidated run guard settings while keeping
// historical settings readable during the rollout.
package runguard

import (
	"encoding/json"
	"fmt"
)

type Mode string

const (
	Off   Mode = "off"
	Warn  Mode = "warn"
	Block Mode = "block"
	Act   Mode = "act"
)

// Modes is the effective policy for the three sibling switches. A missing
// run_guards object gets the fresh-workspace defaults; callers can then apply
// a legacy key when one exists, preserving mixed historical workspaces.
type Modes struct {
	Runaway                      Mode
	Ask                          Mode
	Stall                        Mode
	HasRunaway, HasAsk, HasStall bool
	// PingPong is the issue-wide ping-pong breaker (off, warn or block). It
	// defaults to warn: a fresh workspace sees the finding before it refuses.
	PingPong    Mode
	HasPingPong bool
}

func Parse(settings []byte) (Modes, error) {
	m := Modes{Runaway: Block, Ask: Block, Stall: Act, PingPong: Warn}
	if len(settings) == 0 {
		return m, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(settings, &doc); err != nil {
		return Modes{}, fmt.Errorf("workspace settings: %w", err)
	}
	raw, ok := doc["run_guards"]
	if !ok {
		return m, nil
	}
	var group map[string]any
	if err := json.Unmarshal(raw, &group); err != nil || group == nil {
		return Modes{}, fmt.Errorf("run_guards must be an object")
	}
	for key := range group {
		if key != "runaway" && key != "ask" && key != "stall" && key != "pingpong" {
			return Modes{}, fmt.Errorf("unknown run_guards key %q", key)
		}
	}
	for key, dst := range map[string]*Mode{"runaway": &m.Runaway, "ask": &m.Ask, "stall": &m.Stall, "pingpong": &m.PingPong} {
		v, present := group[key]
		if !present {
			continue
		}
		s, ok := v.(string)
		if !ok || !valid(key, Mode(s)) {
			return Modes{}, fmt.Errorf("run_guards.%s has an invalid mode", key)
		}
		*dst = Mode(s)
		switch key {
		case "runaway":
			m.HasRunaway = true
		case "ask":
			m.HasAsk = true
		case "stall":
			m.HasStall = true
		case "pingpong":
			m.HasPingPong = true
		}
	}
	return m, nil
}

func valid(key string, mode Mode) bool {
	if key == "stall" {
		return mode == Off || mode == Warn || mode == Block || mode == Act
	}
	return mode == Off || mode == Warn || mode == Block
}

// Legacy returns a historical mode when the consolidated sibling is absent.
// It deliberately accepts only typed legacy values and otherwise returns the
// fresh default, so malformed old settings cannot silently weaken a guard.
func Legacy(settings []byte, key string, fallback Mode) (Mode, error) {
	var doc map[string]any
	if len(settings) != 0 {
		if err := json.Unmarshal(settings, &doc); err != nil {
			return "", fmt.Errorf("workspace settings: %w", err)
		}
	}
	if v, ok := doc[key]; ok {
		s, ok := v.(string)
		if !ok || !valid(key, Mode(s)) {
			return "", fmt.Errorf("%s has an invalid mode", key)
		}
		return Mode(s), nil
	}
	return fallback, nil
}

// LegacyPath reads a nested historical mode such as run_guard.stop_loss.mode.
// The path is kept explicit so compatibility code cannot accidentally accept a
// similarly named setting from a different branch of the settings object.
func LegacyPath(settings []byte, path []string, fallback Mode) (Mode, error) {
	var doc any
	if len(settings) != 0 {
		if err := json.Unmarshal(settings, &doc); err != nil {
			return "", fmt.Errorf("workspace settings: %w", err)
		}
	}
	for _, key := range path {
		obj, ok := doc.(map[string]any)
		if !ok {
			return fallback, nil
		}
		doc, ok = obj[key]
		if !ok {
			return fallback, nil
		}
	}
	s, ok := doc.(string)
	if !ok || !valid("runaway", Mode(s)) {
		return "", fmt.Errorf("%s has an invalid mode", joinPath(path))
	}
	return Mode(s), nil
}

func joinPath(path []string) string {
	if len(path) == 0 {
		return "setting"
	}
	out := path[0]
	for _, part := range path[1:] {
		out += "." + part
	}
	return out
}

// EffectivePath is Effective for a nested historical key.
func EffectivePath(settings []byte, groupKey string, legacyPath []string, fallback Mode) (Mode, error) {
	m, err := Parse(settings)
	if err != nil {
		return "", err
	}
	var grouped Mode
	var present bool
	switch groupKey {
	case "runaway":
		grouped, present = m.Runaway, m.HasRunaway
	case "ask":
		grouped, present = m.Ask, m.HasAsk
	case "stall":
		grouped, present = m.Stall, m.HasStall
	default:
		return "", fmt.Errorf("unknown run_guards key %q", groupKey)
	}
	if present {
		// CHE-12636: the umbrella may only lower a sub-guard, never raise it.
		// An operator who set a sub-guard to off or warn, or who left it unset
		// with a milder default, keeps that; turning the umbrella to block
		// must not switch on a weekly budget or stop-loss nobody enabled.
		own, err := LegacyPath(settings, legacyPath, fallback)
		if err != nil {
			own = fallback
		}
		if severity(grouped) < severity(own) {
			return grouped, nil
		}
		return own, nil
	}
	return LegacyPath(settings, legacyPath, fallback)
}

// severity orders the modes a guard can take; a higher value refuses more.
func severity(m Mode) int {
	switch m {
	case Off:
		return 0
	case Warn:
		return 1
	default:
		return 2
	}
}

// Effective chooses a sibling mode when present and otherwise the exact
// historical key. This is the compatibility rule used by guard callers.
func Effective(settings []byte, groupKey, legacyKey string, fallback Mode) (Mode, error) {
	m, err := Parse(settings)
	if err != nil {
		return "", err
	}
	var grouped Mode
	var present bool
	switch groupKey {
	case "runaway":
		grouped, present = m.Runaway, m.HasRunaway
	case "ask":
		grouped, present = m.Ask, m.HasAsk
	case "stall":
		grouped, present = m.Stall, m.HasStall
	default:
		return "", fmt.Errorf("unknown run_guards key %q", groupKey)
	}
	if present {
		return grouped, nil
	}
	return Legacy(settings, legacyKey, fallback)
}

// EffectiveStall resolves run_guards.stall when explicitly configured, mapping
// "block"/"act" to actMode ("block" or "act") and "warn" to "shadow" when
// actMode is "act". Returns ok=false when run_guards.stall is absent so each
// legacy stall guard keeps its historical default and settings key.
func EffectiveStall(settings []byte, actMode Mode) (Mode, bool, error) {
	m, err := Parse(settings)
	if err != nil {
		return "", false, err
	}
	if !m.HasStall {
		return "", false, nil
	}
	switch m.Stall {
	case Off:
		return Off, true, nil
	case Warn:
		if actMode == Act {
			return Mode("shadow"), true, nil
		}
		return Warn, true, nil
	case Block, Act:
		return actMode, true, nil
	default:
		return "", false, fmt.Errorf("run_guards.stall has an invalid mode %q", m.Stall)
	}
}

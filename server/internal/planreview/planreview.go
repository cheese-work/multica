// Package planreview caps the review rounds of a plan, design or spec issue
// (CHE-12321). Round 1 lists every blocker, round 2 checks the fix. From the
// capped round on, a finding that is not a security, data-loss or
// irreversible-contract problem no longer sends the plan back for another
// rewrite: it becomes a follow-up of the implementation. Only a critical finding
// still stops the plan and goes to a person.
//
// The cap is the workspace setting plan_review.max_rounds (default 2).
package planreview

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// SettingsKey is the workspace settings key.
	SettingsKey = "plan_review"

	DefaultMaxRounds = 2
	MinMaxRounds     = 1
	MaxMaxRounds     = 5
)

// Config is the stored setting, resolved.
type Config struct {
	// MaxRounds is the number of CHANGES verdicts a plan gets before the cap
	// applies to the next outcome.
	MaxRounds int
}

// FromSettings reads the setting from a workspace settings blob. An absent,
// malformed or out-of-range value gives the default, so a bad stored value
// never loosens the cap.
func FromSettings(raw []byte) Config {
	cfg := Config{MaxRounds: DefaultMaxRounds}
	var settings map[string]json.RawMessage
	if json.Unmarshal(raw, &settings) != nil {
		return cfg
	}
	var stored struct {
		MaxRounds *int `json:"max_rounds"`
	}
	if json.Unmarshal(settings[SettingsKey], &stored) != nil || stored.MaxRounds == nil {
		return cfg
	}
	if n := *stored.MaxRounds; n >= MinMaxRounds && n <= MaxMaxRounds {
		cfg.MaxRounds = n
	}
	return cfg
}

// Reached reports whether round, the 1-based number of the CHANGES verdict
// being written, is the capped round or a later one.
func (c Config) Reached(round int) bool { return round >= c.MaxRounds }

// ValidateSetting refuses a settings write whose plan_review is malformed.
func ValidateSetting(settings any) error {
	config, ok := settings.(map[string]any)
	if !ok {
		return nil
	}
	value, present := config[SettingsKey]
	if !present || value == nil {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s must be an object like {\"max_rounds\": %d}", SettingsKey, DefaultMaxRounds)
	}
	for key, v := range object {
		if key != "max_rounds" {
			return fmt.Errorf("%s.%s is not settable; use max_rounds", SettingsKey, key)
		}
		n, isNumber := v.(float64)
		if !isNumber || n != float64(int(n)) || int(n) < MinMaxRounds || int(n) > MaxMaxRounds {
			return fmt.Errorf("%s.max_rounds must be an integer from %d to %d", SettingsKey, MinMaxRounds, MaxMaxRounds)
		}
	}
	return nil
}

// Finding is the part of a review finding the cap reads.
type Finding struct {
	Severity string
	Category string
}

// criticalCategories are the category tags (as prefixes of words split on _ or
// -) that keep a plan blocked past the cap.
var criticalCategories = []string{"security", "data_loss", "irreversible"}

// Critical reports whether the finding may still block a plan past the cap: a
// P0 whose category tag is security, data loss or an irreversible contract, or
// a P0 nobody tagged (an untagged P0 cannot be shown harmless). Every other
// finding, P1 included, is deferred to the implementation.
func (f Finding) Critical() bool {
	if f.Severity != "P0" {
		return false
	}
	category := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(f.Category)), "-", "_")
	if category == "" {
		return true
	}
	for _, c := range criticalCategories {
		if category == c || strings.HasPrefix(category, c+"_") {
			return true
		}
	}
	return false
}

// Escalates reports whether any finding is critical: the plan stops for a
// person instead of passing with follow-ups.
func Escalates(findings []Finding) bool {
	for _, f := range findings {
		if f.Critical() {
			return true
		}
	}
	return false
}

package handler

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Workspace setting step_watchdog.mode and after_minutes (CHE-11666).
// Absent or unknown mode defaults to shadow; absent or invalid after_minutes
// defaults to 30 (CHE-12367; was 1440, 24 h).
const (
	stepWatchdogOff    = "off"
	stepWatchdogShadow = "shadow"
	stepWatchdogOn     = "on"

	stepWatchdogMinMinutes     = 5
	stepWatchdogMaxMinutes     = 4320
	stepWatchdogDefaultMinutes = 30
)

var errStepWatchdogShape = fmt.Errorf("step_watchdog must be an object of mode (off, shadow or on) and after_minutes (integer %d to %d)", stepWatchdogMinMinutes, stepWatchdogMaxMinutes)

// validateStepWatchdogPatch checks the step_watchdog request field: an object
// whose named fields are valid. Rejects unknown keys, fractional/out-of-range
// after_minutes, invalid modes, and null/non-object values.
func validateStepWatchdogPatch(raw json.RawMessage) error {
	var patch map[string]any
	if err := json.Unmarshal(raw, &patch); err != nil || patch == nil {
		return errStepWatchdogShape
	}
	for key := range patch {
		if key != "mode" && key != "after_minutes" {
			return fmt.Errorf("step_watchdog.%s is not settable; use mode or after_minutes", key)
		}
	}
	if v, present := patch["mode"]; present {
		if mode, _ := v.(string); mode != stepWatchdogOff && mode != stepWatchdogShadow && mode != stepWatchdogOn {
			return fmt.Errorf("step_watchdog.mode must be off, shadow or on")
		}
	}
	if v, present := patch["after_minutes"]; present {
		mins, ok := v.(float64)
		if !ok || math.IsNaN(mins) || math.IsInf(mins, 0) || mins != math.Trunc(mins) || mins < stepWatchdogMinMinutes || mins > stepWatchdogMaxMinutes {
			return fmt.Errorf("step_watchdog.after_minutes must be an integer from %d to %d", stepWatchdogMinMinutes, stepWatchdogMaxMinutes)
		}
	}
	return nil
}

// validateStepWatchdogSetting checks the step_watchdog key on an ordinary
// full-settings save. Absent key passes; null object or invalid shape fails.
func validateStepWatchdogSetting(raw any) error {
	settings, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	value, present := settings["step_watchdog"]
	if !present {
		return nil
	}
	if value == nil {
		return errStepWatchdogShape
	}
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("step_watchdog: %w", err)
	}
	return validateStepWatchdogPatch(body)
}

type stepWatchdogPolicy struct {
	Mode         string
	AfterMinutes int
}

func (p stepWatchdogPolicy) Threshold() time.Duration {
	return time.Duration(p.AfterMinutes) * time.Minute
}

func (p stepWatchdogPolicy) CanMutate() bool {
	return p.Mode == stepWatchdogOn
}

func stepWatchdogPolicyFromSettings(settings []byte) stepWatchdogPolicy {
	policy := stepWatchdogPolicy{Mode: stepWatchdogShadow, AfterMinutes: stepWatchdogDefaultMinutes}
	var doc struct {
		Watchdog *struct {
			Mode         string   `json:"mode"`
			AfterMinutes *float64 `json:"after_minutes"`
		} `json:"step_watchdog"`
	}
	if json.Unmarshal(settings, &doc) != nil || doc.Watchdog == nil {
		return policy
	}
	switch doc.Watchdog.Mode {
	case stepWatchdogOff, stepWatchdogOn:
		policy.Mode = doc.Watchdog.Mode
	}
	if doc.Watchdog.AfterMinutes != nil {
		mins := *doc.Watchdog.AfterMinutes
		if !math.IsNaN(mins) && !math.IsInf(mins, 0) && mins == math.Trunc(mins) && mins >= stepWatchdogMinMinutes && mins <= stepWatchdogMaxMinutes {
			policy.AfterMinutes = int(mins)
		}
	}
	return policy
}

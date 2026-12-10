package handler

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Workspace setting liveness_reconciler: {mode, orphan_minutes}. An absent or
// unknown mode is shadow; an absent or invalid orphan_minutes is 10.
const (
	livenessOff    = "off"
	livenessShadow = "shadow"
	livenessActive = "active"

	livenessMinOrphanMinutes     = 1
	livenessMaxOrphanMinutes     = 1440
	livenessDefaultOrphanMinutes = 10
)

var errLivenessReconcilerShape = fmt.Errorf("liveness_reconciler must be an object of mode (off, shadow or active) and orphan_minutes (integer %d to %d)", livenessMinOrphanMinutes, livenessMaxOrphanMinutes)

// validateLivenessReconcilerPatch checks the liveness_reconciler request
// field: an object with only known keys and valid values.
func validateLivenessReconcilerPatch(raw json.RawMessage) error {
	var patch map[string]any
	if err := json.Unmarshal(raw, &patch); err != nil || patch == nil {
		return errLivenessReconcilerShape
	}
	for key := range patch {
		if key != "mode" && key != "orphan_minutes" {
			return fmt.Errorf("liveness_reconciler.%s is not settable; use mode or orphan_minutes", key)
		}
	}
	if v, present := patch["mode"]; present {
		if mode, _ := v.(string); mode != livenessOff && mode != livenessShadow && mode != livenessActive {
			return fmt.Errorf("liveness_reconciler.mode must be off, shadow or active")
		}
	}
	if v, present := patch["orphan_minutes"]; present {
		if !validLivenessMinutes(v) {
			return fmt.Errorf("liveness_reconciler.orphan_minutes must be an integer from %d to %d", livenessMinOrphanMinutes, livenessMaxOrphanMinutes)
		}
	}
	return nil
}

func validLivenessMinutes(v any) bool {
	mins, ok := v.(float64)
	return ok && !math.IsNaN(mins) && !math.IsInf(mins, 0) && mins == math.Trunc(mins) && mins >= livenessMinOrphanMinutes && mins <= livenessMaxOrphanMinutes
}

// validateLivenessReconcilerSetting checks the key on an ordinary full-settings
// save. An absent key passes.
func validateLivenessReconcilerSetting(raw any) error {
	settings, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	value, present := settings["liveness_reconciler"]
	if !present {
		return nil
	}
	if value == nil {
		return errLivenessReconcilerShape
	}
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("liveness_reconciler: %w", err)
	}
	return validateLivenessReconcilerPatch(body)
}

type livenessPolicy struct {
	Mode          string
	OrphanMinutes int
}

func (p livenessPolicy) OrphanAfter() time.Duration {
	return time.Duration(p.OrphanMinutes) * time.Minute
}

func livenessPolicyFromSettings(settings []byte) livenessPolicy {
	policy := livenessPolicy{Mode: livenessShadow, OrphanMinutes: livenessDefaultOrphanMinutes}
	var doc struct {
		Reconciler *struct {
			Mode          string `json:"mode"`
			OrphanMinutes any    `json:"orphan_minutes"`
		} `json:"liveness_reconciler"`
	}
	if json.Unmarshal(settings, &doc) != nil || doc.Reconciler == nil {
		return policy
	}
	switch doc.Reconciler.Mode {
	case livenessOff, livenessActive:
		policy.Mode = doc.Reconciler.Mode
	}
	if validLivenessMinutes(doc.Reconciler.OrphanMinutes) {
		policy.OrphanMinutes = int(doc.Reconciler.OrphanMinutes.(float64))
	}
	return policy
}

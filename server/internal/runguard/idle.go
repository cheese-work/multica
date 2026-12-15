package runguard

import (
	"fmt"
	"time"
)

// Idle-guard thresholds. after_minutes (CHE-12599) is the short form of
// after_hours: when both are set, minutes win.
const (
	IdleMinMinutes = 30
	IdleMaxMinutes = 72 * 60
)

// ValidateIdleAfterMinutes checks an idle_started_guard.after_minutes value
// as decoded from JSON: an integer from 30 to 4320.
func ValidateIdleAfterMinutes(v any) error {
	minutes, ok := v.(float64)
	if !ok || minutes != float64(int(minutes)) || minutes < IdleMinMinutes || minutes > IdleMaxMinutes {
		return fmt.Errorf("idle_started_guard.after_minutes must be an integer from %d to %d", IdleMinMinutes, IdleMaxMinutes)
	}
	return nil
}

// IdleThreshold returns how long an issue must be idle. A valid afterMinutes
// takes precedence over afterHours; an invalid or unset one is ignored. The
// hours fall back to defaultHours when they are outside 1..maxHours.
func IdleThreshold(afterMinutes, afterHours float64, defaultHours, maxHours int) time.Duration {
	if ValidateIdleAfterMinutes(afterMinutes) == nil {
		return time.Duration(afterMinutes) * time.Minute
	}
	if afterHours < 1 || afterHours > float64(maxHours) {
		afterHours = float64(defaultHours)
	}
	return time.Duration(afterHours * float64(time.Hour))
}

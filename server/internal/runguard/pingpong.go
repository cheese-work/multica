package runguard

import "time"

// The issue-wide ping-pong breaker (CHE-12599): an issue that goes
// in_progress -> blocked twice inside a day without progress in between is
// bouncing between its author and its blocked handler. The next blocked
// handler run is refused and the issue is labelled stalled.
const (
	PingPongWindow    = 24 * time.Hour
	PingPongMaxCycles = 2
)

// Transition is one recorded status change of an issue.
type Transition struct {
	At       time.Time
	From, To string
}

// PingPongCycles counts in_progress -> blocked moves inside the window that
// came after the latest progress marker. Progress is a new PR, a new PR head
// or a forward status move; callers pass the time of each. A marker in the
// future is ignored.
func PingPongCycles(transitions []Transition, progress []time.Time, now time.Time) int {
	since := now.Add(-PingPongWindow)
	for _, at := range progress {
		if !at.After(now) && at.After(since) {
			since = at
		}
	}
	cycles := 0
	for _, t := range transitions {
		if t.From == "in_progress" && t.To == "blocked" && t.At.After(since) && !t.At.After(now) {
			cycles++
		}
	}
	return cycles
}

// PingPongTripped reports that the next blocked handler run must be refused.
func PingPongTripped(transitions []Transition, progress []time.Time, now time.Time) bool {
	return PingPongCycles(transitions, progress, now) >= PingPongMaxCycles
}

// PingPongModeFromSettings reads run_guards.pingpong. Unreadable settings give
// the default, so a malformed document cannot silently turn the breaker off.
func PingPongModeFromSettings(settings []byte) Mode {
	m, err := Parse(settings)
	if err != nil {
		return Warn
	}
	return m.PingPong
}

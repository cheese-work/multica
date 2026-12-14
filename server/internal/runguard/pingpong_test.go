package runguard

import (
	"testing"
	"time"
)

var ppNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return ppNow.Add(-d) }

func blocked(at time.Time) Transition {
	return Transition{At: at, From: "in_progress", To: "blocked"}
}

func TestPingPongTripsOnSecondCycleWithoutProgress(t *testing.T) {
	cases := []struct {
		name        string
		transitions []Transition
		progress    []time.Time
		want        int
		tripped     bool
	}{
		{"none", nil, nil, 0, false},
		{"one cycle", []Transition{blocked(ago(2 * time.Hour))}, nil, 1, false},
		{"two cycles", []Transition{blocked(ago(5 * time.Hour)), blocked(ago(time.Hour))}, nil, 2, true},
		{"older than window is ignored", []Transition{blocked(ago(30 * time.Hour)), blocked(ago(time.Hour))}, nil, 1, false},
		{"progress between cycles resets", []Transition{blocked(ago(5 * time.Hour)), blocked(ago(time.Hour))}, []time.Time{ago(3 * time.Hour)}, 1, false},
		{"progress before both cycles keeps both", []Transition{blocked(ago(5 * time.Hour)), blocked(ago(time.Hour))}, []time.Time{ago(8 * time.Hour)}, 2, true},
		{"other moves are not cycles", []Transition{
			{At: ago(5 * time.Hour), From: "todo", To: "blocked"},
			{At: ago(4 * time.Hour), From: "in_progress", To: "in_review"},
			blocked(ago(time.Hour)),
		}, nil, 1, false},
		{"future progress marker is ignored", []Transition{blocked(ago(5 * time.Hour)), blocked(ago(time.Hour))}, []time.Time{ppNow.Add(time.Hour)}, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PingPongCycles(tc.transitions, tc.progress, ppNow); got != tc.want {
				t.Fatalf("cycles = %d, want %d", got, tc.want)
			}
			if got := PingPongTripped(tc.transitions, tc.progress, ppNow); got != tc.tripped {
				t.Fatalf("tripped = %v, want %v", got, tc.tripped)
			}
		})
	}
}

func TestPingPongModeSetting(t *testing.T) {
	m, err := Parse(nil)
	if err != nil || m.PingPong != Warn || m.HasPingPong {
		t.Fatalf("default = %+v, %v", m, err)
	}
	m, err = Parse([]byte(`{"run_guards":{"pingpong":"block"}}`))
	if err != nil || m.PingPong != Block || !m.HasPingPong {
		t.Fatalf("block = %+v, %v", m, err)
	}
	if _, err := Parse([]byte(`{"run_guards":{"pingpong":"act"}}`)); err == nil {
		t.Fatal("pingpong accepts act")
	}
	if got := PingPongModeFromSettings([]byte(`{"run_guards":{"pingpong":"off"}}`)); got != Off {
		t.Fatalf("mode = %s", got)
	}
	if got := PingPongModeFromSettings([]byte(`not json`)); got != Warn {
		t.Fatalf("unreadable settings must fall back to the default, got %s", got)
	}
}

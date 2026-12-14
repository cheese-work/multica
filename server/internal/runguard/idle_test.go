package runguard

import (
	"testing"
	"time"
)

func TestIdleThresholdMinutesTakePrecedence(t *testing.T) {
	cases := []struct {
		name           string
		minutes, hours float64
		want           time.Duration
	}{
		{"unset gives default", 0, 0, 4 * time.Hour},
		{"hours only", 0, 6, 6 * time.Hour},
		{"minutes only", 30, 0, 30 * time.Minute},
		{"minutes beat hours", 45, 6, 45 * time.Minute},
		{"max minutes", 4320, 1, 72 * time.Hour},
		{"minutes below the floor are ignored", 29, 6, 6 * time.Hour},
		{"minutes above the ceiling are ignored", 4321, 6, 6 * time.Hour},
		{"fractional minutes are ignored", 30.5, 6, 6 * time.Hour},
		{"hours out of range give default", 0, 100, 4 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IdleThreshold(tc.minutes, tc.hours, 4, 72); got != tc.want {
				t.Fatalf("threshold = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestValidateIdleAfterMinutes(t *testing.T) {
	for _, ok := range []float64{30, 31, 4320} {
		if err := ValidateIdleAfterMinutes(ok); err != nil {
			t.Errorf("%v rejected: %v", ok, err)
		}
	}
	for _, bad := range []any{float64(29), float64(4321), 30.5, "30", nil, true} {
		if ValidateIdleAfterMinutes(bad) == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

package service

import (
	"testing"
	"time"
)

func TestLoopBreakerTrips(t *testing.T) {
	cfg := LoopBreakerConfig{MaxRuns: 6, Window: 30 * time.Minute, MaxCycles: 3, CycleWindow: 60 * time.Minute}
	cases := []struct {
		name          string
		cfg           LoopBreakerConfig
		runs, cycles  int64
		byRuns, byCyc bool
	}{
		{"quiet", cfg, 0, 0, false, false},
		{"four runs and two cycles", cfg, 4, 2, false, false},
		{"fifth prior run", cfg, 5, 0, true, false},
		{"third cycle", cfg, 0, 3, false, true},
		{"both", cfg, 5, 4, true, true},
		{"cycles off", LoopBreakerConfig{MaxRuns: 6, MaxCycles: 0}, 0, 9, false, false},
		{"runs off", LoopBreakerConfig{MaxRuns: 0, MaxCycles: 3}, 9, 3, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, cy := loopBreakerTrips(c.cfg, c.runs, c.cycles)
			if r != c.byRuns || cy != c.byCyc {
				t.Fatalf("trips = (%v, %v), want (%v, %v)", r, cy, c.byRuns, c.byCyc)
			}
		})
	}
}

func TestLoopBreakerSettingsReadsCycleLimits(t *testing.T) {
	t.Setenv("MULTICA_LOOP_BREAKER_MAX_CYCLES", "4")
	t.Setenv("MULTICA_LOOP_BREAKER_CYCLE_WINDOW", "90m")
	cfg := LoopBreakerSettings()
	if cfg.MaxCycles != 4 || cfg.CycleWindow != 90*time.Minute {
		t.Fatalf("cfg = %+v", cfg)
	}
	t.Setenv("MULTICA_LOOP_BREAKER_MAX_CYCLES", "")
	t.Setenv("MULTICA_LOOP_BREAKER_CYCLE_WINDOW", "")
	cfg = LoopBreakerSettings()
	if cfg.MaxCycles != 3 || cfg.CycleWindow != 60*time.Minute {
		t.Fatalf("defaults = %+v, want 3 cycles in 60m", cfg)
	}
}

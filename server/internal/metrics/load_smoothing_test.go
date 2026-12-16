package metrics

import (
	"sync"
	"testing"
	"time"
)

func TestLoadSmoothingWindowAccountingExpiryAndIsolation(t *testing.T) {
	tr := NewLoadSmoothingTracker()
	now := time.Unix(10_000*60, 0)
	total, nonCache := tr.Add("google", now, 10, 3, 80, 7)
	if total != 100 || nonCache != 20 {
		t.Fatalf("usage = %d/%d, want 100/20", total, nonCache)
	}
	if got, _ := tr.Sum("anthropic", now); got != 0 {
		t.Fatalf("other lab total = %d", got)
	}
	if got, _ := tr.Sum("google", now.Add(59*time.Minute)); got != 100 {
		t.Fatalf("59m total = %d, want 100", got)
	}
	if got, _ := tr.Sum("google", now.Add(60*time.Minute)); got != 0 {
		t.Fatalf("60m total = %d, want expired", got)
	}
}

func TestLoadSmoothingPerLabCalibratedBands(t *testing.T) {
	now := time.Unix(20_000*60, 0)

	cases := []struct {
		provider        string
		wantLab         string
		ceilingTotal    int64
		ceilingNonCache int64
		floorTotal      int64
		floorNonCache   int64
	}{
		{provider: "google", wantLab: "google", ceilingTotal: 260_000_000, ceilingNonCache: 18_000_000, floorTotal: 120_000_000, floorNonCache: 8_000_000},
		{provider: "openai", wantLab: "openai", ceilingTotal: 150_000_000, ceilingNonCache: 10_000_000, floorTotal: 60_000_000, floorNonCache: 4_000_000},
		{provider: "anthropic", wantLab: "anthropic", ceilingTotal: 60_000_000, ceilingNonCache: 2_500_000, floorTotal: 20_000_000, floorNonCache: 1_000_000},
		{provider: "grok", wantLab: "other", ceilingTotal: 60_000_000, ceilingNonCache: 2_500_000, floorTotal: 20_000_000, floorNonCache: 1_000_000},
	}

	for _, tc := range cases {
		t.Run(tc.wantLab+"/total_ceiling", func(t *testing.T) {
			var tr LoadSmoothingTracker
			// Put tokens in cacheRead so nonCache stays 0 (< ceilingNonCache).
			tr.Add(tc.provider, now, 0, 0, tc.ceilingTotal, 0)
			decision, deficit, total, nonCache := tr.Evaluate(tc.provider, "deferrable", now)
			if decision != "would_defer" || deficit != 0 || total != tc.ceilingTotal || nonCache != 0 {
				t.Fatalf("Evaluate() = (%s, %d, %d, %d), want (would_defer, 0, %d, 0)", decision, deficit, total, nonCache, tc.ceilingTotal)
			}
			// Protected tasks bypass even above ceiling without altering hysteresis.
			if got, def, _, _ := tr.Evaluate(tc.provider, "protected", now); got != "protected_bypass" || def != 0 {
				t.Fatalf("protected Evaluate() = (%s, %d), want (protected_bypass, 0)", got, def)
			}
		})

		t.Run(tc.wantLab+"/non_cache_ceiling", func(t *testing.T) {
			var tr LoadSmoothingTracker
			// Trigger ceiling solely via non_cache while total < ceilingTotal.
			tr.Add(tc.provider, now, tc.ceilingNonCache, 0, 0, 0)
			decision, deficit, total, nonCache := tr.Evaluate(tc.provider, "deferrable", now)
			if decision != "would_defer" || deficit != 0 || total != tc.ceilingNonCache || nonCache != tc.ceilingNonCache {
				t.Fatalf("Evaluate() = (%s, %d, %d, %d), want (would_defer, 0, %d, %d)", decision, deficit, total, nonCache, tc.ceilingNonCache, tc.ceilingNonCache)
			}
		})

		t.Run(tc.wantLab+"/floor_and_in_band", func(t *testing.T) {
			var tr LoadSmoothingTracker
			// Below both floorTotal and floorNonCache -> would_fill with positive deficit.
			tr.Add(tc.provider, now, tc.floorNonCache-1, 0, 0, 0)
			decision, deficit, _, _ := tr.Evaluate(tc.provider, "deferrable", now)
			wantDeficit := tc.floorTotal - (tc.floorNonCache - 1)
			if decision != "would_fill" || deficit != wantDeficit {
				t.Fatalf("below floor Evaluate() = (%s, %d), want (would_fill, %d)", decision, deficit, wantDeficit)
			}
			// Crossing floorTotal with cacheRead (above 10% floor hysteresis) exits to in_band.
			at := now.Add(time.Hour)
			tr.Add(tc.provider, at, 0, 0, tc.floorTotal*11/10, 0)
			decision, deficit, _, _ = tr.Evaluate(tc.provider, "deferrable", at)
			if decision != "in_band" || deficit != 0 {
				t.Fatalf("in_band Evaluate() = (%s, %d), want (in_band, 0)", decision, deficit)
			}
		})
	}
}

func TestLoadSmoothingHysteresisRecoveryBoundaries(t *testing.T) {
	type step struct {
		input     int64
		cacheRead int64
		want      string
	}
	tests := []struct {
		name     string
		provider string
		steps    []step
	}{
		{
			name:     "google_total_ceiling_10pct_hysteresis",
			provider: "google",
			steps: []step{
				{cacheRead: 260_000_000, want: "would_defer"},
				{cacheRead: 259_000_000, want: "would_defer"},
				{cacheRead: 235_000_000, want: "would_defer"},
				{cacheRead: 234_000_000, want: "in_band"},
			},
		},
		{
			name:     "google_non_cache_ceiling_10pct_hysteresis",
			provider: "google",
			steps: []step{
				{input: 18_000_000, want: "would_defer"},
				{input: 16_300_000, want: "would_defer"},
				{input: 16_200_000, want: "in_band"},
			},
		},
		{
			name:     "openai_floor_10pct_hysteresis",
			provider: "openai",
			steps: []step{
				{input: 1_000_000, cacheRead: 58_000_000, want: "would_fill"},
				{input: 1_000_000, cacheRead: 64_000_000, want: "would_fill"},
				{input: 1_000_000, cacheRead: 65_000_000, want: "in_band"},
			},
		},
		{
			name:     "anthropic_non_cache_ceiling_and_floor_hysteresis",
			provider: "anthropic",
			steps: []step{
				{input: 2_500_000, want: "would_defer"},
				{input: 2_300_000, want: "would_defer"},
				{input: 2_250_000, want: "in_band"},
				{input: 900_000, want: "would_fill"},
				{input: 1_050_000, want: "would_fill"},
				{input: 1_100_000, want: "in_band"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var tr LoadSmoothingTracker
			base := time.Unix(40_000*60, 0)
			for i, st := range tc.steps {
				at := base.Add(time.Duration(i) * time.Hour)
				tr.Add(tc.provider, at, st.input, 0, st.cacheRead, 0)
				got, _, _, _ := tr.Evaluate(tc.provider, "deferrable", at)
				if got != st.want {
					t.Fatalf("step %d (%d/%d) = %s, want %s", i, st.input, st.cacheRead, got, st.want)
				}
			}
		})
	}
}

func TestLoadSmoothingDecisionBandsAndMetricsMirroring(t *testing.T) {
	m := NewBusinessMetrics()
	now := time.Unix(20_000*60, 0)
	m.RecordLoadSmoothingUsage("google", now, 0, 0, 260_000_000, 0)
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now); got != "would_defer" {
		t.Fatalf("ceiling decision = %s, want would_defer", got)
	}
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now.Add(time.Minute)); got != "would_defer" {
		t.Fatalf("hysteresis decision = %s, want would_defer", got)
	}
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now.Add(60*time.Minute)); got != "would_fill" {
		t.Fatalf("expired window decision = %s, want would_fill", got)
	}
	m.RecordLoadSmoothingUsage("openai", now, 4_000_000, 0, 0, 0)
	if got := m.RecordLoadSmoothingDecision("openai", "protected", now); got != "protected_bypass" {
		t.Fatalf("protected decision = %s, want protected_bypass", got)
	}
	families := GatherForTest(t, m)
	if families["multica_load_smoothing_shadow_decision_total"] == nil || families["multica_load_smoothing_trailing_60m_tokens"] == nil {
		t.Fatal("shadow metrics were not registered")
	}
	if got := len(families["multica_load_smoothing_trailing_60m_tokens"].Metric); got != 8 {
		t.Fatalf("prewarmed token series = %d, want 8", got)
	}
	if got := len(families["multica_load_smoothing_shadow_decision_total"].Metric); got != 60 {
		t.Fatalf("prewarmed decision series = %d, want 60", got)
	}
}

func TestLoadSmoothingCeilingDeferralBoundsAndHysteresis(t *testing.T) {
	now := time.Unix(50_000*60, 0)

	// Below ceiling -> not deferred.
	var tr LoadSmoothingTracker
	tr.Add("google", now, 1_000_000, 0, 100_000_000, 0)
	if above, delay, _, _ := tr.CeilingDeferral("google", now); above || delay != 0 {
		t.Fatalf("below ceiling = (%v, %v), want (false, 0)", above, delay)
	}

	// Exactly at total ceiling (260M) -> 10% excess over 90% exit = 6m delay.
	tr.Add("google", now, 0, 0, 159_000_000, 0)
	above, delay, total, nonCache := tr.CeilingDeferral("google", now)
	if !above || delay != 6*time.Minute || total != 260_000_000 || nonCache != 1_000_000 {
		t.Fatalf("at ceiling = (%v, %v, %d, %d), want (true, 6m, 260000000, 1000000)", above, delay, total, nonCache)
	}

	// Massive burst -> clamped to 15m max.
	tr.Add("google", now, 0, 0, 400_000_000, 0)
	above, delay, _, _ = tr.CeilingDeferral("google", now)
	if !above || delay != 15*time.Minute {
		t.Fatalf("large burst = (%v, %v), want (true, 15m)", above, delay)
	}

	// Just above 90% hysteresis recovery (235M total vs 234M exit) -> clamped to 1m min.
	var hyst LoadSmoothingTracker
	hyst.Add("google", now, 0, 0, 260_000_000, 0)
	if above, _, _, _ := hyst.CeilingDeferral("google", now); !above {
		t.Fatal("expected ceiling trip")
	}
	t1 := now.Add(time.Hour)
	hyst.Add("google", t1, 0, 0, 235_000_000, 0)
	above, delay, _, _ = hyst.CeilingDeferral("google", t1)
	if !above || delay != time.Minute {
		t.Fatalf("hysteresis near exit = (%v, %v), want (true, 1m)", above, delay)
	}

	// Dropping to 234M clears hysteresis.
	t2 := now.Add(2 * time.Hour)
	hyst.Add("google", t2, 0, 0, 234_000_000, 0)
	if above, delay, _, _ := hyst.CeilingDeferral("google", t2); above || delay != 0 {
		t.Fatalf("at recovery threshold = (%v, %v), want (false, 0)", above, delay)
	}

	// Non-cache ceiling triggers even when total < total ceiling, and non-deferrable "other" stays in_band.
	var nc LoadSmoothingTracker
	nc.Add("anthropic", now, 2_500_000, 0, 0, 0)
	above, delay, _, _ = nc.CeilingDeferral("anthropic", now)
	if !above || delay != 6*time.Minute {
		t.Fatalf("anthropic non_cache ceiling = (%v, %v), want (true, 6m)", above, delay)
	}
	if decision, _, _, _ := nc.Evaluate("anthropic", "other", now); decision != "in_band" {
		t.Fatalf("other Evaluate() above ceiling = %s, want in_band", decision)
	}
}

func TestLoadSmoothingWindowConcurrentAccess(t *testing.T) {
	var tr LoadSmoothingTracker
	now := time.Unix(30_000*60, 0)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				tr.Add("anthropic", now, 1, 1, 2, 0)
				tr.Sum("anthropic", now)
				tr.Evaluate("anthropic", "deferrable", now)
			}
		}()
	}
	wg.Wait()
	if total, nonCache := tr.Sum("anthropic", now); total != 6_400 || nonCache != 3_200 {
		t.Fatalf("usage = %d/%d", total, nonCache)
	}
}

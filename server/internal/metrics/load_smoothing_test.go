package metrics

import (
	"sync"
	"testing"
	"time"
)

func TestLoadSmoothingWindowAccountingExpiryAndIsolation(t *testing.T) {
	var w loadSmoothingWindow
	now := time.Unix(10_000*60, 0)
	total, nonCache := w.add("google", now, 10, 3, 80, 7)
	if total != 100 || nonCache != 20 {
		t.Fatalf("usage = %d/%d, want 100/20", total, nonCache)
	}
	if got, _ := w.sum("anthropic", now); got != 0 {
		t.Fatalf("other lab total = %d", got)
	}
	if got, _ := w.sum("google", now.Add(59*time.Minute)); got != 100 {
		t.Fatalf("59m total = %d, want 100", got)
	}
	if got, _ := w.sum("google", now.Add(60*time.Minute)); got != 0 {
		t.Fatalf("60m total = %d, want expired", got)
	}
}

func TestLoadSmoothingDecisionBandsHysteresisAndMetrics(t *testing.T) {
	m := NewBusinessMetrics()
	now := time.Unix(20_000*60, 0)
	m.RecordLoadSmoothingUsage("google", now, loadSmoothingCeiling, 0, 0, 0)
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now); got != "would_defer" {
		t.Fatalf("ceiling decision = %s", got)
	}
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now.Add(time.Minute)); got != "would_defer" {
		t.Fatalf("hysteresis decision = %s", got)
	}
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now.Add(60*time.Minute)); got != "would_fill" {
		t.Fatalf("expired window decision = %s", got)
	}
	m.RecordLoadSmoothingUsage("google", now.Add(61*time.Minute), loadSmoothingFloor+loadSmoothingHysteresis, 0, 0, 0)
	if got := m.RecordLoadSmoothingDecision("google", "deferrable", now.Add(61*time.Minute)); got != "in_band" {
		t.Fatalf("recovered band decision = %s, want in_band", got)
	}
	m.RecordLoadSmoothingUsage("openai", now, loadSmoothingFloor-1, 0, 0, 0)
	if got := m.RecordLoadSmoothingDecision("openai", "deferrable", now); got != "would_fill" {
		t.Fatalf("floor decision = %s", got)
	}
	if got := m.RecordLoadSmoothingDecision("openai", "protected", now); got != "protected_bypass" {
		t.Fatalf("protected decision = %s", got)
	}
	families := GatherForTest(t, m)
	if families["multica_load_smoothing_shadow_decision_total"] == nil || families["multica_load_smoothing_trailing_60m_tokens"] == nil {
		t.Fatal("shadow metrics were not registered")
	}
	if got := len(families["multica_load_smoothing_trailing_60m_tokens"].Metric); got != 8 {
		t.Fatalf("prewarmed token series = %d, want 8", got)
	}
	if got := len(families["multica_load_smoothing_shadow_decision_total"].Metric); got != 48 {
		t.Fatalf("prewarmed decision series = %d, want 48", got)
	}
}

func TestLoadSmoothingHysteresisRecoveryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		start  int64
		values []int64
		want   []string
	}{
		{name: "ceiling", start: loadSmoothingCeiling, values: []int64{259_000_000, 241_000_000, 240_000_000}, want: []string{"would_defer", "would_defer", "in_band"}},
		{name: "floor", start: loadSmoothingFloor - 1, values: []int64{141_000_000, 159_000_000, 160_000_000}, want: []string{"would_fill", "would_fill", "in_band"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewBusinessMetrics()
			now := time.Unix(40_000*60, 0)
			m.RecordLoadSmoothingUsage("google", now, tc.start, 0, 0, 0)
			if got := m.RecordLoadSmoothingDecision("google", "deferrable", now); got != tc.want[0] {
				t.Fatalf("initial decision = %s, want %s", got, tc.want[0])
			}
			for i, value := range tc.values {
				at := now.Add(time.Duration(i+1) * time.Hour)
				m.RecordLoadSmoothingUsage("google", at, value, 0, 0, 0)
				if got := m.RecordLoadSmoothingDecision("google", "deferrable", at); got != tc.want[i] {
					t.Fatalf("decision at %d = %s, want %s", value, got, tc.want[i])
				}
			}
		})
	}
}

func TestLoadSmoothingWindowConcurrentAccess(t *testing.T) {
	var w loadSmoothingWindow
	now := time.Unix(30_000*60, 0)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				w.add("anthropic", now, 1, 1, 2, 0)
				w.sum("anthropic", now)
			}
		}()
	}
	wg.Wait()
	if total, nonCache := w.sum("anthropic", now); total != 6_400 || nonCache != 3_200 {
		t.Fatalf("usage = %d/%d", total, nonCache)
	}
}

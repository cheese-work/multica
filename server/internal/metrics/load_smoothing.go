package metrics

import (
	"strings"
	"sync"
	"time"
)

// LoadSmoothingBand defines the per-lab calibrated trailing 60-minute token
// ceiling and floor thresholds (CHE-11903).
type LoadSmoothingBand struct {
	CeilingTotal    int64
	CeilingNonCache int64
	FloorTotal      int64
	FloorNonCache   int64
}

var loadSmoothingBands = [4]LoadSmoothingBand{
	// 0: anthropic
	{CeilingTotal: 60_000_000, CeilingNonCache: 2_500_000, FloorTotal: 20_000_000, FloorNonCache: 1_000_000},
	// 1: openai
	{CeilingTotal: 150_000_000, CeilingNonCache: 10_000_000, FloorTotal: 60_000_000, FloorNonCache: 4_000_000},
	// 2: google
	{CeilingTotal: 260_000_000, CeilingNonCache: 18_000_000, FloorTotal: 120_000_000, FloorNonCache: 8_000_000},
	// 3: other
	{CeilingTotal: 60_000_000, CeilingNonCache: 2_500_000, FloorTotal: 20_000_000, FloorNonCache: 1_000_000},
}

type loadBucket struct {
	minute   int64
	total    int64
	nonCache int64
}

// LoadSmoothingTracker maintains a fixed-size, process-wide per-lab trailing
// 60-minute token window and per-lab hysteresis state without requiring
// Prometheus metrics. Its zero value is ready to use.
//
// Note (CHE-11903/CHE-11904): the window and max_trailing_60m_* rollup peaks are
// tracked per lab across the server process rather than per workspace (intended
// for single-workspace or shared-provider-quota deployments).
type LoadSmoothingTracker struct {
	mu      sync.Mutex
	buckets [4][60]loadBucket
	state   [4]int8
}

// NewLoadSmoothingTracker returns a new per-lab trailing 60-minute tracker.
func NewLoadSmoothingTracker() *LoadSmoothingTracker {
	return &LoadSmoothingTracker{}
}

func loadLab(provider string) int {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if strings.Contains(provider, "anthropic") || strings.Contains(provider, "claude") {
		return 0
	}
	if strings.Contains(provider, "openai") || strings.Contains(provider, "codex") {
		return 1
	}
	if strings.Contains(provider, "google") || strings.Contains(provider, "gemini") || strings.Contains(provider, "agy") || strings.Contains(provider, "antigravity") {
		return 2
	}
	return 3
}

func loadLabName(lab int) string { return [...]string{"anthropic", "openai", "google", "other"}[lab] }

// LoadSmoothingLab returns the normalized lab label used by shadow metrics and rollups.
func LoadSmoothingLab(provider string) string { return loadLabName(loadLab(provider)) }

// LoadSmoothingBandForProvider returns the calibrated ceiling/floor band for provider.
func LoadSmoothingBandForProvider(provider string) LoadSmoothingBand {
	return loadSmoothingBands[loadLab(provider)]
}

// Add records token usage into the provider lab's trailing 60-minute window
// and returns the updated trailing 60-minute (total, nonCache) sums.
func (t *LoadSmoothingTracker) Add(provider string, at time.Time, input, output, cacheRead, cacheWrite int64) (int64, int64) {
	lab := loadLab(provider)
	minute := at.Unix() / 60
	input = max(int64(0), input)
	output = max(int64(0), output)
	cacheRead = max(int64(0), cacheRead)
	cacheWrite = max(int64(0), cacheWrite)

	t.mu.Lock()
	defer t.mu.Unlock()
	bucket := &t.buckets[lab][minute%60]
	if bucket.minute != minute {
		*bucket = loadBucket{minute: minute}
	}
	bucket.total += input + output + cacheRead + cacheWrite
	bucket.nonCache += input + output + cacheWrite
	return t.sumLocked(lab, minute)
}

// Sum returns the trailing 60-minute (total, nonCache) tokens for provider at at.
func (t *LoadSmoothingTracker) Sum(provider string, at time.Time) (int64, int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sumLocked(loadLab(provider), at.Unix()/60)
}

func (t *LoadSmoothingTracker) sumLocked(lab int, minute int64) (int64, int64) {
	var total, nonCache int64
	for i := range t.buckets[lab] {
		b := &t.buckets[lab][i]
		if b.minute < minute-59 || b.minute > minute {
			*b = loadBucket{}
			continue
		}
		total += b.total
		nonCache += b.nonCache
	}
	return total, nonCache
}

// Evaluate computes the per-lab load-smoothing decision and floor deficit at at
// using calibrated per-lab bands and 10% hysteresis on both total and non_cache
// dimensions.
func (t *LoadSmoothingTracker) Evaluate(provider, taskClass string, at time.Time) (decision string, deficit, total, nonCache int64) {
	lab := loadLab(provider)
	band := loadSmoothingBands[lab]
	minute := at.Unix() / 60

	t.mu.Lock()
	defer t.mu.Unlock()
	total, nonCache = t.sumLocked(lab, minute)
	if taskClass == "protected" {
		return "protected_bypass", 0, total, nonCache
	}

	ceilingExitTotal := band.CeilingTotal * 9 / 10
	ceilingExitNonCache := band.CeilingNonCache * 9 / 10
	floorExitTotal := band.FloorTotal * 11 / 10
	floorExitNonCache := band.FloorNonCache * 11 / 10

	if t.state[lab] == 1 {
		if total > ceilingExitTotal || nonCache > ceilingExitNonCache {
			if taskClass == "deferrable" {
				return "would_defer", 0, total, nonCache
			}
			return "in_band", 0, total, nonCache
		}
		t.state[lab] = 0
	} else if t.state[lab] == -1 {
		if total < floorExitTotal && nonCache < floorExitNonCache {
			return "would_fill", max(int64(0), band.FloorTotal-total), total, nonCache
		}
		t.state[lab] = 0
	}

	if total >= band.CeilingTotal || nonCache >= band.CeilingNonCache {
		t.state[lab] = 1
		if taskClass == "deferrable" {
			return "would_defer", 0, total, nonCache
		}
		return "in_band", 0, total, nonCache
	}
	if total < band.FloorTotal && nonCache < band.FloorNonCache {
		t.state[lab] = -1
		return "would_fill", max(int64(0), band.FloorTotal-total), total, nonCache
	}
	return "in_band", 0, total, nonCache
}

// CeilingDeferral evaluates whether provider's lab is above its calibrated
// ceiling at at (using 10% hysteresis on both total and non_cache) and returns
// a bounded one-shot deferral delay: min(15m, max(1m, deficit/R)) where deficit
// is the excess above the 90% hysteresis recovery threshold and R is the lab's
// calibrated hourly ceiling.
func (t *LoadSmoothingTracker) CeilingDeferral(provider string, at time.Time) (above bool, delay time.Duration, total, nonCache int64) {
	lab := loadLab(provider)
	band := loadSmoothingBands[lab]
	minute := at.Unix() / 60

	t.mu.Lock()
	defer t.mu.Unlock()
	total, nonCache = t.sumLocked(lab, minute)

	ceilingExitTotal := band.CeilingTotal * 9 / 10
	ceilingExitNonCache := band.CeilingNonCache * 9 / 10
	if t.state[lab] == 1 {
		if total <= ceilingExitTotal && nonCache <= ceilingExitNonCache {
			t.state[lab] = 0
			return false, 0, total, nonCache
		}
	} else if total >= band.CeilingTotal || nonCache >= band.CeilingNonCache {
		t.state[lab] = 1
	} else {
		return false, 0, total, nonCache
	}

	var maxFrac float64
	if band.CeilingTotal > 0 && total > ceilingExitTotal {
		if f := float64(total-ceilingExitTotal) / float64(band.CeilingTotal); f > maxFrac {
			maxFrac = f
		}
	}
	if band.CeilingNonCache > 0 && nonCache > ceilingExitNonCache {
		if f := float64(nonCache-ceilingExitNonCache) / float64(band.CeilingNonCache); f > maxFrac {
			maxFrac = f
		}
	}
	delay = time.Duration(maxFrac * float64(time.Hour))
	if delay < time.Minute {
		delay = time.Minute
	}
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	return true, delay, total, nonCache
}

func normalizeLoadSmoothingTaskClass(taskClass string) string {
	switch taskClass {
	case "protected", "deferrable":
		return taskClass
	default:
		return "other"
	}
}

// ObserveLoadSmoothingTokens mirrors trailing 60-minute token gauges into Prometheus.
func (m *BusinessMetrics) ObserveLoadSmoothingTokens(lab string, total, nonCache int64) {
	if m == nil {
		return
	}
	m.loadSmoothingTokens.WithLabelValues(lab, "total").Set(float64(total))
	m.loadSmoothingTokens.WithLabelValues(lab, "non_cache").Set(float64(nonCache))
}

// ObserveLoadSmoothingDecision mirrors a shadow decision and trailing gauges into Prometheus.
func (m *BusinessMetrics) ObserveLoadSmoothingDecision(lab, decision, taskClass string, total, nonCache int64) {
	if m == nil {
		return
	}
	taskClass = normalizeLoadSmoothingTaskClass(taskClass)
	m.ObserveLoadSmoothingTokens(lab, total, nonCache)
	m.loadSmoothingDecision.WithLabelValues(lab, decision, taskClass).Inc()
}

func (m *BusinessMetrics) RecordLoadSmoothingUsage(provider string, at time.Time, input, output, cacheRead, cacheWrite int64) {
	if m == nil {
		return
	}
	total, nonCache := m.loadSmoothing.Add(provider, at, input, output, cacheRead, cacheWrite)
	m.ObserveLoadSmoothingTokens(loadLabName(loadLab(provider)), total, nonCache)
}

func (m *BusinessMetrics) RecordLoadSmoothingDecision(provider, taskClass string, at time.Time) string {
	if m == nil {
		return "in_band"
	}
	taskClass = normalizeLoadSmoothingTaskClass(taskClass)
	decision, _, total, nonCache := m.loadSmoothing.Evaluate(provider, taskClass, at)
	m.ObserveLoadSmoothingDecision(loadLabName(loadLab(provider)), decision, taskClass, total, nonCache)
	return decision
}

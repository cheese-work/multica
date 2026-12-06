package metrics

import (
	"strings"
	"sync"
	"time"
)

const (
	loadSmoothingTarget     int64 = 200_000_000
	loadSmoothingCeiling    int64 = 260_000_000
	loadSmoothingFloor      int64 = 140_000_000
	loadSmoothingHysteresis int64 = 20_000_000
)

type loadBucket struct {
	minute   int64
	total    int64
	nonCache int64
}

// Fixed provider arrays bound memory and avoid background expiry work.
type loadSmoothingWindow struct {
	mu      sync.Mutex
	buckets [4][60]loadBucket
	state   [4]int8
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

// LoadSmoothingLab returns the normalized lab label used by shadow metrics.
func LoadSmoothingLab(provider string) string { return loadLabName(loadLab(provider)) }

func (w *loadSmoothingWindow) add(provider string, at time.Time, input, output, cacheRead, cacheWrite int64) (int64, int64) {
	lab := loadLab(provider)
	minute := at.Unix() / 60
	w.mu.Lock()
	defer w.mu.Unlock()
	bucket := &w.buckets[lab][minute%60]
	if bucket.minute != minute {
		*bucket = loadBucket{minute: minute}
	}
	bucket.total += input + output + cacheRead + cacheWrite
	bucket.nonCache += input + output + cacheWrite
	return w.sumLocked(lab, minute)
}

func (w *loadSmoothingWindow) sum(provider string, at time.Time) (int64, int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sumLocked(loadLab(provider), at.Unix()/60)
}

func (w *loadSmoothingWindow) sumLocked(lab int, minute int64) (int64, int64) {
	var total, nonCache int64
	for i := range w.buckets[lab] {
		b := &w.buckets[lab][i]
		if b.minute < minute-59 || b.minute > minute {
			*b = loadBucket{}
			continue
		}
		total += b.total
		nonCache += b.nonCache
	}
	return total, nonCache
}

func (w *loadSmoothingWindow) decision(provider, taskClass string, at time.Time) (string, int64, int64) {
	lab := loadLab(provider)
	minute := at.Unix() / 60
	w.mu.Lock()
	defer w.mu.Unlock()
	total, nonCache := w.sumLocked(lab, minute)
	if taskClass == "protected" {
		return "protected_bypass", total, nonCache
	}
	if w.state[lab] == 1 {
		if total > loadSmoothingCeiling-loadSmoothingHysteresis {
			return "would_defer", total, nonCache
		}
		w.state[lab] = 0
	} else if w.state[lab] == -1 {
		if total < loadSmoothingFloor+loadSmoothingHysteresis {
			return "would_fill", total, nonCache
		}
		w.state[lab] = 0
	}
	if total >= loadSmoothingCeiling {
		w.state[lab] = 1
		return "would_defer", total, nonCache
	}
	if total < loadSmoothingFloor {
		w.state[lab] = -1
		return "would_fill", total, nonCache
	}
	return "in_band", total, nonCache
}

func (m *BusinessMetrics) RecordLoadSmoothingUsage(provider string, at time.Time, input, output, cacheRead, cacheWrite int64) {
	if m == nil {
		return
	}
	total, nonCache := m.loadSmoothing.add(provider, at, input, output, cacheRead, cacheWrite)
	lab := loadLabName(loadLab(provider))
	m.loadSmoothingTokens.WithLabelValues(lab, "total").Set(float64(total))
	m.loadSmoothingTokens.WithLabelValues(lab, "non_cache").Set(float64(nonCache))
}

func (m *BusinessMetrics) RecordLoadSmoothingDecision(provider, taskClass string, at time.Time) string {
	if m == nil {
		return "in_band"
	}
	switch taskClass {
	case "protected", "deferrable":
	default:
		taskClass = "other"
	}
	decision, total, nonCache := m.loadSmoothing.decision(provider, taskClass, at)
	lab := loadLabName(loadLab(provider))
	m.loadSmoothingTokens.WithLabelValues(lab, "total").Set(float64(total))
	m.loadSmoothingTokens.WithLabelValues(lab, "non_cache").Set(float64(nonCache))
	m.loadSmoothingDecision.WithLabelValues(lab, decision, taskClass).Inc()
	return decision
}

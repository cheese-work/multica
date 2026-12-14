package service

import (
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// Characterization tests for pre-breaker incident detection (CHE-12773).
// They pin what the current trip rule does with an incident-shaped timeline
// and with sanitized provider error text. They use only the pure rule and the
// pure classifier: no database, no network, no provider call.

func utc(day, hour, min, sec int) time.Time {
	return time.Date(2026, 12, day, hour, min, sec, 0, time.UTC)
}

// replayFirstTrip feeds failures one at a time, the way recordProviderServerFailure
// evaluates the rule on each persisted failure, and returns the first failure
// time at which the breaker would open.
func replayFirstTrip(failures, successes []time.Time) (time.Time, bool) {
	for i, at := range failures {
		if shouldTrip(failures[:i+1], successes, at) {
			return at, true
		}
	}
	return time.Time{}, false
}

// TestProviderBreakerReplayGeminiAccountPoolOutage replays the persisted
// provider_server_error timestamps of a Dec 2026 Gemini outage (all
// failures of the google-model agents, UTC, in completion order) with the last
// healthy google completion at 14:59:54.
func TestProviderBreakerReplayGeminiAccountPoolOutage(t *testing.T) {
	failures := []time.Time{
		utc(13, 16, 22, 55), // direct run, attempt 1
		utc(13, 16, 23, 24), // chat run (same 30 s burst: one signal)
		utc(13, 16, 24, 19), // chat run, attempt 2 (signal 2)
		utc(13, 16, 24, 23), // chat run
		utc(13, 16, 24, 44), // chat run
		utc(13, 16, 27, 36), // direct run, attempt 2 (signal 3)
	}
	successes := []time.Time{utc(13, 14, 59, 54)}

	tripAt, tripped := replayFirstTrip(failures, successes)
	if !tripped || !tripAt.Equal(utc(13, 16, 27, 36)) {
		t.Fatalf("first trip = %v (tripped=%v), want 16:27:36 UTC", tripAt, tripped)
	}

	// Latency from the first PERSISTED failure is inside 300 s ...
	if got := tripAt.Sub(failures[0]); got != 281*time.Second {
		t.Fatalf("trip - first persisted failure = %v, want 281s", got)
	}
	// ... but the first affected run was dispatched at 16:15:44, so measured
	// from the earliest observed provider impact it is far outside 300 s.
	firstImpact := utc(13, 16, 15, 44)
	if got := tripAt.Sub(firstImpact); got != 712*time.Second {
		t.Fatalf("trip - first affected dispatch = %v, want 712s", got)
	}
	if tripAt.Sub(firstImpact) <= 300*time.Second {
		t.Fatal("detection from first affected dispatch is expected to exceed 300s on this incident")
	}

	// The second signal alone must not have tripped it.
	if shouldTrip(failures[:4], successes, failures[3]) {
		t.Fatal("two distinct signals must not trip")
	}
}

// TestProviderBreakerLatencyFloorAfterFirstFailure: even when every run fails
// at the same moment, trip needs three signals, each at least Burst after the
// first, so the earliest possible trip is first failure + 2*Burst. Persisted
// failure time itself lags provider loss by the run's own retry time.
func TestProviderBreakerLatencyFloorAfterFirstFailure(t *testing.T) {
	t0 := utc(13, 16, 0, 0)
	rule := defaultProviderBreakerTripRule
	floor := 2 * rule.Burst
	signals := []time.Time{t0, t0.Add(rule.Burst), t0.Add(floor)}
	if _, ok := replayFirstTrip(signals[:2], nil); ok {
		t.Fatal("two signals must not trip")
	}
	got, ok := replayFirstTrip(signals, nil)
	if !ok || got.Sub(t0) != floor {
		t.Fatalf("floor trip = %v ok=%v, want %v after first failure", got.Sub(t0), ok, floor)
	}
	// 29 s apart collapses into one signal.
	if _, ok := replayFirstTrip([]time.Time{t0, t0.Add(29 * time.Second), t0.Add(58 * time.Second)}, nil); ok {
		t.Fatal("failures closer than the burst window must not count as distinct signals")
	}
}

// TestProviderBreakerSparseTrafficNeverTrips: with failures spaced wider than
// Window/(Threshold-1) the first signal ages out before the third arrives, so
// a real but slow outage is never detected.
func TestProviderBreakerSparseTrafficNeverTrips(t *testing.T) {
	rule := defaultProviderBreakerTripRule
	limit := rule.Window / time.Duration(rule.Threshold-1) // 150 s
	t0 := utc(13, 16, 0, 0)
	var slow []time.Time
	for i := 0; i < 12; i++ {
		slow = append(slow, t0.Add(time.Duration(i)*(limit+time.Second)))
	}
	if at, ok := replayFirstTrip(slow, nil); ok {
		t.Fatalf("12 total-outage failures %v apart tripped at %v; sparse traffic should never trip", limit+time.Second, at)
	}
	var fast []time.Time
	for i := 0; i < 3; i++ {
		fast = append(fast, t0.Add(time.Duration(i)*limit))
	}
	if _, ok := replayFirstTrip(fast, nil); !ok {
		t.Fatalf("failures exactly %v apart must trip", limit)
	}
}

// TestProviderBreakerSingleAmbiguousFailureDoesNotTrip covers the "one 503
// must not disable healthy accounts" requirement for the rule itself.
func TestProviderBreakerSingleAmbiguousFailureDoesNotTrip(t *testing.T) {
	now := utc(13, 16, 0, 0)
	if shouldTrip([]time.Time{now}, nil, now) {
		t.Fatal("one failure tripped")
	}
	// Concurrent failures inside one burst window are one signal for the
	// total-outage rule: 9 of them, with no success at all, do not trip.
	burst := func(n int) []time.Time {
		var out []time.Time
		for i := 0; i < n; i++ {
			out = append(out, now.Add(time.Duration(i)*time.Second))
		}
		return out
	}
	if b := burst(9); shouldTrip(b, nil, b[len(b)-1]) {
		t.Fatal("9 failures inside one burst window tripped")
	}
}

// TestProviderBreakerRatioRuleTripsOnTenFailuresWithoutHealthyTraffic pins a
// gap: the ratio rule counts failures only, so RatioMinOutcome (10) failures
// inside 60 s trip the provider-wide breaker even with zero completed tasks.
// One failing model or account that fans out 10 failures (queued chat
// retries, an autopilot burst) opens the vendor breaker for every agent of
// that vendor. The comment on providerBreakerRatioWindow says the rule applies
// "when healthy traffic flows"; the code does not require that.
func TestProviderBreakerRatioRuleTripsOnTenFailuresWithoutHealthyTraffic(t *testing.T) {
	now := utc(13, 16, 0, 0)
	var ten []time.Time
	for i := 0; i < 10; i++ {
		ten = append(ten, now.Add(time.Duration(i)*time.Second))
	}
	if !shouldTrip(ten, nil, ten[len(ten)-1]) {
		t.Fatal("10 failures in 10 s with no successes no longer trip: update the CHE-12773 finding")
	}
}

// TestProviderBreakerPartialFailureAmidHealthyTraffic: one failing account
// among healthy ones (successes interleaved) neither trips the total-outage
// rule nor reaches the ratio rule's 10-outcome floor in a minute.
func TestProviderBreakerPartialFailureAmidHealthyTraffic(t *testing.T) {
	t0 := utc(13, 16, 0, 0)
	var failures, successes []time.Time
	for i := 0; i < 6; i++ {
		failures = append(failures, t0.Add(time.Duration(i)*45*time.Second))
		successes = append(successes, t0.Add(time.Duration(i)*45*time.Second+20*time.Second))
	}
	if at, ok := replayFirstTrip(failures, successes); ok {
		t.Fatalf("interleaved failures and successes tripped at %v", at)
	}
}

// TestProviderBreakerNoTrafficHasNoEvaluation: with no persisted failure the
// rule has nothing to evaluate and the clock alone never trips it.
func TestProviderBreakerNoTrafficHasNoEvaluation(t *testing.T) {
	if shouldTrip(nil, nil, utc(13, 16, 0, 0)) || shouldTrip(nil, nil, utc(14, 16, 0, 0)) {
		t.Fatal("empty evidence tripped")
	}
	// Old failures age out: three signals a day ago do not trip now.
	old := []time.Time{utc(12, 16, 0, 0), utc(12, 16, 1, 0), utc(12, 16, 2, 0)}
	if shouldTrip(old, nil, utc(13, 16, 0, 0)) {
		t.Fatal("expired failures tripped")
	}
}

// TestProviderFailureSignalClassification pins which sanitized error texts
// become the reason that feeds the breaker. Only agent_error.provider_server_error
// reaches recordProviderServerFailure (task.go: FailTask); quota and rate-limit
// reasons never do.
func TestProviderFailureSignalClassification(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want taskfailure.Reason
	}{
		{"gemini 503 no accounts (overnight shape)", `agent executor error: generating and executing: Error 503, Message: No available Gemini accounts: no available accounts, Status: INTERNAL, Details: []`, taskfailure.ReasonAgentProviderServerError},
		{"generic 503 unavailable", `Error 503, Message: The service is currently unavailable, Status: UNAVAILABLE`, taskfailure.ReasonAgentProviderServerError},
		{"429 resource exhausted maps to quota, not capacity", `Error 429, Message: Resource has been exhausted (e.g. check quota), Status: RESOURCE_EXHAUSTED`, taskfailure.ReasonAgentProviderQuotaLimit},
		{"pre-start sandbox refusal (negative control)", `sandbox: enforcement on supports only claude and codex runs (provider "antigravity")`, taskfailure.ReasonAgentUnknown},
		{"429 rate limited", `HTTP 429 Too Many Requests: rate limit reached`, taskfailure.ReasonAgentProviderCapacityOrRateLimit},
		{"402 insufficient balance", `HTTP 402: insufficient_balance`, taskfailure.ReasonAgentProviderQuotaLimit},
		{"monthly usage limit", `You have reached your monthly usage limit`, taskfailure.ReasonAgentProviderQuotaLimit},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := taskfailure.Classify(c.raw)
			t.Logf("Classify(%q) = %s", c.raw, got)
			if got != c.want {
				t.Fatalf("Classify = %s, want %s", got, c.want)
			}
			feedsBreaker := got == taskfailure.ReasonAgentProviderServerError
			if wantFeeds := c.want == taskfailure.ReasonAgentProviderServerError; feedsBreaker != wantFeeds {
				t.Fatalf("feedsBreaker = %v", feedsBreaker)
			}
		})
	}
}

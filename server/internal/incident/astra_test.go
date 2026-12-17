package incident

import (
	"testing"
	"time"
)

// The 15 Dec 2026 Astra errors (CHE-13091). Reconnect timeouts name no cause; the gateway 429s
// and the genuine quota hold do, so the classes stay apart.
const (
	astraReconnect = "codex app-server no progress timeout after 2m0s: Codex kept reconnecting to the model server"
	astraPool429   = "429 Too Many Requests: all accounts rate-limited"
	astraQuota429  = "429 The usage limit has been reached"
	astraOverload  = "stream disconnected: servers currently overloaded"
)

func TestClassifyAstraErrors(t *testing.T) {
	for want, msg := range map[string]string{
		ClassReconnect: astraReconnect, ClassRateLimit: astraPool429, ClassQuota: astraQuota429, ClassStream: astraOverload,
	} {
		if got := Classify(msg); got != want {
			t.Errorf("Classify(%q) = %q, want %q", msg, got, want)
		}
	}
	if Classify(astraPool429) == Classify(astraQuota429) {
		t.Error("pool-collapse 429 and genuine quota 429 must stay distinct")
	}
}

// Replay of the Astra day: reviewers and authors fail on one lab. Detection opens separate incidents for
// the reconnect timeouts, the pool 429s and the quota hold. Author work moves to the other lab, reviews
// wait, and a lane that has not shown a success is not retried at close.
func TestReplay15DecAstra(t *testing.T) {
	var runs []FailedRun
	add := func(id, issue, agent string, min int, msg string) {
		runs = append(runs, run(id, issue, agent, min, msg))
	}
	for i, issue := range []string{"i1", "i2", "i3", "i4"} {
		add("rc"+issue, issue, "e5-reviewer", i, astraReconnect)
	}
	add("rca", "i2", "astra", 4, astraReconnect) // the author's own reconnect failure
	add("p1", "i5", "astra", 5, astraPool429)
	add("p2", "i6", "astra", 6, astraPool429)
	add("p3", "i7", "terra", 7, astraPool429)
	add("q1", "i8", "astra", 8, astraQuota429)
	add("q2", "i9", "astra", 9, astraQuota429)
	add("q3", "i10", "terra", 10, astraQuota429)

	got := map[string]Incident{}
	for _, in := range Detect(runs, t0.Add(15*time.Minute)) {
		got[in.Class] = in
	}
	for _, class := range []string{ClassReconnect, ClassRateLimit, ClassQuota} {
		if _, ok := got[class]; !ok {
			t.Fatalf("class %s did not open an incident: %v", class, got)
		}
	}
	if len(got) != 3 || len(got[ClassReconnect].Runs) != 5 || len(got[ClassRateLimit].Runs) != 3 || len(got[ClassQuota].Runs) != 3 {
		t.Fatalf("classes are mixed: %+v", got)
	}

	in := got[ClassReconnect] // the detector's own result goes into planning, agents included
	plan := PlanReroute([]Work{
		{IssueID: "i1", AgentID: "e5-reviewer", Role: RoleReview, Status: "agent_review", Queued: true, TaskID: "t1"},
		{IssueID: "i2", AgentID: "astra", Role: RoleAuthor, Status: "in_progress", Queued: false},
	}, []Candidate{cand("astra", "openai", 2), cand("e5-reviewer", "openai", 2), cand("claude-1", "anthropic", 2)}, in, []string{"openai"})
	if m := moveTargets(plan); len(m) != 1 || m["i2"] != "claude-1" {
		t.Errorf("author work must move to the other lab, got %v", m)
	}
	if r := waitReasons(plan); r["i1"] != WaitReviewKept || len(r) != 1 {
		t.Errorf("the review must stay queued, got %v", r)
	}

	// A quiet but unrecovered lane: no successful run on it since the failures, so no retry.
	key := RecoveryKey(ClassReconnect, "astra", "codex", "gpt-6.3-astra")
	quiet := FailedWork{RunID: "rca", IssueID: "i2", AgentID: "astra", RecoveryKey: key, IssueOpen: true, StillAssigned: true, Latest: true}
	if p := PlanRetry([]FailedWork{quiet}, map[string]bool{RecoveryKey(ClassReconnect, "sol", "codex", "gpt-6.1-sol"): true}); len(p.Retry) != 0 || p.Skip[0].Reason != SkipUnrecovered {
		t.Errorf("a Sol success must not release an Astra failure: %+v", p)
	}
	if p := PlanRetry([]FailedWork{quiet}, map[string]bool{key: true}); len(p.Retry) != 1 {
		t.Errorf("a recovered lane is retried once: %+v", p)
	}
}

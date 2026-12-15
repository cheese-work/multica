package incident

import (
	"reflect"
	"strings"
	"testing"
)

func fw(run, issue, agent string) FailedWork {
	return FailedWork{RunID: run, IssueID: issue, AgentID: agent, RecoveryKey: "codex|lane-" + agent, IssueOpen: true, StillAssigned: true, Latest: true}
}

func allRecovered(runs ...FailedWork) map[string]bool {
	out := map[string]bool{}
	for _, r := range runs {
		out[r.RecoveryKey] = true
	}
	return out
}

func TestPlanRetry(t *testing.T) {
	retried, closed, moved, old, busy := fw("r1", "i1", "a"), fw("r2", "i2", "a"), fw("r3", "i3", "a"), fw("r4", "i4", "a"), fw("r5", "i5", "a")
	retried.Retried = true
	closed.IssueOpen = false
	moved.StillAssigned = false
	old.Latest = false
	busy.Busy = true
	// A native retry queued after the failed run is both newer and busy: busy is the reason given.
	native := fw("r8", "i8", "a")
	native.Latest, native.Busy = false, true
	ok := fw("r6", "i6", "b")
	dupe := fw("r7", "i6", "b")
	runs := []FailedWork{retried, closed, moved, old, busy, native, ok, dupe}
	plan := PlanRetry(runs, allRecovered(runs...))
	if len(plan.Retry) != 1 || plan.Retry[0].RunID != "r6" {
		t.Fatalf("retry = %+v, want only r6", plan.Retry)
	}
	reasons := map[string]string{}
	for _, s := range plan.Skip {
		reasons[s.RunID] = s.Reason
	}
	want := map[string]string{"r1": SkipRetried, "r2": SkipIssueClosed, "r3": SkipMoved, "r4": SkipSuperseded, "r5": SkipBusy, "r8": SkipBusy, "r7": SkipSuperseded}
	if !reflect.DeepEqual(reasons, want) {
		t.Errorf("skips = %v, want %v", reasons, want)
	}
}

// Quiet is not recovered: every class needs a successful run on the lane after the failure.
func TestPlanRetryNeedsVerifiedRecovery(t *testing.T) {
	runs := []FailedWork{fw("r1", "i1", "a"), fw("r2", "i2", "b")}
	plan := PlanRetry(runs, map[string]bool{"codex|lane-b": true})
	if len(plan.Retry) != 1 || plan.Retry[0].RunID != "r2" {
		t.Errorf("retry = %+v, want only the recovered lane's run", plan.Retry)
	}
	if len(plan.Skip) != 1 || plan.Skip[0].RunID != "r1" || plan.Skip[0].Reason != SkipUnrecovered {
		t.Errorf("skip = %+v, want the unrecovered lane", plan.Skip)
	}
	if plan := PlanRetry(runs, nil); len(plan.Retry) != 0 {
		t.Errorf("nothing recovered, nothing retried, got %+v", plan.Retry)
	}
}

func TestRetryReportStatesCommittedOutcomes(t *testing.T) {
	a, b, c := fw("r1", "i1", "a"), fw("r2", "i2", "a"), fw("r3", "i3", "a")
	got := RetryReport(RetryOutcome{Started: []FailedWork{a}, Yielded: []FailedWork{b}, Failed: []string{"i3 run r3: provider is held"}, Skipped: []Skip{{FailedWork: c, Reason: SkipUnrecovered}}})
	for _, want := range []string{"Retried: 1.", "run r1 started again once", "run r2 not started", "not started: i3 run r3", "Not retried: 1.", SkipUnrecovered} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "run r2 started") || strings.Contains(got, "run r3 started") {
		t.Errorf("report claims a run started that did not:\n%s", got)
	}
}

func TestPlanRetrySkipsARunThatRecordedNoModel(t *testing.T) {
	r := fw("r1", "i1", "a")
	r.RecoveryKey = RecoveryKey(ClassConcurrency, "a", "codex", "")
	plan := PlanRetry([]FailedWork{r}, map[string]bool{"": true, "codex|": true})
	if len(plan.Retry) != 0 || plan.Skip[0].Reason != SkipNoModel {
		t.Fatalf("a run with no recorded model cannot be matched to a recovery: %+v", plan)
	}
}

// The key comes from the provider and model recorded on the runs. After a preset change the agent that
// failed on Astra runs Sol, and a Sol success must not release the Astra failure.
func TestRecoveryKeyKeepsModelsApart(t *testing.T) {
	astra := RecoveryKey(ClassReconnect, "x", "codex", "astra")
	sol := RecoveryKey(ClassReconnect, "y", "codex", "sol")
	if astra == sol {
		t.Fatal("two models share a recovery key")
	}
	run := fw("r1", "i1", "x")
	run.RecoveryKey = astra
	if p := PlanRetry([]FailedWork{run}, map[string]bool{sol: true}); len(p.Retry) != 0 {
		t.Fatalf("a Sol success released an Astra failure: %+v", p)
	}
	if p := PlanRetry([]FailedWork{run}, map[string]bool{astra: true}); len(p.Retry) != 1 {
		t.Fatalf("an Astra success must release it: %+v", p)
	}
	// Quota and auth belong to one agent's credential: another agent's success on the same model is not evidence.
	if RecoveryKey(ClassQuota, "x", "codex", "astra") == RecoveryKey(ClassQuota, "y", "codex", "astra") {
		t.Error("a quota failure shares recovery evidence across agents")
	}
	if RecoveryKey(ClassAuth, "x", "codex", "astra") == RecoveryKey(ClassReconnect, "x", "codex", "astra") {
		t.Error("an auth failure shares a key with a lane-level class")
	}
}

func TestRetryOutcomeMergeKeepsCommittedResults(t *testing.T) {
	first := RetryOutcome{Started: []FailedWork{fw("r1", "i1", "a")}, Skipped: []Skip{{FailedWork: fw("r9", "i9", "a"), Reason: SkipBusy}}}
	next := RetryOutcome{Started: []FailedWork{fw("r2", "i2", "a")}, Failed: []string{"i3: no"}, Done: true}
	got := first.Merge(next)
	if len(got.Started) != 2 || len(got.Failed) != 1 || len(got.Skipped) != 0 || !got.Done {
		t.Fatalf("merge lost or kept the wrong results: %+v", got)
	}
}

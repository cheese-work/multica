package incident

import (
	"reflect"
	"testing"
)

func fw(run, issue, agent string) FailedWork {
	return FailedWork{RunID: run, IssueID: issue, AgentID: agent, IssueOpen: true, StillAssigned: true, Latest: true}
}

func TestPlanRetry(t *testing.T) {
	retried, closed, moved, old, busy := fw("r1", "i1", "a"), fw("r2", "i2", "a"), fw("r3", "i3", "a"), fw("r4", "i4", "a"), fw("r5", "i5", "a")
	retried.Retried = true
	closed.IssueOpen = false
	moved.StillAssigned = false
	old.Latest = false
	busy.Busy = true
	ok := fw("r6", "i6", "b")
	dupe := fw("r7", "i6", "b")
	plan := PlanRetry(ClassConcurrency, []FailedWork{retried, closed, moved, old, busy, ok, dupe}, nil)
	if len(plan.Retry) != 1 || plan.Retry[0].RunID != "r6" {
		t.Fatalf("retry = %+v, want only r6", plan.Retry)
	}
	reasons := map[string]string{}
	for _, s := range plan.Skip {
		reasons[s.RunID] = s.Reason
	}
	want := map[string]string{"r1": SkipRetried, "r2": SkipIssueClosed, "r3": SkipMoved, "r4": SkipSuperseded, "r5": SkipBusy, "r7": SkipSuperseded}
	if !reflect.DeepEqual(reasons, want) {
		t.Errorf("skips = %v, want %v", reasons, want)
	}
}

// Quota and auth failures are holds: no retry until the agent shows a success.
func TestPlanRetryKeepsQuotaAndAuthHolds(t *testing.T) {
	runs := []FailedWork{fw("r1", "i1", "a"), fw("r2", "i2", "b")}
	for _, class := range []string{ClassQuota, ClassAuth} {
		plan := PlanRetry(class, runs, map[string]bool{"b": true})
		if len(plan.Retry) != 1 || plan.Retry[0].RunID != "r2" {
			t.Errorf("%s: retry = %+v, want only the recovered agent's run", class, plan.Retry)
		}
		if len(plan.Skip) != 1 || plan.Skip[0].Reason != SkipHold {
			t.Errorf("%s: skip = %+v, want the hold", class, plan.Skip)
		}
	}
	for _, class := range []string{ClassConcurrency, ClassRateLimit, ClassStream} {
		if plan := PlanRetry(class, runs, nil); len(plan.Retry) != 2 {
			t.Errorf("%s: want both runs retried after the quiet window, got %+v", class, plan)
		}
	}
}

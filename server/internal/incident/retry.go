package incident

import "time"

// Reasons a failed run is not retried when its incident closes.
const (
	SkipRetried     = "already retried once by this incident"
	SkipIssueClosed = "issue is closed"
	SkipMoved       = "issue is no longer assigned to this agent"
	SkipSuperseded  = "a newer run exists for this agent on the issue"
	SkipBusy        = "a native retry, hold or run already exists for this agent on the issue"
	SkipHold        = "quota or auth failure: held until the agent shows a successful run"
)

// holdClasses are failures that waiting does not fix. They are retried only
// after the agent shows a successful run later than its last failure.
var holdClasses = map[string]bool{ClassQuota: true, ClassAuth: true}

// FailedWork is a failed run of the incident class with the state of its issue
// read when the incident closes.
type FailedWork struct {
	RunID, IssueID, AgentID string
	FailedAt                time.Time
	IssueOpen               bool
	// StillAssigned: the issue is still assigned to AgentID, so the work was not moved.
	StillAssigned bool
	// Latest: this run is the newest task of the agent on the issue.
	Latest bool
	// Busy: the agent already has a queued, deferred, dispatched or running task
	// on the issue. That is a native retry, a provider hold or a reroute.
	Busy bool
	// Retried: an earlier close of this incident already retried the run.
	Retried bool
}

type Skip struct {
	FailedWork
	Reason string
}

type RetryPlan struct {
	Retry []FailedWork
	Skip  []Skip
}

// PlanRetry picks the failed runs to start again once, when the incident of
// class closes. A close means 30 minutes without a new failure of the class. A
// run that a native retry, hold or reroute already owns is never started a
// second time. recovered lists agents with a successful run after their last
// failure of the class.
func PlanRetry(class string, runs []FailedWork, recovered map[string]bool) RetryPlan {
	var plan RetryPlan
	seen := map[string]bool{}
	for _, r := range runs {
		reason := ""
		switch {
		case r.Retried:
			reason = SkipRetried
		case !r.IssueOpen:
			reason = SkipIssueClosed
		case !r.StillAssigned:
			reason = SkipMoved
		case !r.Latest:
			reason = SkipSuperseded
		case r.Busy:
			reason = SkipBusy
		case holdClasses[class] && !recovered[r.AgentID]:
			reason = SkipHold
		case seen[r.IssueID+"/"+r.AgentID]:
			reason = SkipSuperseded
		}
		if reason != "" {
			plan.Skip = append(plan.Skip, Skip{FailedWork: r, Reason: reason})
			continue
		}
		seen[r.IssueID+"/"+r.AgentID] = true
		plan.Retry = append(plan.Retry, r)
	}
	return plan
}

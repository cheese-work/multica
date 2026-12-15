package incident

import "time"

// Reasons a failed run is not retried when its incident closes.
const (
	SkipRetried     = "already retried once by this incident"
	SkipIssueClosed = "issue is closed"
	SkipMoved       = "issue is no longer assigned to this agent"
	SkipSuperseded  = "a newer run exists for this agent on the issue"
	SkipBusy        = "a native retry, hold or run already exists for this agent on the issue"
	SkipUnrecovered = "no successful run on the same provider and model since the failure"
	SkipNoModel     = "the run failed before launch and recorded no model, so no recovery can be matched to it; rerun it by hand"
)

// FailedWork is a failed run of the incident class with the state of its issue
// read when the incident closes.
type FailedWork struct {
	RunID, IssueID, AgentID string
	// RecoveryKey names the evidence that releases the run (see RecoveryKey). "" means the failed run
	// recorded no model.
	RecoveryKey string
	FailedAt    time.Time
	IssueOpen   bool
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

// PlanRetry picks the failed runs to start again once, when the incident of any
// class closes. A close means 30 minutes without a new failure of the class, which
// is quiet, not recovered: a lane that nobody used is quiet too. So every run also
// needs a verified recovery, a successful model run recorded on the same provider and
// model after the last failure there (RecoveryKey). A run that a native retry, hold or
// reroute already owns is never started a second time. recovered is keyed by RecoveryKey.
func PlanRetry(runs []FailedWork, recovered map[string]bool) RetryPlan {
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
		case r.Busy:
			reason = SkipBusy
		case !r.Latest:
			reason = SkipSuperseded
		case r.RecoveryKey == "":
			reason = SkipNoModel
		case !recovered[r.RecoveryKey]:
			reason = SkipUnrecovered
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

// holdClasses are failures that a wait does not fix and that belong to one agent's credential or account.
var holdClasses = map[string]bool{ClassQuota: true, ClassAuth: true}

// RecoveryKey is the key of the evidence that releases a failed run. provider and model are the ones recorded
// on the run (the runtime that ran it and the model the daemon applied), never the agent's current settings, so
// a preset change cannot turn another model's success into this run's recovery. A quota or auth failure also
// names the agent: it needs that agent's own success. It returns "" when the run recorded no model.
func RecoveryKey(class, agentID, provider, model string) string {
	if model == "" {
		return ""
	}
	key := provider + "|" + model
	if holdClasses[class] {
		key = agentID + "|" + key
	}
	return key
}

// Package dispatch holds the canonical, cross-layer vocabulary for execution
// admission outcomes (MUL-4525). It is a leaf package (no internal deps) so both
// the service layer — which MAKES the admission/skip decision and therefore owns
// the reason at its source — and the handler layer — which serializes it to the
// wire — share one enum and can never drift.
//
// A ReasonCode is decided at the branch that blocks/skips a run and carried
// through to the response verbatim; it is never reverse-engineered from a
// human-readable failure string. Codes are stable, localizable by clients, and
// enumeration-safe: a code never reveals whether a private agent exists, its
// name, or its owner.
package dispatch

// ReasonCode is a stable, client-localizable admission/dispatch reason.
type ReasonCode string

const (
	ReasonProjectInactive ReasonCode = "project_inactive"
	// ReasonQueued / ReasonCoalesced / ReasonDeferred are the success-path codes.
	ReasonQueued    ReasonCode = "queued"
	ReasonCoalesced ReasonCode = "coalesced"
	ReasonDeferred  ReasonCode = "deferred"
	// ReasonRunSuppressed: an issue write would have started a run, and the
	// caller's suppress_run (the CLI's --no-start) held it back. Kept apart from
	// deferred, which backlog parking also reports, so a client can tell a run
	// the caller declined from one that was never on the table.
	ReasonRunSuppressed ReasonCode = "run_suppressed"
	// ReasonSteered: the comment went into the target's running turn.
	ReasonSteered ReasonCode = "steered"

	// ReasonInvocationNotAllowed: the acting principal may not trigger this
	// target under the invocation-permission model. Deliberately generic — it
	// does not distinguish "target is private" from "target does not exist".
	ReasonInvocationNotAllowed ReasonCode = "invocation_not_allowed"
	// ReasonTargetUnavailable: the target cannot run (archived agent, deleted /
	// archived squad, unresolvable leader, or no assignee).
	ReasonTargetUnavailable ReasonCode = "target_unavailable"
	// ReasonRuntimeOffline: the target is permitted and bound to a runtime, but
	// that runtime is not online at dispatch time. The task is not lost — the
	// user's fix is to bring the machine back, and queued work waits for it.
	ReasonRuntimeOffline ReasonCode = "runtime_offline"
	// ReasonRuntimeUnusable: the target is bound to a runtime whose machine is
	// reachable, but whose agent CLI cannot be executed there — the npm
	// placeholder stub left behind when a package's postinstall was blocked is
	// the case in the field (MUL-6164). Distinct from runtime_offline for the
	// same reason agent_runtime_required is: waiting changes nothing here. The
	// machine is already on, and the fix is a command the user runs on it, which
	// the daemon reports with this verdict so clients can show it.
	ReasonRuntimeUnusable ReasonCode = "runtime_unusable"
	// ReasonRuntimeAccessDenied: the target is permitted, but its agent owner
	// cannot execute it on the private runtime selected for the task. This is
	// distinct from invocation_not_allowed: the caller may invoke the agent,
	// while the runtime/agent ownership binding still prevents execution.
	ReasonRuntimeAccessDenied ReasonCode = "runtime_access_denied"
	// ReasonRuntimeProfileMissing: the target is bound to a reachable runtime
	// whose agent CLI runs fine, but a runtime profile that CLI needs in order
	// to speak Multica's protocol is not installed on that machine — DeepSeek
	// Harness, whose `multica` profile supplies the `--stdio` protocol, is the
	// case in the field. Blocked for the same reason as runtime_unusable
	// (MUL-6164): the machine is already on and waiting changes nothing. Kept
	// APART from runtime_unusable because the repair is different in kind — the
	// CLI is not broken and reinstalling it fixes nothing, so copy that says
	// "reinstall the CLI" sends the user to the wrong place entirely.
	ReasonRuntimeProfileMissing ReasonCode = "runtime_profile_missing"
	// ReasonAgentRuntimeRequired: the target is permitted but bound to no
	// runtime at all (agent.runtime_id IS NULL), which is where an agent lands
	// when its runtime is deleted (MUL-5559). Distinct from runtime_offline on
	// purpose: there is no machine to bring back, nothing will ever claim work
	// for this agent, and the only fix is binding it to a runtime. Clients that
	// collapse the two send the user looking for an offline computer that does
	// not exist.
	ReasonAgentRuntimeRequired ReasonCode = "agent_runtime_required"
	// ReasonAttributionBlocked: a fail-closed workspace could not resolve a
	// responsible human for the run, so it was refused.
	ReasonAttributionBlocked ReasonCode = "attribution_blocked"
	// ReasonAlreadyActive: a run is already active/pending for this target and
	// this trigger did not coalesce.
	ReasonAlreadyActive ReasonCode = "already_active"
	// ReasonSelfTriggerSuppressed: the target was intentionally not (re-)triggered
	// because doing so would be a self-trigger the guard suppresses, and no active
	// run remains to cover it — e.g. a squad leader's own @mention of its squad
	// whose latest task is already terminal. Not a permission block, but NOT
	// success: nothing new runs. (Named to avoid implying the NEW comment was
	// already processed.)
	ReasonSelfTriggerSuppressed ReasonCode = "self_trigger_suppressed"
	// ReasonIssueInTriage: the issue is waiting in Triage, which has no executor
	// to act on (MUL-7189 §2.3). Returned when a trigger would have had to
	// derive one from the issue — running its assignee again, or asking it to
	// perform an action. An @mention is not refused: naming an agent by hand is
	// a conversation, and it dispatches normally.
	//
	// It is a property of the ISSUE, not of the target, so it is
	// enumeration-safe by construction: every target on the same issue gets the
	// same code, and the caller already sees the issue. Nothing is queued and
	// nothing is pending — the trigger is answered by accepting the issue out of
	// Triage, not by waiting.
	ReasonIssueInTriage ReasonCode = "issue_in_triage"
	// ReasonIntakeHold: the workspace's intake_hold setting holds the issue in
	// backlog (CHE-6911), so no run derived from it starts. A property of the
	// ISSUE, enumeration-safe like ReasonIssueInTriage. A member naming an agent
	// by hand, or a person's release of the issue, runs again.
	ReasonIntakeHold ReasonCode = "intake_hold"
	// ReasonIssueHasBlockers: the issue waits for unfinished blockers (CHE-12102),
	// so no run derived from it starts. A property of the ISSUE, enumeration-safe
	// like ReasonIssueInTriage; it ends when the blockers end, or a member names
	// an agent by hand.
	ReasonIssueHasBlockers ReasonCode = "issue_has_blockers"
	// ReasonRunBudgetExhausted: the issue used the run budget its workflow
	// allows (CHE-2152), so no run derived from it starts. A property of the
	// issue like ReasonIssueInTriage; a person unblocking the issue, or
	// naming an agent by hand, runs again.
	ReasonRunBudgetExhausted ReasonCode = "run_budget_exhausted"
	// ReasonStageQueueFull: the PR's bottleneck stage (cross-lab review, device
	// lane or browser lane) already runs its capacity of PRs (CHE-3611). The PR
	// is listed as queued and runs when a slot frees; nothing is lost. A property
	// of the stage, not of the target, so it is enumeration-safe.
	ReasonStageQueueFull ReasonCode = "stage_queue_full"
	// ReasonReviewHeadAnswered: the reviewer agent already posted a verdict,
	// BLOCKED or NOT-RUN for the PR head the run would review (CHE-4649), so no
	// run starts. A property of the issue and its head; a new head runs again.
	ReasonReviewHeadAnswered ReasonCode = "review_head_answered"
	// ReasonAgentPaused: the target agent is paused (CHE-5066), so no run is
	// queued for it. A property of the agent; pick another agent by role.
	ReasonAgentPaused ReasonCode = "agent_paused"
	// ReasonAdmissionDeferred: the reviewer run was held back because the PR
	// head is not admissible (CHE-4650): an admission check is failing, pending
	// or missing, or the PR has a merge conflict. The deferral is on record for
	// 24 h. A property of the PR, not of the target, so it is enumeration-safe.
	ReasonAdmissionDeferred ReasonCode = "admission_deferred"
	// ReasonProjectAccessBlocked: the issue is in a private project that the
	// run's member or the agent's owner cannot access (MUL-8472). The caller
	// already sees the issue, so the code reveals nothing new about it.
	ReasonProjectAccessBlocked ReasonCode = "project_access_blocked"
	// ReasonQuotaExceeded is a policy-neutral refusal for an exhausted
	// Cloud-provided autopilot interval.
	ReasonQuotaExceeded ReasonCode = "quota_exceeded"
	// ReasonProviderFailureCooldown means a recurring trigger was withheld after
	// its latest provider server failure because no unused, healthy recovery was
	// established before dispatch.
	ReasonProviderFailureCooldown ReasonCode = "provider_failure_cooldown"
	// ReasonIssueLimitReached means a create_issue Autopilot was admitted for a
	// run, but Cloud's effective workspace issue-count limit blocked the issue.
	ReasonIssueLimitReached                   ReasonCode = "issue_limit_reached"
	ReasonAgentCommentImplicitRouteSuppressed ReasonCode = "agent_comment_implicit_route_suppressed"
	ReasonAgentCommentRequiresAgentMention    ReasonCode = "agent_comment_requires_agent_mention"
	ReasonCommentTriggerRateLimited           ReasonCode = "comment_trigger_rate_limited"
	// ReasonHandedToLeader: a squad member handed the issue to another member,
	// but the squad's handoff guard (round or daily limit) sent it to the squad
	// leader instead. The leader's run covers the comment.
	ReasonHandedToLeader ReasonCode = "handed_to_leader"
	// ReasonInternalError: an unexpected server error prevented a clean decision.
	ReasonInternalError ReasonCode = "internal_error"
	// ReasonProviderHold: the target resolves to a model provider a workspace
	// policy has put on hold (CHE-588) — e.g. "stop routing to OpenAI-based
	// agents" — so the trigger is refused before any runtime or network work
	// happens. Kept APART from every runtime_* / agent_runtime_required code
	// above and from ReasonTargetUnavailable, on purpose: those all mean "this
	// cannot run" (broken machine, missing CLI, unbound runtime) and their
	// remedies live on the machine or the agent's runtime binding. A provider
	// hold means the opposite — the machine, the CLI, and the runtime binding
	// are all fine, and running it anyway is exactly what must not happen. A
	// client that collapses this into runtime_unusable or
	// agent_runtime_required tells the user to reinstall a CLI or rebind a
	// runtime that was never broken, sends them chasing a healthy machine, and
	// hides the one fact that actually explains the refusal: a human decided
	// this provider does not run right now. Without its own code the failure
	// is indistinguishable from a live provider outage until someone reads the
	// hold text by hand — see taskfailure.ReasonDispatchBlockedProviderHold for
	// the matching failure_reason story once dispatch has already happened.
	ReasonProviderHold    ReasonCode = "provider_hold"
	ReasonProviderBreaker ReasonCode = "provider_breaker"
)

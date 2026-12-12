package capability

import "github.com/multica-ai/multica/server/pkg/taskfailure"

// Knowledge is what the server knows about an old daemon's behaviour.
type Knowledge string

const (
	KnownOn       Knowledge = "on"
	Unknown       Knowledge = "unknown"
	NotApplicable Knowledge = "not_applicable"
)

// OldDaemonRow is one row of the plan 4.2 table: what a daemon without
// capability-stamp-v1 does for a provider.
type OldDaemonRow struct {
	Subagents Knowledge
	Teams     Knowledge
}

var oldDaemonTable = map[Provider]OldDaemonRow{
	// Subagents are on; team processes depend on host env, agent env or user
	// settings the server cannot see.
	ProviderClaude: {Subagents: KnownOn, Teams: Unknown},
	// Multi-agent depends on host MULTICA_CODEX_MULTI_AGENT and custom args.
	ProviderCodex: {Subagents: Unknown, Teams: NotApplicable},
}

// OldDaemonBehavior returns the plan 4.2 row for a provider. ok is false for
// providers the stamp does not control.
func OldDaemonBehavior(p Provider) (row OldDaemonRow, ok bool) {
	row, ok = oldDaemonTable[p]
	return row, ok
}

// OldDaemonRefusal reports whether a run of provider p with stamp s must fail
// before launch on a daemon without capability-stamp-v1.
//
// Every row of the table is a refusal: Claude (any stamp) because team
// processes cannot be guaranteed off; Codex off because multi-agent state is
// unknown; Codex on because an old daemon cannot apply max_threads. A
// provider the stamp does not control carries no stamp field and is not
// refused.
func OldDaemonRefusal(p Provider, s Stamp) (refuse bool) {
	if _, ok := oldDaemonTable[p]; !ok {
		return false
	}
	return s.Subagents.Value != ValueInherit
}

// OldDaemonMessage is the failure text of a refused claim (plan 4.2).
const OldDaemonMessage = "This run needs a capability policy that the daemon that claimed it cannot enforce. Update the daemon."

// OldDaemonFailureReason is the failure reason of a refused claim.
const OldDaemonFailureReason = taskfailure.ReasonEnvironmentPrepareFailed

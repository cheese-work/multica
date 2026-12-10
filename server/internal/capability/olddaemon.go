package capability

import "github.com/multica-ai/multica/server/pkg/taskfailure"

// Knowledge is what the server knows about an old daemon's behaviour.
type Knowledge string

const (
	KnownOn       Knowledge = "on"
	Unknown       Knowledge = "unknown"
	NotApplicable Knowledge = "not_applicable"
)

// OldDaemonRow is one row of the plan 4.2 table.
type OldDaemonRow struct {
	Subagents Knowledge
	Teams     Knowledge
}

// OldDaemonBehavior returns the plan 4.2 row for a provider.
func OldDaemonBehavior(p Provider) (OldDaemonRow, bool) { return OldDaemonRow{}, false }

// OldDaemonRefusal reports whether a stamp for p must fail before launch on a
// daemon without capability-stamp-v1.
func OldDaemonRefusal(p Provider, s Stamp) (refuse bool) { return false }

// OldDaemonMessage is the failure text of a refused claim.
const OldDaemonMessage = ""

// OldDaemonFailureReason is the failure reason of a refused claim.
const OldDaemonFailureReason = taskfailure.Reason("")

package issueworkflow

import "fmt"

// EdgeBlockNotice words the system comment for a move to blocked that the
// workflow engine made itself: the rule that fired, the status the issue left
// and the way out. Without it the issue shows a status change by the platform
// and no cause.
func EdgeBlockNotice(d Decision, from string) string {
	var cause string
	switch d.Reason {
	case ReasonClosedUnmerged:
		cause = "a linked pull request was closed without merging, and no edge of this step names that case"
	case ReasonTimeout:
		cause = fmt.Sprintf("the step's `%s` edge did not hold before its deadline and the edge has no other exit", d.Guard)
	case ReasonEdge:
		cause = fmt.Sprintf("the step's `%s` edge held and leads to blocked", d.Guard)
	default:
		cause = "the step's edges decided it"
		if d.Guard != "" {
			cause = fmt.Sprintf("the step's `%s` edge decided it", d.Guard)
		}
	}
	return fmt.Sprintf("**Blocked by the workflow engine.** Rule: workflow_edge (%s). The issue left %s because %s.\n\nTo recover, fix the cause (for example reopen or replace the pull request, or extend the edge's deadline) and move the issue out of blocked.", d.Reason, from, cause)
}

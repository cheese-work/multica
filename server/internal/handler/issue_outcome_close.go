package handler

import (
	"context"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// failureOutcomeMeasured is the first_failure that auto-close records when the
// done step's outcome_measured gate holds the close back (CHE-12607).
const failureOutcomeMeasured = issueworkflow.GuardOutcomeMeasured

// outcomeCloseRefusal reports why the done step's outcome_measured block gate
// refuses an automatic close, "" when the close may go on. Auto-close takes
// the done edge as a system write, which skips entry gates, so the gate is
// read here: a merged issue never closes without Deployed, Applied and
// Measured evidence. No person is present to override, so the gate counts at
// full strength. A workflow that cannot be read refuses (fail closed): the
// step's handler run starts and decides.
func (h *Handler) outcomeCloseRefusal(ctx context.Context, issue db.Issue) string {
	def, err := h.issueWorkflowDef(ctx, issue)
	if err != nil {
		return "the workflow could not be read: " + err.Error()
	}
	if def == nil {
		return ""
	}
	step, ok := def.Step("done")
	if !ok || !entryGateBlocks(step, issueworkflow.GuardOutcomeMeasured) {
		return ""
	}
	facts := issueworkflow.Facts{Outcome: loadOutcomeFacts(ctx, h.Queries, issue)}
	for _, f := range issueworkflow.EvaluateEntry(step.Entry, facts) {
		if f.Guard == issueworkflow.GuardOutcomeMeasured && f.Mode == issueworkflow.EntryModeBlock {
			return f.Fact
		}
	}
	return ""
}

// entryGateBlocks reports whether the step has a block-mode gate of kind.
func entryGateBlocks(step issueworkflow.Step, kind string) bool {
	for _, g := range step.Entry {
		if parsed, err := issueworkflow.ParseGuard(g.Guard); err == nil && parsed.Kind == kind && g.Mode == issueworkflow.EntryModeBlock {
			return true
		}
	}
	return false
}

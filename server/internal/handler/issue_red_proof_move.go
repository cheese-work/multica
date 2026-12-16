package handler

import (
	"context"
	"errors"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The red_proof entry gate (CHE-12995) also holds for the system moves that
// advance a workflow on a PR fact: the pr.checks_red and pr.closed_unmerged
// edges send an issue back into the fix step, and a system move skips entry
// gates. Without this check a Bug issue could re-enter in_progress with no
// failing proof. Other system sources (budget resume, watchdogs, workflow
// switch, auto close) keep their behavior: they restore or park an issue and
// must not strand it.

// redProofEdgeSource reports whether source is a workflow-edge move.
func redProofEdgeSource(source string) bool {
	switch source {
	case "workflow_edge", "ci_green_advance", "pr_automation":
		return true
	}
	return false
}

// guardRedProofMove refuses an edge move into a step whose red_proof block gate
// fails. The error is an *EntryGateError, so the caller keeps the issue where it
// is and starts no run. It runs in the move's transaction, before the write.
func (h *Handler) guardRedProofMove(ctx context.Context, q *db.Queries, issue db.Issue, to, source string) error {
	if to == issue.Status || !redProofEdgeSource(source) {
		return nil
	}
	def, _, err := issueworkflow.ForIssue(ctx, q, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil && !errors.Is(err, issueworkflow.ErrOverrideMissing) {
		return nil // the move transaction reads the same workflow next and refuses on its own
	}
	if def == nil {
		return nil
	}
	step, ok := def.Step(to)
	if !ok || !entryGateBlocks(step, issueworkflow.GuardRedProof) {
		return nil
	}
	facts := issueworkflow.Facts{RED: loadREDFacts(ctx, q, issue)}
	for _, f := range issueworkflow.EvaluateEntry(step.Entry, facts) {
		if f.Guard == issueworkflow.GuardRedProof && f.Mode == issueworkflow.EntryModeBlock {
			return &EntryGateError{Step: to, Failed: []issueworkflow.EntryFailure{f}}
		}
	}
	return nil
}

package handler

import (
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/workflowlint"
)

// CHE-12800: the Sticky Owner Pilot shape: in_review plus a merged step with no
// edge into it, while the workspace pr_merge_status is merged.
func stickyOwnerPilotShape(withEdge bool) *issueworkflow.Definition {
	inReview := issueworkflow.Step{StatusKey: "in_review", Edges: []issueworkflow.Edge{{To: "in_progress", Guard: "agent_verdict(CHANGES)"}}}
	if withEdge {
		inReview.Edges = append(inReview.Edges, issueworkflow.Edge{To: "merged", Guard: "pr.merged"})
	}
	return &issueworkflow.Definition{Name: "Sticky Owner Pilot", Steps: []issueworkflow.Step{
		{StatusKey: "in_progress"}, inReview, {StatusKey: "merged"}, {StatusKey: "done"},
	}}
}

func TestPRMergeBlockedBy(t *testing.T) {
	reason, msg := prMergeBlockedBy(stickyOwnerPilotShape(false), "merged")
	if reason != prAutoCompleteBlockedNoEdge || msg == "" {
		t.Fatalf("missing edge: want %q with a message, got %q / %q", prAutoCompleteBlockedNoEdge, reason, msg)
	}
	if reason, msg := prMergeBlockedBy(stickyOwnerPilotShape(true), "merged"); reason != "" || msg != "" {
		t.Fatalf("edge present: want no block, got %q / %q", reason, msg)
	}
	if reason, _ := prMergeBlockedBy(nil, "merged"); reason != "" {
		t.Fatalf("no workflow: want no block, got %q", reason)
	}
	if reason, _ := prMergeBlockedBy(stickyOwnerPilotShape(false), "ghost"); reason != "" {
		t.Fatalf("target outside the workflow is not_in_workflow, not blocked: got %q", reason)
	}
}

func TestPRAutoCompleteResponseCarriesBlockedReason(t *testing.T) {
	d := prAutoCompleteDecision{State: prAutoCompleteAllMerged, Target: "merged", BlockedReason: prAutoCompleteBlockedNoEdge, BlockedMessage: "no edge"}
	resp := prAutoCompleteToResponse(d)
	if resp.BlockedReason != prAutoCompleteBlockedNoEdge || resp.BlockedMessage != "no edge" {
		t.Fatalf("response dropped the block: %+v", resp)
	}
}

func TestLintOverridableRefusesPRMergeTarget(t *testing.T) {
	// Reuse the lint engine on the pilot shape so the rule id stays in step.
	def := *stickyOwnerPilotShape(false)
	for i := range def.Steps {
		def.Steps[i].Handler = issueworkflow.Handler{Type: issueworkflow.HandlerAgent, ID: "a"}
	}
	def.Steps[2].LintWaive = []issueworkflow.LintWaiver{{Rule: "WF008", Reason: "entered by pr_merge_status"}}
	errs := unwaivedErrors(lintWithPRMergeStatus(def, "merged"))
	if len(errs) == 0 || lintOverridable(errs) {
		t.Fatalf("want an unwaivable WF016 error, got %+v", errs)
	}
}

func lintWithPRMergeStatus(def issueworkflow.Definition, status string) []workflowlint.Finding {
	return workflowlint.LintWith(def, workflowlint.Env{PRMergeStatus: status})
}

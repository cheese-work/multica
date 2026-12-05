package daemon

import (
	"strings"
	"testing"
)

func TestBuildPromptAssignmentHandoffIsPerTurnContext(t *testing.T) {
	note := "Only touch the login flow; do not change payments."
	out := BuildPrompt(Task{IssueID: "issue-123", HandoffNote: note}, "claude")

	for _, want := range []string{note, "handoff note", "multica issue get issue-123"} {
		if !strings.Contains(out, want) {
			t.Fatalf("assignment prompt missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "quick-create assistant") {
		t.Fatalf("handoff task must stay on the assignment prompt branch:\n%s", out)
	}
}

func TestWorktreeBranchBlockUsesPublicSafeMergeMessage(t *testing.T) {
	got := buildWorktreeBranchBlock("agent/x99-codex-sol/che-11212", "abc123", false)
	for _, want := range []string{
		"Merge latest base into task branch",
		"never include this private branch name",
		"Do not rebase or force-push",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("worktree branch block missing %q:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "use a neutral explicit commit message") && strings.Contains(line, "agent/x99-codex-sol") {
			t.Errorf("merge message instruction exposed the private branch name:\n%s", line)
		}
	}
}

func TestBuildPromptAssignmentWithoutHandoffStaysClean(t *testing.T) {
	out := BuildPrompt(Task{IssueID: "issue-123"}, "claude")
	if strings.Contains(out, "handoff note") {
		t.Fatalf("assignment without a note gained handoff framing:\n%s", out)
	}
}

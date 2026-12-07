package daemon

import (
	"strings"
	"testing"
)

func TestBuildPrompt_StepRunRendersCoalescedMultiThreadComments_CHE11109(t *testing.T) {
	task := Task{
		IssueID: "issue-11109",
		ProjectWorkflow: &ProjectWorkflowData{
			Brief: "Default workflow: in_progress",
		},
		CoalescedComments: []CoalescedCommentData{
			{
				ID:         "comment-a",
				ThreadID:   "comment-a",
				AuthorType: "member",
				AuthorName: "Alice",
				Content:    "Thread A instruction",
			},
			{
				ID:         "comment-b",
				ThreadID:   "comment-b",
				AuthorType: "member",
				AuthorName: "Alice",
				Content:    "Thread B instruction",
			},
		},
	}

	prompt := BuildPrompt(task, "codex")

	// Must keep the step/assignment prompt and workflow block intact.
	if !strings.Contains(prompt, "Your assigned issue ID is: issue-11109") {
		t.Fatalf("missing assignment header:\n%s", prompt)
	}
	if !strings.Contains(prompt, "[Project workflow]") {
		t.Fatalf("missing project workflow block:\n%s", prompt)
	}
	// Must render every coalesced comment and multi-thread reply instructions.
	for _, want := range []string{
		"comment-a",
		"Thread A instruction",
		"comment-b",
		"Thread B instruction",
		"--parent comment-a",
		"--parent comment-b",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("step prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestBuildPrompt_StatusHandoffRendersCoalescedSingleThreadComment_CHE11109(t *testing.T) {
	task := Task{
		IssueID:               "issue-11109-handoff",
		TriggerCommentID:      "handoff-1",
		TriggerKind:           "status_handoff",
		TriggerCommentContent: "Please verify the migration.",
		CoalescedComments: []CoalescedCommentData{
			{
				ID:         "comment-c",
				ThreadID:   "comment-c",
				AuthorType: "member",
				AuthorName: "Alice",
				Content:    "Also check edge case C",
			},
		},
	}

	prompt := BuildPrompt(task, "codex")

	for _, want := range []string{
		"Handoff context:",
		"Please verify the migration.",
		"comment-c",
		"Also check edge case C",
		"--parent comment-c",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("status handoff prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "--parent handoff-1") {
		t.Fatalf("status handoff prompt must not instruct replying to the handoff comment:\n%s", prompt)
	}
}

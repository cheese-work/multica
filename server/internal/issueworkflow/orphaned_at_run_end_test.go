package issueworkflow

import "testing"

func TestOrphanedAtRunEndEligibility(t *testing.T) {
	base := OrphanedAtRunEndFacts{
		ProjectName:      OrphanedAtRunEndPilotProject,
		ProjectStatus:    "in_progress",
		StepHandler:      HandlerAgent,
		IssueStatus:      "in_progress",
		TaskStatus:       "completed",
		HasActiveRun:     false,
		HasEnabledWakeup: false,
		HasOpenDecision:  false,
	}
	cases := []struct {
		name string
		edit func(*OrphanedAtRunEndFacts)
		want bool
	}{
		{name: "active agent step", want: true},
		{name: "active planned project", edit: func(f *OrphanedAtRunEndFacts) { f.ProjectStatus = "planned" }, want: true},
		{name: "squad step", edit: func(f *OrphanedAtRunEndFacts) { f.StepHandler = HandlerSquad }, want: true},
		{name: "author step", edit: func(f *OrphanedAtRunEndFacts) { f.StepHandler = HandlerAuthor }, want: true},
		{name: "reviewer step", edit: func(f *OrphanedAtRunEndFacts) { f.StepHandler = HandlerReviewer }, want: true},
		{name: "same-as step", edit: func(f *OrphanedAtRunEndFacts) { f.StepHandler = HandlerSameAs }, want: true},
		{name: "pilot project name", edit: func(f *OrphanedAtRunEndFacts) { f.ProjectName = "Other" }},
		{name: "paused project", edit: func(f *OrphanedAtRunEndFacts) { f.ProjectStatus = "paused" }},
		{name: "completed project", edit: func(f *OrphanedAtRunEndFacts) { f.ProjectStatus = "completed" }},
		{name: "archived project", edit: func(f *OrphanedAtRunEndFacts) { f.ProjectArchived = true }},
		{name: "human step", edit: func(f *OrphanedAtRunEndFacts) { f.StepHandler = HandlerMember }},
		{name: "no handler", edit: func(f *OrphanedAtRunEndFacts) { f.StepHandler = HandlerNone }},
		{name: "review step", edit: func(f *OrphanedAtRunEndFacts) { f.IssueStatus = "in_review" }},
		{name: "decision step", edit: func(f *OrphanedAtRunEndFacts) { f.IssueStatus = "need_decision" }},
		{name: "terminal status", edit: func(f *OrphanedAtRunEndFacts) { f.TerminalStatus = true }},
		{name: "active run", edit: func(f *OrphanedAtRunEndFacts) { f.HasActiveRun = true }},
		{name: "enabled wakeup", edit: func(f *OrphanedAtRunEndFacts) { f.HasEnabledWakeup = true }},
		{name: "open decision", edit: func(f *OrphanedAtRunEndFacts) { f.HasOpenDecision = true }},
		{name: "nonterminal task", edit: func(f *OrphanedAtRunEndFacts) { f.TaskStatus = "running" }},
		{name: "retry pending", edit: func(f *OrphanedAtRunEndFacts) { f.RetryPending = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts := base
			if tc.edit != nil {
				tc.edit(&facts)
			}
			if got := OrphanedAtRunEndEligible(facts); got != tc.want {
				t.Fatalf("OrphanedAtRunEndEligible(%+v) = %t, want %t", facts, got, tc.want)
			}
		})
	}
}

func TestOrphanedAtRunEndEligibilityCanScopeConfiguredProject(t *testing.T) {
	facts := OrphanedAtRunEndFacts{
		ProjectName: "Pilot", ProjectStatus: "in_progress", StepHandler: HandlerAgent,
		IssueStatus: "in_progress", TaskStatus: "failed",
	}
	if !orphanedAtRunEndEligibleFor(facts, "Pilot") {
		t.Fatal("configured active project should be eligible")
	}
	if orphanedAtRunEndEligibleFor(facts, OrphanedAtRunEndPilotProject) {
		t.Fatal("project outside configured pilot should not be eligible")
	}
}

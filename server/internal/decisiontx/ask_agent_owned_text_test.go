package decisiontx

import (
	"strings"
	"testing"
)

func TestAgentOwnedAsk(test *testing.T) {
	for _, tc := range []struct {
		name, text string
		refused    bool
		command    string // substring of the problem
	}{
		{"ci rerun", "Cheese, please re-run the failed checks on PR 7", true, "multica git ci rerun"},
		{"draft push", "Please authorize pushing the review fix to the draft PR", true, "multica git push"},
		{"pr open", "Can you open a new PR from the branch?", true, "multica git pr create --draft"},
		{"ready", "Please mark the PR ready for review", true, "multica git pr ready"},
		{"rebase has no command", "Please rebase the branch", true, "agent-owned step"},
		{"status report is fine", "I pushed the draft PR; checks are green", false, ""},
		{"merge report is fine", "PR 7 is ready to merge", false, ""},
		{"review request is fine", "Please review draft PR #7", false, ""},
		{"draft push plus merge stays human", "Please update the draft PR and merge it into the default branch", false, ""},
		{"draft push plus release stays human", "Update the draft PR as part of the release", false, ""},
		{"rerun in an escalation class stays askable", "Approve the production deploy, then re-run the checks", false, ""},
		{"negated irreversible is not an escalation", "This is not irreversible: re-run the checks", true, "multica git ci rerun"},
	} {
		test.Run(tc.name, func(test *testing.T) {
			problem, refused := AgentOwnedAsk(tc.text)
			if refused != tc.refused || (refused && !strings.Contains(problem, tc.command)) {
				test.Fatalf("AgentOwnedAsk(%q) = %q, %v; want refused=%v containing %q", tc.text, problem, refused, tc.refused, tc.command)
			}
		})
	}
}

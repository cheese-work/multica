package service

import (
	"errors"
	"strings"
	"testing"
)

// CHE-12340 (part 2 of CHE-12334): reviewer routing for a PR picks reviewers of
// a lab other than the PR author's (RGS-1), or says that none can be.

func TestSelectCrossLabReviewersReturnsOnlyReviewersOfAnotherLab(t *testing.T) {
	candidates := []ReviewerCandidate{
		{AgentID: "a1", AgentName: "claude-reviewer", Lab: "anthropic"},
		{AgentID: "a2", AgentName: "codex-reviewer", Lab: "openai"},
		{AgentID: "a3", AgentName: "gemini-reviewer", Lab: "google"},
	}
	got, err := SelectCrossLabReviewers("author-1", "anthropic", candidates)
	if err != nil {
		t.Fatalf("author lab anthropic with other-lab reviewers listed: %v", err)
	}
	if len(got) != 2 || got[0].AgentID != "a2" || got[1].AgentID != "a3" {
		t.Fatalf("reviewers = %+v, want the openai then google reviewer in routing order", got)
	}
	for _, r := range got {
		if r.Lab == "anthropic" {
			t.Fatalf("reviewer %+v is of the author's lab", r)
		}
	}
}

func TestSelectCrossLabReviewersSaysProviderDiversityNotSatisfiableWhenNoneIsAvailable(t *testing.T) {
	cases := map[string][]ReviewerCandidate{
		"no candidates": nil,
		"all same lab":  {{AgentID: "a1", AgentName: "c1", Lab: "anthropic"}, {AgentID: "a2", AgentName: "c2", Lab: "anthropic"}},
		"others unknown lab": {
			{AgentID: "a1", AgentName: "c1", Lab: "anthropic"}, {AgentID: "a2", AgentName: "x", Lab: ""},
		},
		"only the author": {{AgentID: "author-1", AgentName: "me", Lab: "openai"}},
	}
	for name, candidates := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := SelectCrossLabReviewers("author-1", "anthropic", candidates)
			if !errors.Is(err, ErrProviderDiversityNotSatisfiable) {
				t.Fatalf("err = %v, want ErrProviderDiversityNotSatisfiable", err)
			}
			if !strings.Contains(err.Error(), "provider diversity not satisfiable") {
				t.Fatalf("err text = %q, want the explicit phrase", err.Error())
			}
			if len(got) != 0 {
				t.Fatalf("reviewers = %+v, want none", got)
			}
		})
	}
}

func TestSelectCrossLabReviewersRefusesAnUnknownAuthorLab(t *testing.T) {
	_, err := SelectCrossLabReviewers("author-1", "", []ReviewerCandidate{{AgentID: "a2", AgentName: "c", Lab: "openai"}})
	if !errors.Is(err, ErrProviderDiversityNotSatisfiable) || !strings.Contains(err.Error(), "author") {
		t.Fatalf("err = %v, want provider diversity not satisfiable naming the unknown author lab", err)
	}
}

func TestSelectCrossLabReviewersListsADuplicatedAgentOnce(t *testing.T) {
	got, err := SelectCrossLabReviewers("author-1", "anthropic", []ReviewerCandidate{
		{AgentID: "a2", AgentName: "c", Lab: "openai"}, {AgentID: "a2", AgentName: "c", Lab: "openai"},
	})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, err %v, want one reviewer", got, err)
	}
}

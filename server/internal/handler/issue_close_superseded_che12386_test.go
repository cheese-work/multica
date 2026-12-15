package handler

import "testing"

// CHE-12386: the close predicates ignore closed-unmerged PRs (superseded
// drafts) once a linked PR merged. The merge-status rule is covered by CHE-12571.

func TestIgnoreSupersededClosedPRs(t *testing.T) {
	merged := closePRInput{State: "merged", HeadSHA: "m"}
	closed := closePRInput{State: "closed", HeadSHA: "c"}
	open := closePRInput{State: "open", HeadSHA: "o"}
	if got := ignoreSupersededClosedPRs([]closePRInput{closed, merged, closed}); len(got) != 1 || got[0] != merged {
		t.Errorf("merged + closed: got %+v, want only the merged PR", got)
	}
	if got := ignoreSupersededClosedPRs([]closePRInput{closed, open, merged}); len(got) != 2 {
		t.Errorf("merged + open + closed: got %+v, want the open and merged PRs", got)
	}
	if got := ignoreSupersededClosedPRs([]closePRInput{closed, closed}); len(got) != 2 {
		t.Errorf("closed only: got %+v, want both kept", got)
	}
}

func TestPRsMergedIntoDefaultIgnoresSupersededClosed(t *testing.T) {
	held := func(linked ...closePRInput) bool {
		in := &closeInputs{Issue: closeIssueInput{Status: statusMerged}, PRs: &closePRsInput{Linked: linked}}
		for _, p := range closePredicates {
			if p.name == "prs_merged_into_default" {
				return p.eval(in).Held
			}
		}
		t.Fatal("predicate prs_merged_into_default not found")
		return false
	}
	merged := closePRInput{State: "merged", HeadSHA: "m", BaseRef: "main", DefaultBranch: "main"}
	closed := closePRInput{State: "closed", HeadSHA: "c", BaseRef: "main", DefaultBranch: "main"}
	if !held(closed, closed, merged) {
		t.Error("1 merged + 2 closed: predicate must hold")
	}
	if held(closed, closed) {
		t.Error("closed only: predicate must not hold")
	}
}

func TestEvalCloseVerdictIgnoresSupersededClosed(t *testing.T) {
	in := func(linked ...closePRInput) *closeInputs {
		return &closeInputs{
			PRs:     &closePRsInput{Linked: linked},
			Verdict: &closeVerdictInput{Found: true, Action: activityPassed, Findings: "[]", HeadSHA: "m"},
		}
	}
	merged := closePRInput{State: "merged", HeadSHA: "m"}
	closed := closePRInput{State: "closed", HeadSHA: "old"}
	if holds, _, v, _ := evalCloseVerdict(in(closed, merged)); !holds {
		t.Errorf("superseded closed draft at an older head must not void the PASS: %s", v)
	}
	if holds, _, _, _ := evalCloseVerdict(in(closed)); holds {
		t.Error("closed only: the PASS must not hold")
	}
}

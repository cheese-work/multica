package handler

import (
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12386: a closed-unmerged PR (a superseded draft) never blocks the merge
// rule once a linked PR merged and none is open or draft, with or without
// include_child_prs. A set with no merged PR stays not_merged.

func prStatesRows(states ...string) []db.ListIssueLinkedPullRequestStatesRow {
	rows := make([]db.ListIssueLinkedPullRequestStatesRow, 0, len(states))
	for i, s := range states {
		rows = append(rows, db.ListIssueLinkedPullRequestStatesRow{PrNumber: int32(i + 1), State: s})
	}
	return rows
}

func TestClassifyDeliveryPRs_SupersededClosed(t *testing.T) {
	cases := []struct {
		name       string
		states     []string
		wantState  string
		wantNumber []int32
	}{
		{"1 merged + 2 closed + 0 open", []string{"closed", "closed", "merged"}, prAutoCompleteAllMerged, []int32{3}},
		{"1 merged + 1 open + 1 closed", []string{"closed", "open", "merged"}, prAutoCompleteWaiting, []int32{2}},
		{"1 merged + 1 draft + 1 closed", []string{"closed", "draft", "merged"}, prAutoCompleteWaiting, []int32{2}},
		{"0 merged + 2 closed + 0 open", []string{"closed", "closed"}, prAutoCompleteNotMerged, []int32{1, 2}},
		{"1 merged only", []string{"merged"}, prAutoCompleteAllMerged, []int32{1}},
		{"2 merged", []string{"merged", "merged"}, prAutoCompleteAllMerged, []int32{1, 2}},
	}
	for _, include := range []bool{false, true} {
		for _, tc := range cases {
			state, prs := classifyDeliveryPRs(prStatesRows(tc.states...), include)
			if state != tc.wantState {
				t.Errorf("%s (include_child_prs=%v): state = %q, want %q", tc.name, include, state, tc.wantState)
			}
			var got []int32
			for _, pr := range prs {
				got = append(got, pr.PrNumber)
			}
			if len(got) != len(tc.wantNumber) {
				t.Errorf("%s (include_child_prs=%v): PRs = %v, want %v", tc.name, include, got, tc.wantNumber)
				continue
			}
			for i := range got {
				if got[i] != tc.wantNumber[i] {
					t.Errorf("%s (include_child_prs=%v): PRs = %v, want %v", tc.name, include, got, tc.wantNumber)
					break
				}
			}
		}
	}
}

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

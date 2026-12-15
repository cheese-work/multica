package handler

import (
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12571: a closed-unmerged PR on an issue is a superseded attempt when
// another linked PR merged and none is still open. It must not block the
// merge decision, with or without include_child_prs.
func TestClassifyDeliveryPRsClosedSupersededDoesNotBlock(t *testing.T) {
	pr := func(n int32, state string) db.ListIssueLinkedPullRequestStatesRow {
		return db.ListIssueLinkedPullRequestStatesRow{PrNumber: n, State: state}
	}
	cases := []struct {
		name    string
		prs     []db.ListIssueLinkedPullRequestStatesRow
		include bool
		want    string
		wantPRs []int32
	}{
		{"closed then merged replacement", []db.ListIssueLinkedPullRequestStatesRow{pr(2609, "closed"), pr(2613, "merged")}, false, prAutoCompleteAllMerged, []int32{2613}},
		{"closed then merged replacement with children", []db.ListIssueLinkedPullRequestStatesRow{pr(2609, "closed"), pr(2613, "merged")}, true, prAutoCompleteAllMerged, []int32{2613}},
		{"only closed", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "closed"), pr(2, "closed")}, false, prAutoCompleteNotMerged, []int32{1, 2}},
		{"only closed with children", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "closed")}, true, prAutoCompleteNotMerged, []int32{1}},
		{"open beside merged waits", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "merged"), pr(2, "open"), pr(3, "closed")}, false, prAutoCompleteWaiting, []int32{2}},
		{"draft beside merged waits", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "merged"), pr(2, "draft")}, false, prAutoCompleteWaiting, []int32{2}},
		{"all merged", []db.ListIssueLinkedPullRequestStatesRow{pr(1, "merged"), pr(2, "merged")}, false, prAutoCompleteAllMerged, []int32{1, 2}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, got := classifyDeliveryPRs(c.prs, c.include)
			if state != c.want {
				t.Fatalf("state = %q, want %q", state, c.want)
			}
			if len(got) != len(c.wantPRs) {
				t.Fatalf("PRs = %+v, want numbers %v", got, c.wantPRs)
			}
			for i, n := range c.wantPRs {
				if got[i].PrNumber != n {
					t.Fatalf("PRs = %+v, want numbers %v", got, c.wantPRs)
				}
			}
		})
	}
}

package handler

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// pr.none_draft (CHE-12409): an agent moves an issue into in_review only while
// no linked PR is a draft. An issue with no PR still passes, so documentation
// and plan issues keep their route.

func noneDraftSteps() []map[string]any {
	return []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "edges": []map[string]any{{"to": "in_review", "guard": "agent_done"}}},
		{"status_key": "in_review", "entry": []map[string]any{gate("pr.none_draft", "block")}},
		{"status_key": "blocked"},
	}
}

func TestAgentInReviewRefusedWhileLinkedPRIsDraft(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	rows := []struct {
		name    string
		prs     []gatePR
		refused bool
	}{
		{"no PR", nil, false},
		{"open PR", []gatePR{openGreen}, false},
		{"merged only", []gatePR{mergedPR}, false},
		{"draft PR", []gatePR{draftPR}, true},
		{"draft beside open", []gatePR{openGreen, draftPR}, true},
	}
	for i, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			installationID := int64(12409000 + i)
			c := newEdgeCase(t, installationID, noneDraftSteps())
			linkGatePRs(t, c, installationID, row.prs...)
			c.enter(t, "in_progress")
			res := putIssue(t, c.issueID, map[string]any{"status": "in_review"}, func(req *http.Request) *http.Request { return asAgentTask(t, req) })
			if !row.refused {
				res.Want(http.StatusOK)
				wantIssueStatus(t, c.issueID, "in_review")
				return
			}
			res.Want(http.StatusConflict)
			if got := failedGuards(t, res); len(got) != 1 || got[0] != "pr.none_draft" {
				t.Fatalf("failed guards = %v, want [pr.none_draft]; body %s", got, res.Text())
			}
			// The refusal names the draft PR, as the number linkGatePRs gave it.
			for j, p := range row.prs {
				if p.state != "draft" {
					continue
				}
				ref := fmt.Sprintf("acme/widget#%d", int32(installationID%100000)*10+int32(j))
				if !strings.Contains(res.Text(), ref) {
					t.Fatalf("refusal must name %s; body %s", ref, res.Text())
				}
			}
			wantIssueStatus(t, c.issueID, "in_progress")
		})
	}
}

package issueworkflow

import (
	"strings"
	"testing"
)

func TestEdgeBlockNoticeNamesRuleAndRecovery(t *testing.T) {
	for name, tc := range map[string]struct {
		d    Decision
		from string
		want []string
	}{
		"timeout": {
			d: Decision{To: "blocked", Reason: ReasonTimeout, Guard: "pr.merged"}, from: "in_review",
			want: []string{"workflow_edge", "timeout", "`pr.merged`", "in_review", "deadline"},
		},
		"closed unmerged": {
			d: Decision{To: "blocked", Reason: ReasonClosedUnmerged, Guard: GuardPRClosedUnmerged}, from: "in_progress",
			want: []string{"workflow_edge", "closed_unmerged", "closed without merging", "in_progress"},
		},
		"edge to blocked": {
			d: Decision{To: "blocked", Reason: ReasonEdge, Guard: "pr.checks_failed"}, from: "agent_review",
			want: []string{"workflow_edge", "edge", "`pr.checks_failed`", "agent_review"},
		},
		"unknown reason still names the rule": {
			d: Decision{To: "blocked", Reason: "something_new"}, from: "todo",
			want: []string{"workflow_edge", "something_new", "todo"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := EdgeBlockNotice(tc.d, tc.from)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("notice %q lacks %q", got, w)
				}
			}
			if !strings.Contains(got, "move the issue out of blocked") {
				t.Errorf("notice %q names no recovery", got)
			}
		})
	}
}

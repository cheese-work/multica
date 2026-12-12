package handler

import "testing"

// CHE-12491: only a workflow recovery that parks a move in blocked counts as
// a redirect; an ordinary handoff, or no handoff, keeps the caller's status.
func TestWorkflowHandoffRedirectedToBlocked(t *testing.T) {
	cases := []struct {
		name string
		h    *workflowHandoff
		want bool
	}{
		{"nil handoff", nil, false},
		{"plain handoff", &workflowHandoff{}, false},
		{"no PASS signer", &workflowHandoff{signerMissing: "no PASS signer"}, true},
		{"invalidated pass", &workflowHandoff{reviewHeadAnswered: &invalidatedPass{}}, true},
		{"provider diversity", &workflowHandoff{diversityBlocked: &ReviewIndependenceError{}}, true},
		{"all labs contributed", &workflowHandoff{allLabsContributed: &ReviewIndependenceError{}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.h.redirectedToBlocked(); got != tc.want {
				t.Errorf("redirectedToBlocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

package repocache

import "testing"

func TestIsSameIssueTaskBranch(t *testing.T) {
	cases := []struct {
		branch, issue string
		want          bool
	}{
		{"agent/e5-engineer/che-12264-8a05271d0ea3", "CHE-12264", true},
		{"agent/other-agent/che-12264-1bd00615b4e9", "CHE-12264", true},
		{"agent/x/che-1-old", "CHE-1", true},
		{"agent/x/che-12-old", "CHE-1", false},
		{"agent/x/che-1-old", "CHE-12", false},
		{"agent/x/che-2-old", "CHE-1", false},
		{"agent/x/che-1-", "CHE-1", false},
		{"agent/x/che-1-a-b", "CHE-1", false},
		{"agent/x/che-1-a/b", "CHE-1", false},
		{"agent//che-1-old", "CHE-1", false},
		{"agent/che-1-old", "CHE-1", false},
		{"main", "CHE-1", false},
		{"feature/che-1-old", "CHE-1", false},
		{"agent/x/che-1-old", "", false},
		{"agent/x/che-1-old", "  ", false},
	}
	for _, c := range cases {
		if got := IsSameIssueTaskBranch(c.branch, c.issue); got != c.want {
			t.Errorf("IsSameIssueTaskBranch(%q, %q) = %v, want %v", c.branch, c.issue, got, c.want)
		}
	}
}

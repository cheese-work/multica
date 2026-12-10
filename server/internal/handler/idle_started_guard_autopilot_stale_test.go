package handler

import "testing"

// An issue an autopilot created more than 7 days ago is never reported; a
// younger autopilot issue and an old issue from any other source still are.
func TestIdleStartedGuardSkipsStaleAutopilotIssues(test *testing.T) {
	for _, tc := range []struct {
		name       string
		createdVia any
		ageDays    float64
		want       bool
	}{
		{"autopilot issue older than 7 days", "autopilot", 8, false},
		{"autopilot issue younger than 7 days", "autopilot", 6, true},
		{"agent issue older than 7 days", "agent", 8, true},
		{"unattributed issue older than 7 days", nil, 8, true},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			dbfx.Exec(test, `UPDATE issue SET created_via = $1, created_at = now() - make_interval(secs => $2) WHERE id = $3`,
				tc.createdVia, tc.ageDays*86400, fixture.issue)
			if got := fixture.found(test); got != tc.want {
				test.Fatalf("reported = %v, want %v", got, tc.want)
			}
		})
	}
}

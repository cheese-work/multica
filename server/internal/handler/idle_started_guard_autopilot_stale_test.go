package handler

import "testing"

// An issue that a scheduled autopilot created more than 7 days ago is never
// reported. A younger one, one from an unscheduled autopilot, and old work from
// other automation (no autopilot origin, such as CI repair) still are.
func TestIdleStartedGuardSkipsStaleScheduledAutopilotIssues(test *testing.T) {
	for _, tc := range []struct {
		name      string
		autopilot bool
		schedule  bool
		ageDays   float64
		want      bool
	}{
		{"scheduled autopilot issue older than 7 days", true, true, 8, false},
		{"scheduled autopilot issue younger than 7 days", true, true, 6, true},
		{"autopilot without a schedule trigger", true, false, 8, true},
		{"old issue without an autopilot origin", false, false, 8, true},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			dbfx.Exec(test, `UPDATE issue SET created_at = now() - make_interval(secs => $1) WHERE id = $2`, tc.ageDays*86400, fixture.issue)
			if tc.autopilot {
				var autopilotID string
				dbfx.QueryRow(test, `INSERT INTO autopilot (workspace_id, title, assignee_type, assignee_id, status, execution_mode, created_by_type, created_by_id)
					VALUES ($1, 'daily report', 'agent', $2, 'active', 'create_issue', 'member', $3) RETURNING id`,
					testWorkspaceID, fixture.agent, testUserID).Scan(&autopilotID)
				test.Cleanup(func() {
					dbfx.Exec(test, `DELETE FROM autopilot_trigger WHERE autopilot_id = $1`, autopilotID)
					dbfx.Exec(test, `DELETE FROM autopilot WHERE id = $1`, autopilotID)
				})
				kind := "api"
				if tc.schedule {
					kind = "schedule"
				}
				dbfx.Exec(test, `INSERT INTO autopilot_trigger (autopilot_id, kind, cron_expression) VALUES ($1, $2, '0 8 * * *')`, autopilotID, kind)
				dbfx.Exec(test, `UPDATE issue SET origin_type = 'autopilot', origin_id = $1 WHERE id = $2`, autopilotID, fixture.issue)
			}
			if got := fixture.found(test); got != tc.want {
				test.Fatalf("reported = %v, want %v", got, tc.want)
			}
		})
	}
}

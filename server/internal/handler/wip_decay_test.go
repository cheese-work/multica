package handler

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-12944 (CHE-12905 PR 2): stale WIP decay. A stamped (started) issue that
// nothing is working on parks to backlog after a TTL: 24 h for in-progress-like
// statuses, 72 h for blocked and need_decision. Setting:
//
//	workspace.settings.wip_decay {"mode": "off|shadow|act", "in_progress_hours": 24, "blocked_hours": 72}

type decayFixture struct {
	issue, agent string
}

func wipDecaySetting(test *testing.T, setting string) {
	test.Helper()
	var previous string
	dbfx.QueryRow(test, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	test.Cleanup(func() {
		dbfx.Exec(test, `UPDATE workspace SET settings = $1::jsonb WHERE id = $2`, previous, testWorkspaceID)
	})
	dbfx.Exec(test, `UPDATE workspace SET settings = settings || jsonb_build_object('wip_decay', $1::jsonb) WHERE id = $2`, setting, testWorkspaceID)
}

// newDecayFixture is a started issue the agent owns whose last signal is `hours` old.
func newDecayFixture(test *testing.T, status string, hours float64) decayFixture {
	test.Helper()
	wipDecaySetting(test, `{"mode":"act"}`)
	agent := createHandlerTestAgent(test, "decay "+test.Name(), []byte("[]"))
	issue := dbfx.Issue(test, "decay issue", testutil.Cols{"status": status, "assignee_type": "agent", "assignee_id": agent})
	dbfx.Exec(test, `UPDATE issue SET created_at = now() - make_interval(secs => $1), wip_started_at = now() - make_interval(secs => $1) WHERE id = $2`, hours*3600, issue)
	task := dbfx.Task(test, agent, testutil.Cols{"issue_id": issue, "status": "completed", "runtime_id": handlerTestRuntimeID(test)})
	dbfx.Exec(test, `UPDATE agent_task_queue SET created_at = now() - make_interval(secs => $1), completed_at = now() - make_interval(secs => $1) WHERE id = $2`, hours*3600, task)
	return decayFixture{issue: issue, agent: agent}
}

func (fixture decayFixture) sweep(test *testing.T) {
	test.Helper()
	if err := testHandler.SweepWIPDecay(context.Background()); err != nil {
		test.Fatal(err)
	}
}

func (fixture decayFixture) status(test *testing.T) string {
	test.Helper()
	var status string
	dbfx.QueryRow(test, `SELECT status FROM issue WHERE id = $1`, fixture.issue).Scan(&status)
	return status
}

func (fixture decayFixture) stamped(test *testing.T) bool {
	test.Helper()
	return dbfx.Count(test, `SELECT count(*) FROM issue WHERE id = $1 AND wip_started_at IS NOT NULL`, fixture.issue) == 1
}

func (fixture decayFixture) wakeup(test *testing.T, cols testutil.Cols) {
	test.Helper()
	base := testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": fixture.issue, "agent_id": fixture.agent,
		"created_by": testUserID, "instruction": "resume", "kind": "at", "mode": "once", "next_fire_at": testutil.Raw("now() + interval '1 hour'")}
	for key, value := range cols {
		base[key] = value
	}
	dbfx.Insert(test, "issue_wakeup", base)
}

// conditionWakeup is an event wakeup that waits on a stored condition.
func (fixture decayFixture) conditionWakeup(test *testing.T, condition string, extra testutil.Cols) {
	test.Helper()
	cols := testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": fixture.issue, "agent_id": fixture.agent,
		"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "once", "condition": condition}
	for key, value := range extra {
		cols[key] = value
	}
	dbfx.Insert(test, "issue_wakeup", cols)
}

func TestWIPDecayParksStaleIssueAndFreesTheSlot(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 25)
	if !fixture.stamped(test) {
		test.Fatal("fixture issue is not stamped")
	}
	fixture.sweep(test)
	if got := fixture.status(test); got != "backlog" {
		test.Fatalf("status = %s, want backlog", got)
	}
	if fixture.stamped(test) {
		test.Fatal("parked issue kept its WIP stamp")
	}
	var assigneeID string
	dbfx.QueryRow(test, `SELECT assignee_id FROM issue WHERE id = $1`, fixture.issue).Scan(&assigneeID)
	if assigneeID != fixture.agent {
		test.Fatalf("assignee = %s, want it kept (%s)", assigneeID, fixture.agent)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE 'WIP decay:%'`, fixture.issue); n != 1 {
		test.Fatalf("system comments = %d, want 1", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'wip_parked'`, fixture.issue); n != 1 {
		test.Fatalf("wip_parked rows = %d, want 1", n)
	}
	// A second pass finds nothing: one comment and one row per park.
	fixture.sweep(test)
	if n := dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE 'WIP decay:%'`, fixture.issue); n != 1 {
		test.Fatalf("system comments after a second pass = %d, want 1", n)
	}
}

func TestWIPDecayTTLBoundaries(test *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		hours  float64
		want   string
	}{
		{"in_progress just under 24h", "in_progress", 23.5, "in_progress"},
		{"in_progress just over 24h", "in_progress", 24.5, "backlog"},
		{"blocked at 25h is still within 72h", "blocked", 25, "blocked"},
		{"blocked just over 72h", "blocked", 73, "backlog"},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newDecayFixture(test, tc.status, tc.hours)
			fixture.sweep(test)
			if got := fixture.status(test); got != tc.want {
				test.Fatalf("status = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestWIPDecayConfiguredTTLs(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 5)
	wipDecaySetting(test, `{"mode":"act","in_progress_hours":4}`)
	fixture.sweep(test)
	if got := fixture.status(test); got != "backlog" {
		test.Fatalf("status = %s, want backlog with in_progress_hours 4", got)
	}
}

func TestWIPDecayLeavesWorkThatIsLive(test *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(test *testing.T, fixture decayFixture)
	}{
		{"queued run", func(test *testing.T, fixture decayFixture) {
			dbfx.Task(test, fixture.agent, testutil.Cols{"issue_id": fixture.issue, "status": "queued", "runtime_id": handlerTestRuntimeID(test)})
			dbfx.Exec(test, `UPDATE agent_task_queue SET created_at = now() - interval '30 hours' WHERE issue_id = $1`, fixture.issue)
		}},
		{"running run", func(test *testing.T, fixture decayFixture) {
			dbfx.Task(test, fixture.agent, testutil.Cols{"issue_id": fixture.issue, "status": "running", "runtime_id": handlerTestRuntimeID(test)})
			dbfx.Exec(test, `UPDATE agent_task_queue SET created_at = now() - interval '30 hours' WHERE issue_id = $1`, fixture.issue)
		}},
		{"live wakeup", func(test *testing.T, fixture decayFixture) { fixture.wakeup(test, nil) }},
		{"pending PR check with no wakeup", func(test *testing.T, fixture decayFixture) {
			pr := dbfx.Insert(test, "github_pull_request", testutil.Cols{"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r",
				"pr_number": 91001, "title": "t", "state": "draft", "html_url": "https://example.test/pr", "pr_created_at": testutil.Raw("now()"),
				"pr_updated_at": testutil.Raw("now()"), "checks_rollup_state": "PENDING"})
			dbfx.InsertNoID(test, "issue_pull_request", testutil.Cols{"issue_id": fixture.issue, "pull_request_id": pr}, "issue_id = $1", fixture.issue)
		}},
		{"merge_eligibility condition wakeup", func(test *testing.T, fixture decayFixture) {
			fixture.conditionWakeup(test, `{"type":"merge_eligibility"}`, nil)
		}},
		{"issue_field condition wakeup", func(test *testing.T, fixture decayFixture) {
			fixture.conditionWakeup(test, `{"type":"issue_field","field":"status","value":"in_review"}`, nil)
		}},
		{"open child", func(test *testing.T, fixture decayFixture) {
			dbfx.Issue(test, "child", testutil.Cols{"status": "todo", "parent_issue_id": fixture.issue})
		}},
		{"open decision request under 72h", func(test *testing.T, fixture decayFixture) {
			session := dbfx.ChatSession(test, fixture.agent, testutil.Cols{"creator_id": testUserID})
			id := dbfx.Insert(test, "decision_request", testutil.Cols{
				"workspace_id": testWorkspaceID, "issue_id": fixture.issue, "asking_agent_id": fixture.agent, "human_user_id": testUserID,
				"chat_session_id": session, "ask": "Pick one?", "escalation_class": "reversible", "origin": "asked", "status": "open"})
			dbfx.Cleanup(test, `DELETE FROM decision_request WHERE id = $1`, id)
		}},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newDecayFixture(test, "in_progress", 30)
			tc.setup(test, fixture)
			fixture.sweep(test)
			if got := fixture.status(test); got != "in_progress" {
				test.Fatalf("status = %s, want in_progress: %s is a continuation", got, tc.name)
			}
			if !fixture.stamped(test) {
				test.Fatal("stamp was cleared")
			}
		})
	}
}

func TestWIPDecayDoesNotCountSystemWritesAsActivity(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 30)
	dbfx.Insert(test, "comment", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issue, "author_type": "system",
		"author_id": "00000000-0000-0000-0000-000000000000", "content": "bot note", "type": "system"})
	fixture.sweep(test)
	if got := fixture.status(test); got != "backlog" {
		test.Fatalf("status = %s, want backlog: a system comment is not a signal", got)
	}
}

func TestWIPDecayIgnoresUnstampedIssues(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 30)
	dbfx.Exec(test, `UPDATE issue SET wip_started_at = NULL, wip_owner_id = NULL WHERE id = $1`, fixture.issue)
	fixture.sweep(test)
	if got := fixture.status(test); got != "in_progress" {
		test.Fatalf("status = %s, want in_progress for an unstamped issue", got)
	}
}

func TestWIPDecayShadowWritesNothing(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 30)
	wipDecaySetting(test, `{"mode":"shadow"}`)
	var before, after string
	snapshot := `SELECT concat_ws('|', status, revision, last_activity_at, updated_at, metadata, wip_started_at) FROM issue WHERE id = $1`
	dbfx.QueryRow(test, snapshot, fixture.issue).Scan(&before)
	fixture.sweep(test)
	dbfx.QueryRow(test, snapshot, fixture.issue).Scan(&after)
	if before != after {
		test.Fatalf("shadow pass wrote to the issue:\nbefore %s\nafter  %s", before, after)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system'`, fixture.issue); n != 0 {
		test.Fatalf("shadow pass left %d system comments", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'wip_parked'`, fixture.issue); n != 0 {
		test.Fatalf("shadow pass left %d wip_parked rows", n)
	}
}

func TestWIPDecayModeOffAndAbsent(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 30)
	for _, setting := range []string{`{"mode":"off"}`, `{}`} {
		wipDecaySetting(test, setting)
		fixture.sweep(test)
		if got := fixture.status(test); got != "in_progress" {
			test.Fatalf("setting %s moved the issue to %s", setting, got)
		}
	}
}

// A signal that lands between the scan and the move wins: the move re-checks
// idleness under the issue lock.
func TestWIPDecayRechecksUnderTheLock(test *testing.T) {
	fixture := newDecayFixture(test, "in_progress", 30)
	previous := wipDecayBeforePark
	test.Cleanup(func() { wipDecayBeforePark = previous })
	wipDecayBeforePark = func() {
		dbfx.Comment(test, fixture.issue, "still on it", testutil.Cols{"author_type": "agent", "author_id": fixture.agent})
	}
	fixture.sweep(test)
	if got := fixture.status(test); got != "in_progress" {
		test.Fatalf("status = %s, want in_progress after a fresh comment landed", got)
	}
}

// A disabled or paused condition wakeup is not a continuation: the control that
// would make it live is off.
func TestWIPDecayIgnoresDisabledAndPausedConditionWakeups(test *testing.T) {
	for _, tc := range []struct {
		name  string
		extra testutil.Cols
	}{
		{"disabled", testutil.Cols{"enabled": false}},
		{"paused", testutil.Cols{"paused_reason": "loop"}},
	} {
		for _, condition := range []string{`{"type":"merge_eligibility"}`, `{"type":"issue_field","field":"status","value":"in_review"}`} {
			test.Run(tc.name+" "+condition, func(test *testing.T) {
				fixture := newDecayFixture(test, "in_progress", 30)
				fixture.conditionWakeup(test, condition, tc.extra)
				fixture.sweep(test)
				if got := fixture.status(test); got != "backlog" {
					test.Fatalf("status = %s, want backlog: a %s wakeup is not live", got, tc.name)
				}
			})
		}
	}
}

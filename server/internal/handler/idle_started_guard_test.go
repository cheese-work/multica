package handler

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type idleGuardFixture struct {
	issue, agent string
}

// idleGuardSetting enables the guard for the test workspace and restores the
// previous settings when the test ends.
func idleGuardSetting(test *testing.T, setting string) {
	test.Helper()
	var previous string
	dbfx.QueryRow(test, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	test.Cleanup(func() {
		dbfx.Exec(test, `UPDATE workspace SET settings = $1::jsonb WHERE id = $2`, previous, testWorkspaceID)
	})
	dbfx.Exec(test, `UPDATE workspace SET settings = settings || jsonb_build_object('idle_started_guard', $1::jsonb) WHERE id = $2`, setting, testWorkspaceID)
}

// newIdleGuardFixture is the CHE-2433 shape: in_progress, last task and agent
// comment hours ago, nothing agent-owned left to wake it.
func newIdleGuardFixture(test *testing.T, hours float64) idleGuardFixture {
	test.Helper()
	idleGuardSetting(test, `{"mode":"shadow"}`)
	agent := createHandlerTestAgent(test, "idle guard "+test.Name(), []byte("[]"))
	issue := dbfx.Issue(test, "idle issue", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": agent})
	dbfx.Exec(test, `UPDATE issue SET created_at = now() - make_interval(secs => $1) WHERE id = $2`, (hours+1)*3600, issue)
	task := dbfx.Task(test, agent, testutil.Cols{"issue_id": issue, "status": "completed", "runtime_id": handlerTestRuntimeID(test)})
	dbfx.Exec(test, `UPDATE agent_task_queue SET created_at = now() - make_interval(secs => $1), completed_at = now() - make_interval(secs => $1) WHERE id = $2`, hours*3600, task)
	comment := dbfx.Comment(test, issue, "waiting for [@Cheese](mention://member/"+testUserID+")", testutil.Cols{"author_type": "agent", "author_id": agent})
	dbfx.Exec(test, `UPDATE comment SET created_at = now() - make_interval(secs => $1) WHERE id = $2`, hours*3600, comment)
	return idleGuardFixture{issue: issue, agent: agent}
}

func (fixture idleGuardFixture) wakeup(test *testing.T, cols testutil.Cols) {
	test.Helper()
	base := testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": fixture.issue, "agent_id": fixture.agent,
		"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous"}
	for key, value := range cols {
		base[key] = value
	}
	dbfx.Insert(test, "issue_wakeup", base)
}

// childIssue adds an open child of the fixture issue in the given status.
func (fixture idleGuardFixture) childIssue(test *testing.T, status string) string {
	test.Helper()
	return dbfx.Issue(test, "child "+status, testutil.Cols{"status": status, "parent_issue_id": fixture.issue})
}

// foundBy reports whether the fixture issue is idle under both candidate
// queries: the legacy guard scan and the step-watchdog (corrected) scan.
func (fixture idleGuardFixture) foundBy(test *testing.T) (legacy, corrected bool) {
	test.Helper()
	ctx := context.Background()
	legacyRows, err := testHandler.Queries.ListIdleStartedGuardIssues(ctx, db.ListIdleStartedGuardIssuesParams{
		WorkspaceID: parseUUID(testWorkspaceID), Statuses: idleGuardDefaultStatuses, AfterSeconds: 4 * 3600})
	if err != nil {
		test.Fatal(err)
	}
	correctedRows, err := testHandler.Queries.ListCorrectedIdleStartedGuardIssues(ctx, db.ListCorrectedIdleStartedGuardIssuesParams{
		WorkspaceID: parseUUID(testWorkspaceID), Statuses: idleGuardDefaultStatuses, AfterSeconds: 4 * 3600, StopPrefix: cheeseStopPrefix + "%"})
	if err != nil {
		test.Fatal(err)
	}
	for _, row := range legacyRows {
		legacy = legacy || uuidToString(row.ID) == fixture.issue
	}
	for _, row := range correctedRows {
		corrected = corrected || uuidToString(row.ID) == fixture.issue
	}
	return legacy, corrected
}

func (fixture idleGuardFixture) found(test *testing.T) bool {
	test.Helper()
	findings, err := testHandler.checkIdleStartedIssues(context.Background())
	if err != nil {
		test.Fatal(err)
	}
	for _, finding := range findings {
		if uuidToString(finding.IssueID) == fixture.issue {
			return true
		}
	}
	return false
}

func TestIdleStartedGuardCHE2433Shape(test *testing.T) {
	fixture := newIdleGuardFixture(test, 5)
	fixture.wakeup(test, testutil.Cols{"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "member", "filter_actor_id": testUserID})
	if !fixture.found(test) {
		test.Fatal("idle in_progress issue waiting on a member wakeup was not reported")
	}
}

func TestIdleStartedGuardShadowWritesNothing(test *testing.T) {
	fixture := newIdleGuardFixture(test, 5)
	var before, after string
	snapshot := `SELECT concat_ws('|', status, revision, last_activity_at, updated_at, metadata) FROM issue WHERE id = $1`
	dbfx.QueryRow(test, snapshot, fixture.issue).Scan(&before)
	if !fixture.found(test) {
		test.Fatal("idle issue was not reported")
	}
	dbfx.QueryRow(test, snapshot, fixture.issue).Scan(&after)
	if before != after {
		test.Fatalf("shadow pass wrote to the issue:\nbefore %s\nafter  %s", before, after)
	}
}

func TestIdleStartedGuardModeOff(test *testing.T) {
	fixture := newIdleGuardFixture(test, 5)
	for _, setting := range []string{`{"mode":"off"}`, `{}`} {
		idleGuardSetting(test, setting)
		if fixture.found(test) {
			test.Fatalf("setting %s must not report", setting)
		}
	}
}

func TestIdleStartedGuardBoundaries(test *testing.T) {
	for _, tc := range []struct {
		name    string
		setting string
		hours   float64
		want    bool
	}{
		{"just under four hours", `{"mode":"shadow"}`, 3.98, false},
		{"just over four hours", `{"mode":"shadow"}`, 4.02, true},
		{"after_hours 8 holds a five hour wait", `{"mode":"shadow","after_hours":8}`, 5, false},
		{"after_hours 8 reports nine hours", `{"mode":"shadow","after_hours":8}`, 9, true},
		{"after_hours out of range falls back to four", `{"mode":"shadow","after_hours":500}`, 5, true},
	} {
		test.Run(tc.name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, tc.hours)
			idleGuardSetting(test, tc.setting)
			if got := fixture.found(test); got != tc.want {
				test.Fatalf("reported = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIdleStartedGuardSkipsAgentOwnedContinuation(test *testing.T) {
	for name, arrange := range map[string]func(*testing.T, idleGuardFixture){
		"active task": func(test *testing.T, f idleGuardFixture) {
			dbfx.Task(test, f.agent, testutil.Cols{"issue_id": f.issue, "status": "running", "runtime_id": handlerTestRuntimeID(test)})
		},
		"at wakeup": func(test *testing.T, f idleGuardFixture) {
			f.wakeup(test, testutil.Cols{"kind": "at", "mode": "once", "next_fire_at": testutil.Raw(`now() + interval '2 days'`)})
		},
		"agent filtered event wakeup": func(test *testing.T, f idleGuardFixture) {
			f.wakeup(test, testutil.Cols{"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "agent", "filter_actor_id": f.agent})
		},
		"non-comment event wakeup": func(test *testing.T, f idleGuardFixture) {
			f.wakeup(test, testutil.Cols{"event_types": testutil.Raw(`ARRAY['issue.status_changed']`)})
		},
		"children_done condition": func(test *testing.T, f idleGuardFixture) {
			f.wakeup(test, testutil.Cols{"condition": `{"type":"children_done"}`})
		},
		"open child with a running task": func(test *testing.T, f idleGuardFixture) {
			dbfx.Task(test, f.agent, testutil.Cols{"issue_id": f.childIssue(test, "in_progress"), "status": "running", "runtime_id": handlerTestRuntimeID(test)})
		},
		"pending pr checks": func(test *testing.T, f idleGuardFixture) {
			pr := dbfx.Insert(test, "github_pull_request", testutil.Cols{"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r",
				"pr_number": 90001, "title": "t", "state": "open", "html_url": "https://example.test/pr", "pr_created_at": testutil.Raw("now()"),
				"pr_updated_at": testutil.Raw("now()"), "checks_rollup_state": "PENDING"})
			dbfx.InsertNoID(test, "issue_pull_request", testutil.Cols{"issue_id": f.issue, "pull_request_id": pr}, "issue_id = $1", f.issue)
		},
		"pr rule while pr open": func(test *testing.T, f idleGuardFixture) {
			pr := dbfx.Insert(test, "github_pull_request", testutil.Cols{"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r",
				"pr_number": 90002, "title": "t", "state": "draft", "html_url": "https://example.test/pr", "pr_created_at": testutil.Raw("now()"),
				"pr_updated_at": testutil.Raw("now()")})
			dbfx.InsertNoID(test, "issue_pull_request", testutil.Cols{"issue_id": f.issue, "pull_request_id": pr}, "issue_id = $1", f.issue)
			f.wakeup(test, testutil.Cols{"system_rule": "pr_merged"})
		},
	} {
		test.Run(name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			arrange(test, fixture)
			if fixture.found(test) {
				test.Fatal("issue with an agent-owned continuation was reported")
			}
		})
	}
}

// CHE-12237: an open child only keeps its parent quiet while the child itself
// has a live continuation. Blocked or parked children with no run, wakeup,
// pending PR check or fresh decision request left CHE-10580 idle for 3 days.
func TestIdleStartedGuardOpenChildNeedsLiveContinuation(test *testing.T) {
	for name, tc := range map[string]struct {
		status  string
		arrange func(*testing.T, idleGuardFixture)
		want    bool
	}{
		"blocked child, nothing live": {status: "blocked", want: true},
		"backlog child, nothing live": {status: "backlog", want: true},
		"child with running task": {status: "in_progress", want: false, arrange: func(test *testing.T, c idleGuardFixture) {
			dbfx.Task(test, c.agent, testutil.Cols{"issue_id": c.issue, "status": "running", "runtime_id": handlerTestRuntimeID(test)})
		}},
		"child with at wakeup": {status: "blocked", want: false, arrange: func(test *testing.T, c idleGuardFixture) {
			c.wakeup(test, testutil.Cols{"kind": "at", "mode": "once", "next_fire_at": testutil.Raw(`now() + interval '2 days'`)})
		}},
		"child with other_issue wakeup": {status: "blocked", want: false, arrange: func(test *testing.T, c idleGuardFixture) {
			c.wakeup(test, testutil.Cols{"condition": `{"type":"other_issue"}`})
		}},
		"child with disabled wakeup": {status: "blocked", want: true, arrange: func(test *testing.T, c idleGuardFixture) {
			c.wakeup(test, testutil.Cols{"kind": "at", "mode": "once", "next_fire_at": testutil.Raw(`now() + interval '2 days'`), "enabled": false})
		}},
		"child with pending pr checks": {status: "in_review", want: false, arrange: func(test *testing.T, c idleGuardFixture) {
			pr := dbfx.Insert(test, "github_pull_request", testutil.Cols{"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r",
				"pr_number": 90012, "title": "t", "state": "draft", "html_url": "https://example.test/pr", "pr_created_at": testutil.Raw("now()"),
				"pr_updated_at": testutil.Raw("now()"), "checks_rollup_state": "PENDING"})
			dbfx.InsertNoID(test, "issue_pull_request", testutil.Cols{"issue_id": c.issue, "pull_request_id": pr}, "issue_id = $1", c.issue)
		}},
		"child with fresh decision request": {status: "need_decision", want: false, arrange: func(test *testing.T, c idleGuardFixture) {
			c.openUnparkedRequest(test, 1)
		}},
		"child with stale decision request": {status: "need_decision", want: true, arrange: func(test *testing.T, c idleGuardFixture) {
			c.openUnparkedRequest(test, 73)
		}},
	} {
		test.Run(name, func(test *testing.T) {
			parent := newIdleGuardFixture(test, 5)
			// The fixture's agent comment mentions a member, a human wait the corrected scan honours.
			dbfx.Exec(test, `UPDATE comment SET content = 'idle' WHERE issue_id = $1`, parent.issue)
			child := idleGuardFixture{issue: parent.childIssue(test, tc.status), agent: parent.agent}
			if tc.arrange != nil {
				tc.arrange(test, child)
			}
			legacy, corrected := parent.foundBy(test)
			if legacy != tc.want || corrected != tc.want {
				test.Fatalf("parent reported legacy=%v corrected=%v, want %v", legacy, corrected, tc.want)
			}
		})
	}
}

func TestIdleStartedGuardIgnoresHumanOnlyWakeups(test *testing.T) {
	for name, cols := range map[string]testutil.Cols{
		"unfiltered comment wakeup": {"event_types": testutil.Raw(`ARRAY['comment.created']`)},
		"member filtered":           {"event_types": testutil.Raw(`ARRAY['issue.status_changed']`), "filter_actor_type": "member", "filter_actor_id": testUserID},
		"issue_field condition":     {"condition": `{"type":"issue_field","field":"status","value":"done"}`},
		"disabled at wakeup":        {"kind": "at", "mode": "once", "next_fire_at": testutil.Raw(`now() + interval '1 day'`), "enabled": false},
		"paused every wakeup":       {"kind": "every", "interval_seconds": 3600, "next_fire_at": testutil.Raw(`now() + interval '1 day'`), "paused_reason": "loop"},
	} {
		test.Run(name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			fixture.wakeup(test, cols)
			if !fixture.found(test) {
				test.Fatal("wakeup nothing agent-owned will satisfy kept the issue quiet")
			}
		})
	}
}

func TestIdleStartedGuardIdleClock(test *testing.T) {
	for name, arrange := range map[string]func(*testing.T, idleGuardFixture){
		"recent member comment": func(test *testing.T, f idleGuardFixture) { dbfx.Comment(test, f.issue, "still here") },
		"recent member activity": func(test *testing.T, f idleGuardFixture) {
			dbfx.Insert(test, "activity_log", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": f.issue, "actor_type": "member", "actor_id": testUserID, "action": "updated"})
		},
		"recent agent task": func(test *testing.T, f idleGuardFixture) {
			dbfx.Task(test, f.agent, testutil.Cols{"issue_id": f.issue, "status": "completed", "runtime_id": handlerTestRuntimeID(test), "completed_at": testutil.Raw("now()")})
		},
	} {
		test.Run(name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			arrange(test, fixture)
			if fixture.found(test) {
				test.Fatal("recent activity did not reset the idle clock")
			}
		})
	}
	test.Run("system writes do not reset", func(test *testing.T) {
		fixture := newIdleGuardFixture(test, 5)
		dbfx.Comment(test, fixture.issue, "guard note", testutil.Cols{"author_type": "system", "author_id": "00000000-0000-0000-0000-000000000000"})
		dbfx.Insert(test, "activity_log", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issue, "actor_type": "system", "action": "status_changed"})
		dbfx.Exec(test, `UPDATE issue SET metadata = metadata || '{"k":1}'::jsonb, last_activity_at = now(), updated_at = now() WHERE id = $1`, fixture.issue)
		if !fixture.found(test) {
			test.Fatal("system comment, activity or metadata write reset the idle clock")
		}
	})
}

func TestIdleStartedGuardStatusOutOfScope(test *testing.T) {
	for _, status := range []string{"in_review", "need_decision", "blocked", "merged", "todo", "done"} {
		test.Run(status, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			dbfx.Exec(test, `UPDATE issue SET status = $1 WHERE id = $2`, status, fixture.issue)
			if fixture.found(test) {
				test.Fatalf("status %s must be outside the covered set", status)
			}
		})
	}
	test.Run("agent_review is covered", func(test *testing.T) {
		fixture := newIdleGuardFixture(test, 5)
		dbfx.Exec(test, `UPDATE issue SET status = 'agent_review' WHERE id = $1`, fixture.issue)
		if !fixture.found(test) {
			test.Fatal("agent_review must be covered")
		}
	})
	test.Run("statuses setting widens the set", func(test *testing.T) {
		fixture := newIdleGuardFixture(test, 5)
		dbfx.Exec(test, `UPDATE issue SET status = 'merged' WHERE id = $1`, fixture.issue)
		idleGuardSetting(test, `{"mode":"shadow","statuses":["merged"]}`)
		if !fixture.found(test) {
			test.Fatal("listed status was not covered")
		}
	})
}

func TestIdleStartedGuardSkipsIssueWithGuardReceipt(test *testing.T) {
	fixture := newIdleGuardFixture(test, 5)
	dbfx.Exec(test, `INSERT INTO issue_idle_guard (issue_id, workspace_id, state) SELECT id, workspace_id, 'done' FROM issue WHERE id = $1`, fixture.issue)
	if fixture.found(test) {
		test.Fatal("issue with an idle_guard episode was reported again")
	}
}

// The boundary cases only mean something if the fixture stores the age it was
// asked for, so read the stored age back (fractional hours must not truncate).
func TestIdleStartedGuardFixtureStoresFractionalAge(test *testing.T) {
	fixture := newIdleGuardFixture(test, 3.98)
	var hours float64
	dbfx.QueryRow(test, `SELECT extract(epoch FROM now() - created_at) / 3600 FROM comment WHERE issue_id = $1`, fixture.issue).Scan(&hours)
	if hours < 3.97 || hours > 3.99 {
		test.Fatalf("stored comment age = %.4f h, want about 3.98 h", hours)
	}
}

// openUnparkedRequest opens a decision request created hoursOld ago on the fixture
// issue. The issue stays in_progress and carries no park record, so the answer
// wakes the asker (CHE-6460 D1d).
func (fixture idleGuardFixture) openUnparkedRequest(test *testing.T, hoursOld float64) {
	test.Helper()
	session := dbfx.Insert(test, "chat_session", testutil.Cols{"workspace_id": testWorkspaceID, "agent_id": fixture.agent, "creator_id": testUserID, "title": "idle request"})
	ping := dbfx.Insert(test, "chat_message", testutil.Cols{"chat_session_id": session, "role": "assistant", "content": "Approve?", "message_kind": "decision_request", "sent_via": "task_token"})
	request := dbfx.Insert(test, "decision_request", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issue, "asking_agent_id": fixture.agent, "human_user_id": testUserID,
		"chat_session_id": session, "ping_message_id": ping, "ask": "Approve?", "escalation_class": "reversible", "origin": "asked", "status": "open"})
	dbfx.Exec(test, `UPDATE decision_request SET created_at = now() - make_interval(secs => $1) WHERE id = $2`, hoursOld*3600, request)
}

// CHE-6460 D1d: an open unparked request under 72 h is a continuation, because
// the answer wakes the asker. At 72 h or more, or with a park record, the guard
// acts as before.
func TestIdleStartedGuardOpenUnparkedRequest(test *testing.T) {
	for name, tc := range map[string]struct {
		hoursOld float64
		parked   bool
		want     bool
	}{
		"1 h old, unparked":  {hoursOld: 1, want: false},
		"73 h old, unparked": {hoursOld: 73, want: true},
		"1 h old, parked":    {hoursOld: 1, parked: true, want: true},
	} {
		test.Run(name, func(test *testing.T) {
			fixture := newIdleGuardFixture(test, 5)
			fixture.openUnparkedRequest(test, tc.hoursOld)
			if tc.parked {
				dbfx.InsertNoID(test, "issue_decision_park", testutil.Cols{"issue_id": fixture.issue, "workspace_id": testWorkspaceID,
					"prior_status": "in_progress", "to_status": "need_decision"}, "issue_id = $1", fixture.issue)
			}
			if got := fixture.found(test); got != tc.want {
				test.Fatalf("listed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIdleStartedGuardGroupedStallModes(test *testing.T) {
	runGuardsSetting := func(test *testing.T, patch string) {
		test.Helper()
		dbfx.Exec(test, `UPDATE workspace SET settings = settings || $1::jsonb WHERE id = $2`, patch, testWorkspaceID)
	}
	test.Run("run_guards.stall=off overrides legacy act", func(test *testing.T) {
		fixture := newIdleGuardFixture(test, 5)
		runGuardsSetting(test, `{"idle_started_guard":{"mode":"act"},"run_guards":{"stall":"off"}}`)
		if fixture.found(test) {
			test.Fatal("run_guards.stall=off must suppress findings")
		}
	})
	test.Run("run_guards.stall=warn enables shadow mode without legacy key", func(test *testing.T) {
		fixture := newIdleGuardFixture(test, 5)
		runGuardsSetting(test, `{"idle_started_guard":{},"run_guards":{"stall":"warn"}}`)
		findings, err := testHandler.checkIdleStartedIssues(context.Background())
		if err != nil {
			test.Fatal(err)
		}
		var matched *idleGuardFinding
		for i := range findings {
			if uuidToString(findings[i].IssueID) == fixture.issue {
				matched = &findings[i]
				break
			}
		}
		if matched == nil || matched.mode != "shadow" {
			test.Fatalf("matched finding = %+v, want mode=shadow", matched)
		}
	})
	test.Run("run_guards.stall=block maps to act mode", func(test *testing.T) {
		fixture := newIdleGuardFixture(test, 5)
		runGuardsSetting(test, `{"idle_started_guard":{"mode":"off"},"run_guards":{"stall":"block"}}`)
		findings, err := testHandler.checkIdleStartedIssues(context.Background())
		if err != nil {
			test.Fatal(err)
		}
		var matched *idleGuardFinding
		for i := range findings {
			if uuidToString(findings[i].IssueID) == fixture.issue {
				matched = &findings[i]
				break
			}
		}
		if matched == nil || matched.mode != "act" {
			test.Fatalf("matched finding = %+v, want mode=act", matched)
		}
	})
}

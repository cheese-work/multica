package service

import (
	"context"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

func TestRuntimeRecoveryTransition(t *testing.T) {
	now := time.Now()
	seen := now.Add(-10 * time.Minute)
	meta := func(commit, broker string) []byte {
		return []byte(`{"cli_commit":"` + commit + `","daemon_sandbox":{"broker":"` + broker + `"}}`)
	}
	for _, tc := range []struct {
		name    string
		prev    *RuntimeRecoveryBaseline
		status  string
		next    []byte
		want    string
		wantKey bool
	}{
		{"first registration", nil, "online", meta("a", "ready"), "", false},
		{"broker missing to ready", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "missing")}, "online", meta("a", "ready"), RuntimeRecoveryBrokerReady, true},
		{"broker error to ready", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "error")}, "online", meta("a", "ready"), RuntimeRecoveryBrokerReady, true},
		{"broker still ready", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "ready")}, "online", meta("a", "ready"), "", false},
		{"broker unreported before", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "")}, "online", meta("a", "ready"), "", false},
		{"daemon upgrade while online", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "ready")}, "online", meta("b", "ready"), RuntimeRecoveryCLIUpgrade, true},
		{"upgrade but not online", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "ready")}, "offline", meta("b", "ready"), "", false},
		{"offline for 10m then online", &RuntimeRecoveryBaseline{Status: "offline", LastSeenAt: seen, Metadata: meta("a", "ready")}, "online", meta("a", "ready"), RuntimeRecoveryOnline, true},
		{"offline for 30s then online", &RuntimeRecoveryBaseline{Status: "offline", LastSeenAt: now.Add(-30 * time.Second), Metadata: meta("a", "ready")}, "online", meta("a", "ready"), "", false},
		{"online to online", &RuntimeRecoveryBaseline{Status: "online", LastSeenAt: seen, Metadata: meta("a", "ready")}, "online", meta("a", "ready"), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, key, ok := RuntimeRecoveryTransition(tc.prev, tc.status, tc.next, now)
			if ok != tc.wantKey || kind != tc.want || (ok && key == "") {
				t.Fatalf("got (%q, %q, %v), want kind %q ok %v", kind, key, ok, tc.want, tc.wantKey)
			}
			if again, key2, _ := RuntimeRecoveryTransition(tc.prev, tc.status, tc.next, now); again != kind || key2 != key {
				t.Fatalf("key is not stable: %q vs %q", key, key2)
			}
		})
	}
}

const testStopPrefix = "Blockers: hold"

// recoveryEnv is a blocked issue whose last run failed on the agent's runtime.
type recoveryEnv struct {
	f       principalFixture
	s       *TaskService
	issue   string
	agent   string
	runtime string
}

func newRecoveryEnv(t *testing.T) recoveryEnv {
	t.Helper()
	f, _, issue, agent := wakeFixture(t)
	id := util.UUIDToString(issue)
	f.Cleanup(t, "DELETE FROM runtime_recovery_wake WHERE issue_id=$1", id)
	f.Cleanup(t, "DELETE FROM activity_log WHERE issue_id=$1", id)
	f.Exec(t, `UPDATE issue SET status='blocked',assignee_type='agent',assignee_id=$2 WHERE id=$1`, id, agent)
	var runtime string
	f.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id=$1`, agent).Scan(&runtime)
	f.Task(t, agent, testutil.Cols{"issue_id": id, "status": "failed", "runtime_id": runtime, "completed_at": testutil.Raw("clock_timestamp()")})
	return recoveryEnv{f: f, s: f.svc.TaskSvc, issue: id, agent: agent, runtime: runtime}
}

func (e recoveryEnv) wake(t *testing.T, key string) int {
	t.Helper()
	n, err := e.s.WakeBlockedIssuesForRuntime(context.Background(), parseTestUUID(t, e.f.WorkspaceID), parseTestUUID(t, e.runtime), RuntimeRecoveryBrokerReady, key, testStopPrefix)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e recoveryEnv) active(t *testing.T) int {
	t.Helper()
	return e.f.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, e.issue)
}

func TestRuntimeRecoveryWakesEligibleBlockedIssueOnce(t *testing.T) {
	e := newRecoveryEnv(t)
	if n := e.wake(t, "k1"); n != 1 || e.active(t) != 1 {
		t.Fatalf("first transition woke %d, active %d; want 1 and 1", n, e.active(t))
	}
	if got := e.f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action=$2`, e.issue, ActivityRuntimeRecoveryWake); got != 1 {
		t.Fatalf("timeline entries = %d, want 1", got)
	}
	e.f.Exec(t, `UPDATE agent_task_queue SET status='failed',completed_at=clock_timestamp() WHERE issue_id=$1`, e.issue)
	if n := e.wake(t, "k1"); n != 0 || e.active(t) != 0 {
		t.Fatalf("repeated transition woke %d, active %d; want 0 and 0", n, e.active(t))
	}
	if n := e.wake(t, "k2"); n != 1 {
		t.Fatalf("new transition woke %d, want 1", n)
	}
}

func TestRuntimeRecoveryLeavesHeldIssuesAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, e recoveryEnv)
	}{
		{"already running", func(t *testing.T, e recoveryEnv) {
			e.f.Task(t, e.agent, testutil.Cols{"issue_id": e.issue, "status": "running", "runtime_id": e.runtime})
		}},
		{"stop line first", func(t *testing.T, e recoveryEnv) {
			e.f.Exec(t, `UPDATE issue SET description=E'Blockers: hold now\nrest' WHERE id=$1`, e.issue)
		}},
		{"parent delivery stop", func(t *testing.T, e recoveryEnv) {
			p := e.f.Issue(t, "stopped parent", testutil.Cols{"metadata": testutil.Raw(`'{"delivery_stop":"stopped"}'::jsonb`)})
			e.f.Exec(t, `UPDATE issue SET parent_issue_id=$2 WHERE id=$1`, e.issue, p)
		}},
		{"paused project", func(t *testing.T, e recoveryEnv) {
			p := e.f.Project(t, "paused", testutil.Cols{"status": "paused"})
			e.f.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, e.issue, p)
		}},
		{"open decision request", func(t *testing.T, e recoveryEnv) {
			e.f.Cleanup(t, `DELETE FROM decision_request WHERE issue_id=$1`, e.issue)
			e.f.Exec(t, `INSERT INTO decision_request(workspace_id,issue_id,asking_agent_id,human_user_id,chat_session_id,escalation_class,origin,status) VALUES ($1,$2,$3,$4,gen_random_uuid(),'reversible','asked','open')`, e.f.WorkspaceID, e.issue, e.agent, e.f.UserID)
		}},
		{"unmet blocker", func(t *testing.T, e recoveryEnv) {
			b := e.f.Issue(t, "open blocker")
			e.f.Cleanup(t, `DELETE FROM issue_blocker WHERE issue_id=$1`, e.issue)
			e.f.Exec(t, `INSERT INTO issue_blocker(workspace_id,issue_id,blocker_issue_id,created_by_type,created_by_id) VALUES ($1,$2,$3,'member',$4)`, e.f.WorkspaceID, e.issue, b, e.f.UserID)
		}},
		{"member assignee", func(t *testing.T, e recoveryEnv) {
			e.f.Exec(t, `UPDATE issue SET assignee_type='member',assignee_id=$2 WHERE id=$1`, e.issue, e.f.UserID)
		}},
		{"last run on another runtime", func(t *testing.T, e recoveryEnv) {
			other := e.f.Runtime(t, "other-rt")
			e.f.Exec(t, `UPDATE agent_task_queue SET runtime_id=$2 WHERE issue_id=$1`, e.issue, other)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			tc.setup(t, e)
			before := e.active(t)
			if n := e.wake(t, "k1"); n != 0 || e.active(t) != before {
				t.Fatalf("woke %d, active %d -> %d; want no wake", n, before, e.active(t))
			}
		})
	}
}

func TestRuntimeRecoveryWakesByFailingPRWithoutRunHistory(t *testing.T) {
	for _, tc := range []struct {
		name, rollup string
		want         int
	}{{"failing checks", "FAILURE", 1}, {"passing checks", "SUCCESS", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			e.f.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id=$1`, e.issue)
			var pr string
			e.f.QueryRow(t, `INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, head_sha, api_merge_state_status, checks_rollup_state)
				VALUES ($1, 1, 'acme', 'widget', 158, 't', 'open', 'https://github.com/acme/widget/pull/158', now(), now(), 'h1', 'CLEAN', $2) RETURNING id`, e.f.WorkspaceID, tc.rollup).Scan(&pr)
			e.f.Cleanup(t, `DELETE FROM github_pull_request WHERE id=$1`, pr)
			e.f.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id=$1`, pr)
			e.f.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, e.issue, pr)
			if n := e.wake(t, "k1"); n != tc.want {
				t.Fatalf("woke %d, want %d", n, tc.want)
			}
		})
	}
}

func TestRuntimeRecoveryIgnoresIssueWithoutRunHistoryOrPR(t *testing.T) {
	e := newRecoveryEnv(t)
	e.f.Exec(t, `DELETE FROM agent_task_queue WHERE issue_id=$1`, e.issue)
	if n := e.wake(t, "k1"); n != 0 {
		t.Fatalf("woke %d, want 0", n)
	}
}

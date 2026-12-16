package service

import (
	"context"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestGitHubRateResumeWakeAtClampsAndAddsJitter(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		reset time.Time
		want  time.Time
	}{
		{"future reset", now.Add(10 * time.Minute), now.Add(10*time.Minute + 20*time.Second)},
		{"reset in the past", now.Add(-time.Hour), now.Add(20 * time.Second)},
		{"reset beyond the cap", now.Add(24 * time.Hour), now.Add(GitHubRateResumeMaxWait + 20*time.Second)},
	} {
		if got := GitHubRateResumeWakeAt(tc.reset, now, 20*time.Second); !got.Equal(tc.want) {
			t.Fatalf("%s: wake at %v, want %v", tc.name, got, tc.want)
		}
	}
	for i := 0; i < 200; i++ {
		if j := githubRateResumeJitter(); j < 15*time.Second || j > 45*time.Second {
			t.Fatalf("jitter %v outside 15s..45s", j)
		}
	}
}

// rateEnv is an in_progress issue whose run just hit a GitHub rate limit.
type rateEnv struct {
	recoveryEnv
	task db.AgentTaskQueue
}

func newRateEnv(t *testing.T) rateEnv {
	t.Helper()
	e := newRecoveryEnv(t)
	e.f.Cleanup(t, "DELETE FROM github_rate_limit_resume WHERE issue_id=$1", e.issue)
	e.f.Exec(t, `UPDATE issue SET status='in_progress' WHERE id=$1`, e.issue)
	id := e.f.Task(t, e.agent, testutil.Cols{"issue_id": e.issue, "status": "running", "runtime_id": e.runtime})
	task, err := e.f.q.GetAgentTask(context.Background(), parseTestUUID(t, id))
	if err != nil {
		t.Fatal(err)
	}
	return rateEnv{recoveryEnv: e, task: task}
}

func (e rateEnv) schedule(t *testing.T, reset time.Time) *db.GithubRateLimitResume {
	t.Helper()
	row, err := e.s.ScheduleGitHubRateLimitResume(context.Background(), parseTestUUID(t, e.f.WorkspaceID), e.task, reset, time.Now())
	if err != nil || row == nil {
		t.Fatalf("schedule = %v, %v", row, err)
	}
	return row
}

// endRun finishes the run that hit the limit, so the issue is idle.
func (e rateEnv) endRun(t *testing.T) {
	t.Helper()
	e.f.Exec(t, `UPDATE agent_task_queue SET status='failed',completed_at=clock_timestamp() WHERE issue_id=$1`, e.issue)
}

func (e rateEnv) sweep(t *testing.T, at time.Time) int {
	t.Helper()
	n, err := e.s.WakeDueGitHubRateLimitResumes(context.Background(), at, testStopPrefix)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGitHubRateResumeWakesOwnerAtResetOnceWithoutStatusChange(t *testing.T) {
	e := newRateEnv(t)
	reset := time.Now().Add(10 * time.Minute)
	row := e.schedule(t, reset)
	if lag := row.WakeAt.Time.Sub(reset); lag < 15*time.Second || lag > 45*time.Second {
		t.Fatalf("wake lag after reset = %v, want 15s..45s", lag)
	}
	e.endRun(t)
	if n := e.sweep(t, reset); n != 0 {
		t.Fatalf("woke %d before the reset plus jitter, want 0", n)
	}
	if n := e.sweep(t, reset.Add(time.Minute)); n != 1 || e.active(t) != 1 {
		t.Fatalf("woke %d, active %d at reset+jitter; want 1 and 1", n, e.active(t))
	}
	var status, assignee string
	e.f.QueryRow(t, `SELECT status, assignee_id::text FROM issue WHERE id=$1`, e.issue).Scan(&status, &assignee)
	if status != "in_progress" || assignee != e.agent {
		t.Fatalf("issue moved to %s/%s; want in_progress on its owner", status, assignee)
	}
	if got := e.f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action=$2 AND details->>'outcome'='woke'`, e.issue, ActivityGitHubRateLimitResume); got != 1 {
		t.Fatalf("receipts = %d, want 1", got)
	}
	e.endRun(t)
	if n := e.sweep(t, reset.Add(time.Hour)); n != 0 || e.active(t) != 0 {
		t.Fatalf("second sweep woke %d, active %d; want 0 and 0", n, e.active(t))
	}
}

func TestGitHubRateResumeDedupesPerIssueKeepingLaterWake(t *testing.T) {
	e := newRateEnv(t)
	first := e.schedule(t, time.Now().Add(20*time.Minute))
	second := e.schedule(t, time.Now().Add(5*time.Minute))
	if got := e.f.Count(t, `SELECT count(*) FROM github_rate_limit_resume WHERE issue_id=$1`, e.issue); got != 1 {
		t.Fatalf("rows = %d, want 1", got)
	}
	if !second.WakeAt.Time.Equal(first.WakeAt.Time) && second.WakeAt.Time.Before(first.WakeAt.Time) {
		t.Fatalf("repeat report moved the wake earlier: %v < %v", second.WakeAt.Time, first.WakeAt.Time)
	}
}

func TestGitHubRateResumeWaitsForTheRunningRunThenWakes(t *testing.T) {
	e := newRateEnv(t)
	reset := time.Now().Add(time.Minute)
	e.schedule(t, reset)
	if n := e.sweep(t, reset.Add(time.Minute)); n != 0 || e.active(t) != 1 {
		t.Fatalf("woke %d, active %d while the run is live; want 0 and 1 (no second run)", n, e.active(t))
	}
	e.endRun(t)
	if n := e.sweep(t, reset.Add(2*time.Minute)); n != 1 {
		t.Fatalf("woke %d after the run ended, want 1", n)
	}
}

func TestGitHubRateResumeSkipsIneligibleIssues(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, e rateEnv)
	}{
		{"done", func(t *testing.T, e rateEnv) { e.f.Exec(t, `UPDATE issue SET status='done' WHERE id=$1`, e.issue) }},
		{"stop line first", func(t *testing.T, e rateEnv) {
			e.f.Exec(t, `UPDATE issue SET description=E'Blockers: hold now\nrest' WHERE id=$1`, e.issue)
		}},
		{"paused project", func(t *testing.T, e rateEnv) {
			p := e.f.Project(t, "paused", testutil.Cols{"status": "paused"})
			e.f.Exec(t, `UPDATE issue SET project_id=$2 WHERE id=$1`, e.issue, p)
		}},
		{"unassigned", func(t *testing.T, e rateEnv) {
			e.f.Exec(t, `UPDATE issue SET assignee_type=NULL, assignee_id=NULL WHERE id=$1`, e.issue)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRateEnv(t)
			reset := time.Now()
			e.schedule(t, reset)
			e.endRun(t)
			tc.setup(t, e)
			if n := e.sweep(t, reset.Add(time.Minute)); n != 0 || e.active(t) != 0 {
				t.Fatalf("woke %d, active %d; want 0 and 0", n, e.active(t))
			}
			if got := e.f.Count(t, `SELECT count(*) FROM github_rate_limit_resume WHERE issue_id=$1 AND outcome='skipped'`, e.issue); got != 1 {
				t.Fatalf("skipped rows = %d, want 1", got)
			}
		})
	}
}

func TestGitHubRateResumeParkedBlockedIssueStillWakes(t *testing.T) {
	e := newRateEnv(t)
	reset := time.Now()
	e.schedule(t, reset)
	e.endRun(t)
	e.f.Exec(t, `UPDATE issue SET status='blocked' WHERE id=$1`, e.issue)
	if n := e.sweep(t, reset.Add(time.Minute)); n != 1 {
		t.Fatalf("woke %d, want 1: a blocked issue must not sleep past the reset", n)
	}
}

func TestGitHubRateResumeChatTaskSchedulesNothing(t *testing.T) {
	e := newRateEnv(t)
	task := e.task
	task.IssueID.Valid = false
	row, err := e.s.ScheduleGitHubRateLimitResume(context.Background(), parseTestUUID(t, e.f.WorkspaceID), task, time.Now(), time.Now())
	if row != nil || err != nil {
		t.Fatalf("schedule for a run with no issue = %v, %v; want nothing", row, err)
	}
}

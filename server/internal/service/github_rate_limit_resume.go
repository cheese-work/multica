package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-12263: a run that hit a GitHub rate limit reports when it resets; the
// server wakes the issue's agent shortly after, so no issue sleeps past the
// reset. The issue never changes status and no human is asked.
const (
	ActivityGitHubRateLimitResume = wakeupActivityGitHubRateLimitResume

	// GitHubRateResumeMaxWait bounds a reported reset, so a bad header never
	// parks an issue for more than a little over the primary limit's window.
	GitHubRateResumeMaxWait = 70 * time.Minute
	// The wake lands 15-45 s after the reset so parked issues do not all hit
	// GitHub in the same second.
	githubRateResumeMinJitter  = 15 * time.Second
	githubRateResumeJitterSpan = 30 * time.Second
	// A row still pending this long after its wake time is dropped.
	githubRateResumeStaleAfter = 2 * time.Hour
	githubRateResumeBatch      = 50
)

// GitHubRateResumeWakeAt is the reset, clamped into [now, now+max wait], plus
// the jitter.
func GitHubRateResumeWakeAt(resetAt, now time.Time, jitter time.Duration) time.Time {
	if resetAt.Before(now) {
		resetAt = now
	}
	if limit := now.Add(GitHubRateResumeMaxWait); resetAt.After(limit) {
		resetAt = limit
	}
	return resetAt.Add(jitter)
}

func githubRateResumeJitter() time.Duration {
	return githubRateResumeMinJitter + rand.N(githubRateResumeJitterSpan+1)
}

// ScheduleGitHubRateLimitResume records the resume for the issue of a run that
// ended on a GitHub rate limit. At most one resume is pending per issue; a
// repeat report keeps the later time. A run with no issue schedules nothing.
func (s *TaskService) ScheduleGitHubRateLimitResume(ctx context.Context, workspaceID pgtype.UUID, task db.AgentTaskQueue, resetAt, now time.Time) (*db.GithubRateLimitResume, error) {
	if !task.IssueID.Valid {
		return nil, nil
	}
	row, err := s.Queries.ScheduleGitHubRateLimitResume(ctx, db.ScheduleGitHubRateLimitResumeParams{
		WorkspaceID: workspaceID, IssueID: task.IssueID, TaskID: task.ID,
		ResetAt: pgtype.Timestamptz{Time: resetAt.UTC(), Valid: true},
		WakeAt:  pgtype.Timestamptz{Time: GitHubRateResumeWakeAt(resetAt, now, githubRateResumeJitter()), Valid: true},
	})
	if err != nil {
		return nil, fmt.Errorf("schedule github rate limit resume: %w", err)
	}
	return &row, nil
}

// WakeDueGitHubRateLimitResumes enqueues one run for each issue whose resume is
// due and idle, and records a receipt on its timeline. An issue that is no
// longer eligible (closed, held, waiting on a decision) is settled as skipped.
// It returns the number of runs enqueued. An issue whose first description line
// starts with stopPrefix is held.
func (s *TaskService) WakeDueGitHubRateLimitResumes(ctx context.Context, now time.Time, stopPrefix string) (int, error) {
	if _, err := s.Queries.ExpireStaleGitHubRateLimitResumes(ctx, pgtype.Timestamptz{Time: now.Add(-githubRateResumeStaleAfter), Valid: true}); err != nil {
		return 0, fmt.Errorf("expire github rate limit resumes: %w", err)
	}
	rows, err := s.Queries.ClaimDueGitHubRateLimitResumes(ctx, db.ClaimDueGitHubRateLimitResumesParams{
		Now: pgtype.Timestamptz{Time: now, Valid: true}, PageLimit: githubRateResumeBatch,
	})
	if err != nil {
		return 0, fmt.Errorf("claim github rate limit resumes: %w", err)
	}
	woken := 0
	for _, r := range rows {
		taskID, outcome, reason := s.wakeGitHubRateLimitResume(ctx, r, stopPrefix)
		if err := s.Queries.SettleGitHubRateLimitResume(ctx, db.SettleGitHubRateLimitResumeParams{ID: r.ID, Outcome: pgtype.Text{String: outcome, Valid: true}, ResumeTaskID: taskID}); err != nil {
			slog.Warn("github rate limit resume: settle failed", "issue_id", util.UUIDToString(r.IssueID), "error", err)
		}
		if outcome == "woke" {
			woken++
		}
		if issue, err := s.Queries.GetIssue(ctx, r.IssueID); err == nil {
			d := map[string]any{"outcome": outcome, "reset_at": r.ResetAt.Time.UTC().Format(time.RFC3339), "task_id": util.UUIDToString(r.TaskID)}
			if taskID.Valid {
				d["resume_task_id"] = util.UUIDToString(taskID)
			}
			if reason != "" {
				d["reason"] = reason
			}
			s.recordSystemWakeActivity(ctx, issue, ActivityGitHubRateLimitResume, d)
		}
	}
	return woken, nil
}

func (s *TaskService) wakeGitHubRateLimitResume(ctx context.Context, r db.GithubRateLimitResume, stopPrefix string) (pgtype.UUID, string, string) {
	ok, err := s.Queries.GitHubRateLimitResumeEligible(ctx, db.GitHubRateLimitResumeEligibleParams{IssueID: r.IssueID, StopPrefix: stopPrefix + "%"})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, "skipped", "eligibility check failed: " + err.Error()
	}
	if !ok {
		return pgtype.UUID{}, "skipped", "issue is closed, held or waiting on a decision"
	}
	issue, err := s.Queries.GetIssue(ctx, r.IssueID)
	if err != nil {
		return pgtype.UUID{}, "skipped", "load issue failed: " + err.Error()
	}
	task, err := s.EnqueueTaskForIssue(ctx, issue)
	if err != nil {
		slog.Info("github rate limit resume refused", "issue_id", util.UUIDToString(r.IssueID), "error", err)
		return pgtype.UUID{}, "skipped", err.Error()
	}
	return task.ID, "woke", ""
}

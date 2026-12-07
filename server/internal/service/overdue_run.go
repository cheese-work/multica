package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// signalAdmittedOverdueRun runs in the enqueue or deferred-promotion transaction, never in a preview.
func signalAdmittedOverdueRun(ctx context.Context, q *db.Queries, issueID pgtype.UUID) error {
	if readOnly, _ := ctx.Value(readOnlyRunBudgetKey{}).(bool); readOnly {
		return nil
	}
	if err := recordOverdueRun(ctx, q, issueID, time.Now()); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("overdue run signal: %w", err)
	}
	return nil
}

// recordOverdueRun writes at most one signal per issue and ICT day. The caller
// holds a transaction through enqueue or promotion, so the issue lock serializes
// concurrent triggers and the signal commits with the run.
func recordOverdueRun(ctx context.Context, q *db.Queries, issueID pgtype.UUID, now time.Time) error {
	issue, err := q.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	ict := time.FixedZone("ICT", 7*60*60)
	day := now.In(ict).Format("2006-01-02")
	if !issue.DueDate.Valid || issue.DueDate.Time.Format("2006-01-02") >= day {
		return nil
	}
	if _, err = q.LockIssueRunBudget(ctx, issueID); err != nil {
		return err
	}
	issue, err = q.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	if !issue.DueDate.Valid || issue.DueDate.Time.Format("2006-01-02") >= day {
		return nil
	}
	category, err := issuestatus.CategoryWithError(ctx, q, issue.WorkspaceID, issue.Status)
	if err != nil {
		return err
	}
	if category != "started" {
		return nil
	}
	start, _ := time.ParseInLocation("2006-01-02", day, ict)
	n, err := q.CountOverdueRunSignals(ctx, db.CountOverdueRunSignalsParams{IssueID: issueID, CreatedAt: pgtype.Timestamptz{Time: start, Valid: true}, CreatedAt_2: pgtype.Timestamptz{Time: start.AddDate(0, 0, 1), Valid: true}})
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	details, err := json.Marshal(map[string]string{"due_date": issue.DueDate.Time.Format("2006-01-02"), "date_ict": day, "message": "Run admitted after the issue due date."})
	if err != nil {
		return err
	}
	_, err = q.CreateActivity(ctx, db.CreateActivityParams{WorkspaceID: issue.WorkspaceID, IssueID: issueID, ActorType: pgtype.Text{String: "system", Valid: true}, Action: "overdue_run", Details: details, CreatedAt: pgtype.Timestamptz{Time: now, Valid: true}})
	if err != nil {
		return fmt.Errorf("record overdue run: %w", err)
	}
	return nil
}

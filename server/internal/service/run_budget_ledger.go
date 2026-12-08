package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// The run-budget ledger (CHE-2297 L2a). The guard no longer counts task rows:
// it reads the issue's balance, the sum of its entries.
//
//	window:<window id>   the credit that opens a window: the cap in force minus
//	                     the runs already counted in it. Written lazily by the
//	                     first admission or debit, so an issue at 38 of 40 on
//	                     the day of deploy starts with 2.
//	run:<task id>        -1 for each run inserted.
//	raise:<activity id>  the runs a person added with a raise.
//	cap:<uuid>           the difference when the workflow's cap was edited, so
//	                     the open window follows the cap in force.
//
// The window id is the window's start time (RunBudgetStart), the same value
// the L1a notices use as their claim key. The balance is the sum of the
// issue's entries in every window, so a new window's credit adds to the runs
// left in the old one, or is reduced by the runs it overspent.
const (
	runBudgetKindWindow = "window"
	runBudgetKindRun    = "run"
	runBudgetKindRaise  = "raise"
	runBudgetKindCap    = "cap"
	// forgive zeroes the debt an old window ran up, when a person's top-up
	// opens the next one (CHE-5331): a top-up buys a fresh window, so the
	// issue is not left "over" with runs unused.
	runBudgetKindForgive = "forgive"
)

type readOnlyRunBudgetKey struct{}

// readOnlyRunBudget marks a guard that runs on the pool, before the admission
// transaction. It reads the budget without the issue lock and writes no ledger
// entry: a write outside the lock can land between a locked admission's cap
// read and its balance read. The locked guard in the transaction decides.
func readOnlyRunBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyRunBudgetKey{}, true)
}

func runBudgetWindowID(since time.Time) string {
	return since.UTC().Format(time.RFC3339Nano)
}

func recordRunBudgetEntry(ctx context.Context, q *db.Queries, issue db.Issue, windowID, kind, key string, delta, capDelta int) error {
	return q.InsertIssueRunBudgetEntry(ctx, db.InsertIssueRunBudgetEntryParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
		WindowID: windowID, Kind: kind, EventKey: key, RunsDelta: int32(delta), CapDelta: int32(capDelta),
	})
}

// openRunBudget locks the issue row until the caller's transaction ends, opens
// the current window's ledger and returns the issue, its usage and the issue's
// run balance. The lock is what makes the balance read and the debit one step:
// callers that enqueue outside a transaction get no atomicity from it.
// exceptTask is the run whose own debit is about to be written, so the credit
// does not count it (zero UUID: none). usage is nil for an issue that is not
// budgeted; a missing issue returns pgx.ErrNoRows.
func openRunBudget(ctx context.Context, q *db.Queries, issueID, exceptTask pgtype.UUID) (db.Issue, *runBudgetUsage, int64, error) {
	readOnly, _ := ctx.Value(readOnlyRunBudgetKey{}).(bool)
	if !readOnly {
		if _, err := q.LockIssueRunBudget(ctx, issueID); err != nil {
			return db.Issue{}, nil, 0, err
		}
	}
	issue, err := q.GetIssue(ctx, issueID)
	if err != nil {
		return db.Issue{}, nil, 0, err
	}
	usage, err := loadRunBudgetUsage(ctx, q, issue)
	if err != nil || usage == nil {
		return issue, nil, 0, err
	}
	windowID := runBudgetWindowID(usage.Since)
	counted, err := q.CountIssueRunsSinceExcept(ctx, db.CountIssueRunsSinceExceptParams{
		IssueID: issue.ID, Since: pgtype.Timestamptz{Time: usage.Since, Valid: true}, ExceptTaskID: exceptTask,
	})
	if err != nil {
		return issue, nil, 0, fmt.Errorf("run budget: count runs: %w", err)
	}
	if readOnly {
		balance, err := peekRunBudgetBalance(ctx, q, issue, usage, windowID, int(counted))
		return issue, usage, balance, err
	}
	if err := recordRunBudgetEntry(ctx, q, issue, windowID, runBudgetKindWindow, runBudgetKindWindow+":"+windowID, usage.Max-int(counted), usage.Max); err != nil {
		return issue, nil, 0, fmt.Errorf("run budget: open window: %w", err)
	}
	// A cap edited since the ledger last saw it moves the balance by the same
	// amount; the lock makes the read-and-write one step.
	held, err := q.SumIssueRunBudgetCap(ctx, db.SumIssueRunBudgetCapParams{IssueID: issue.ID, WindowID: windowID})
	if err != nil {
		return issue, nil, 0, fmt.Errorf("run budget: held cap: %w", err)
	}
	if diff := usage.Max - int(held); diff != 0 {
		if err := recordRunBudgetEntry(ctx, q, issue, windowID, runBudgetKindCap, runBudgetKindCap+":"+util.UUIDToString(dbid.NewV7()), diff, diff); err != nil {
			return issue, nil, 0, fmt.Errorf("run budget: follow cap: %w", err)
		}
	}
	balance, err := runBudgetBalance(ctx, q, issue.ID)
	if err != nil {
		return issue, nil, 0, err
	}
	return issue, usage, balance, nil
}

// runBudgetBalance is the issue's run balance: the sum of its run entries in
// every window. A member window adds its credit to what the old windows left,
// or takes away what they overspent.
func runBudgetBalance(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (int64, error) {
	sum, err := q.SumIssueRunBudgetRuns(ctx, issueID)
	if err != nil {
		return 0, fmt.Errorf("run budget: balance: %w", err)
	}
	return sum, nil
}

// peekRunBudgetBalance is the balance openRunBudget would return, computed
// without writing: the issue's entries plus the cap difference a write would
// credit. An unopened window holds the cap minus the runs counted.
func peekRunBudgetBalance(ctx context.Context, q *db.Queries, issue db.Issue, usage *runBudgetUsage, windowID string, counted int) (int64, error) {
	opened, err := q.HasIssueRunBudgetWindow(ctx, db.HasIssueRunBudgetWindowParams{IssueID: issue.ID, WindowID: windowID})
	if err != nil {
		return 0, fmt.Errorf("run budget: window: %w", err)
	}
	sum, err := runBudgetBalance(ctx, q, issue.ID)
	if err != nil {
		return 0, err
	}
	if !opened {
		return sum + int64(usage.Max-counted), nil
	}
	held, err := q.SumIssueRunBudgetCap(ctx, db.SumIssueRunBudgetCapParams{IssueID: issue.ID, WindowID: windowID})
	if err != nil {
		return 0, fmt.Errorf("run budget: held cap: %w", err)
	}
	return sum + int64(usage.Max) - held, nil
}

// OpenRunBudgetWindow is openRunBudget for a caller outside the service that
// changes the cap: it locks the issue, brings the window to the cap in force
// and returns that cap (0: the issue has no budget). The caller raises from
// this cap, not from one it read before the lock.
func OpenRunBudgetWindow(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (int, error) {
	max, _, err := OpenRunBudgetWindowID(ctx, q, issueID)
	return max, err
}

// OpenRunBudgetWindowID is OpenRunBudgetWindow that also returns the id of the
// window it opened (the snapshot's window_id), read under the same lock.
func OpenRunBudgetWindowID(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (max int, windowID string, err error) {
	_, usage, _, err := openRunBudget(ctx, q, issueID, pgtype.UUID{})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && usage == nil) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return usage.Max, runBudgetWindowID(usage.Since), nil
}

// PreserveRunBudgetOnWorkflowSwitch keeps an issue's remaining run balance
// unchanged when switching onto a workflow whose run_budget_since is later than
// the workflow it left without raising the cap (CHE-11864). Without pre-sealing
// the new window, openRunBudget would treat the later window as brand new and
// double-credit the cap on the next run.
func PreserveRunBudgetOnWorkflowSwitch(ctx context.Context, q *db.Queries, issue db.Issue, beforeDef, nextDef *issueworkflow.Definition) error {
	if beforeDef == nil || beforeDef.RunBudgetSince.IsZero() || nextDef == nil || nextDef.RunBudgetSince.IsZero() {
		return nil
	}
	effectiveCap := func(def *issueworkflow.Definition) int {
		c := def.EffectiveMaxRuns()
		if issue.MaxRunsOverride.Valid && int(issue.MaxRunsOverride.Int32) > c {
			c = int(issue.MaxRunsOverride.Int32)
		}
		return c
	}
	beforeCap := effectiveCap(beforeDef)
	nextCap := effectiveCap(nextDef)
	if nextCap > beforeCap {
		return nil
	}
	beforeSince, err := RunBudgetStart(ctx, q, issue.ID, beforeDef)
	if err != nil {
		return fmt.Errorf("run budget: before window start: %w", err)
	}
	nextSince, err := RunBudgetStart(ctx, q, issue.ID, nextDef)
	if err != nil {
		return fmt.Errorf("run budget: next window start: %w", err)
	}
	if !nextSince.After(beforeSince) {
		return nil
	}
	beforeWindowID := runBudgetWindowID(beforeSince)
	openedBefore, err := q.HasIssueRunBudgetWindow(ctx, db.HasIssueRunBudgetWindowParams{IssueID: issue.ID, WindowID: beforeWindowID})
	if err != nil {
		return fmt.Errorf("run budget: check before window: %w", err)
	}
	runsInBefore, err := q.CountIssueRunsSinceExcept(ctx, db.CountIssueRunsSinceExceptParams{
		IssueID: issue.ID, Since: pgtype.Timestamptz{Time: beforeSince, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("run budget: count before runs: %w", err)
	}
	if !openedBefore && runsInBefore == 0 {
		return nil
	}
	// Materialize the leaving workflow's window before issue.workflow_id moves.
	if _, _, _, err := openRunBudget(ctx, q, issue.ID, pgtype.UUID{}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	nextWindowID := runBudgetWindowID(nextSince)
	openedNext, err := q.HasIssueRunBudgetWindow(ctx, db.HasIssueRunBudgetWindowParams{IssueID: issue.ID, WindowID: nextWindowID})
	if err != nil {
		return fmt.Errorf("run budget: check next window: %w", err)
	}
	if openedNext {
		return nil
	}
	// Cap reduction removes (beforeCap - nextCap) from available balance; equal
	// caps carry the remaining balance forward verbatim (runs_delta = 0).
	return recordRunBudgetEntry(ctx, q, issue, nextWindowID, runBudgetKindWindow, runBudgetKindWindow+":"+nextWindowID, nextCap-beforeCap, nextCap)
}

// OpenRunBudgetBalance is OpenRunBudgetWindowID that also returns the issue's
// run balance under the same lock (empty window: the issue has no budget).
func OpenRunBudgetBalance(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (balance int64, windowID string, err error) {
	_, usage, balance, err := openRunBudget(ctx, q, issueID, pgtype.UUID{})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && usage == nil) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return balance, runBudgetWindowID(usage.Since), nil
}

// LockRunBudgetWindow is OpenRunBudgetWindow that also returns the id of the
// window it opened (empty: the issue has no budget), so a caller can compare
// the window a person approved against the one in force under the lock.
func LockRunBudgetWindow(ctx context.Context, q *db.Queries, issueID pgtype.UUID) (string, error) {
	_, usage, _, err := openRunBudget(ctx, q, issueID, pgtype.UUID{})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && usage == nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return runBudgetWindowID(usage.Since), nil
}

// ForgiveRunBudgetDebt writes off a negative balance. The caller is a top-up
// that already brought the old window's ledger up to date under the issue lock.
func ForgiveRunBudgetDebt(ctx context.Context, q *db.Queries, issueID pgtype.UUID) error {
	issue, err := q.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	usage, err := loadRunBudgetUsage(ctx, q, issue)
	if err != nil || usage == nil {
		return err
	}
	balance, err := runBudgetBalance(ctx, q, issueID)
	if err != nil || balance >= 0 {
		return err
	}
	return recordRunBudgetEntry(ctx, q, issue, runBudgetWindowID(usage.Since), runBudgetKindForgive, runBudgetKindForgive+":"+util.UUIDToString(dbid.NewV7()), int(-balance), 0)
}

// RecordRunBudgetRaise credits the runs a person added to the issue's cap. The
// caller opened the window first (OpenRunBudgetWindow), so the raise is the
// only difference between the ledger's cap and the issue's.
// eventKey is the audit row's id, so a replay is a no-op.
func RecordRunBudgetRaise(ctx context.Context, q *db.Queries, issue db.Issue, eventKey pgtype.UUID, delta int) error {
	return recordRunBudgetRaise(ctx, q, issue, runBudgetKindRaise+":"+util.UUIDToString(eventKey), delta)
}

// RecordRunBudgetActionRaise is RecordRunBudgetRaise for an approved decision
// action; its entry is named by the action, so a replay is a no-op.
func RecordRunBudgetActionRaise(ctx context.Context, q *db.Queries, issue db.Issue, actionID pgtype.UUID, delta int) error {
	return recordRunBudgetRaise(ctx, q, issue, runBudgetKindRaise+":action:"+util.UUIDToString(actionID), delta)
}

func recordRunBudgetRaise(ctx context.Context, q *db.Queries, issue db.Issue, eventKey string, delta int) error {
	usage, err := loadRunBudgetUsage(ctx, q, issue)
	if err != nil || usage == nil {
		return err
	}
	if err := recordRunBudgetEntry(ctx, q, issue, runBudgetWindowID(usage.Since), runBudgetKindRaise, eventKey, delta, delta); err != nil || delta <= 0 {
		return err
	}
	// CHE-6193: a raise re-enables the wakeups the budget paused. The weekly
	// guard's pauses stay: a budget raise does not lift that guard.
	_, err = q.ResumeGuardPausedWakeups(ctx, db.ResumeGuardPausedWakeupsParams{IssueID: issue.ID, PausedReason: pgtype.Text{String: wakeupPausedRunBudget, Valid: true}})
	return err
}

// debitRun charges the run just inserted to the open window.
func debitRun(ctx context.Context, q *db.Queries, issueID, taskID pgtype.UUID) error {
	issue, usage, _, err := openRunBudget(ctx, q, issueID, taskID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && usage == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	windowID := runBudgetWindowID(usage.Since)
	return recordRunBudgetEntry(ctx, q, issue, windowID, runBudgetKindRun, runBudgetKindRun+":"+util.UUIDToString(taskID), -1, 0)
}

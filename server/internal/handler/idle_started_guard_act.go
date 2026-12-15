package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const (
	idleGuardAttempts = 3
	// idleGuardAlertCooldown spaces the attempts to queue the leader alert.
	idleGuardAlertCooldown = 10 * time.Minute

	idleGuardMoved    = "moved"
	idleGuardRefused  = "refused"
	idleGuardNotified = "notified"
	idleGuardResumed  = "resumed"
	idleGuardGaveUp   = "gave_up"

	idleGuardKindHumanWait      = "human_wait"
	idleGuardKindOpenRequest    = "open_request"
	idleGuardKindNoContinuation = "no_continuation"

	idleGuardNeedDecision = "need_decision"
)

// idleGuardReceipt is the issue_idle_guard episode record. It is the
// once-per-episode mark: the main scan skips an issue that carries one, and the
// episode pass removes it when the issue leaves the episode's status. MovedAt is
// empty while the move has not happened; From is where an unmoved episode sits.
type idleGuardReceipt struct {
	State string `json:"state"`
	Kind  string `json:"kind"`
	// Wait names the person-wait a human_wait move found. It is in the move's
	// comment and blocked_reason; the stored receipt has no column for it.
	Wait      string `json:"-"`
	From      string `json:"from"`
	To        string `json:"to"`
	IdleSince string `json:"idle_since"`
	MovedAt   string `json:"moved_at"`
	Attempts  int    `json:"attempts"`
	AlertID   string `json:"alert_id,omitempty"`
	CommentID string `json:"comment_id,omitempty"`
	Error     string `json:"error,omitempty"`
	// AlertAttempts, AlertAt and AlertError track the give-up alert: the leader
	// could not be routed, so the give-up waits out a cooldown and tries again.
	AlertAttempts int    `json:"alert_attempts,omitempty"`
	AlertAt       string `json:"alert_at,omitempty"`
	AlertError    string `json:"alert_error,omitempty"`
}

// reason is the kind, with the wait it found when a person is the wait.
func (receipt idleGuardReceipt) reason() string {
	if receipt.Wait == "" {
		return receipt.Kind
	}
	return receipt.Kind + ": " + receipt.Wait
}

func (receipt idleGuardReceipt) blockedReason() string {
	if receipt.Wait == "" {
		return "idle-no-continuation"
	}
	return "idle-human-wait: " + receipt.Wait
}

// issueMoveGuard runs inside a status write's transaction, after the issue row
// is locked and before the write. A non-nil error stops the write.
type issueMoveGuard func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error

type issueMoveGuardKey struct{}

// withIssueMoveGuard arms guard for the next status write on ctx; it runs once.
func withIssueMoveGuard(ctx context.Context, guard issueMoveGuard) context.Context {
	var used atomic.Bool
	once := issueMoveGuard(func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error {
		if !used.CompareAndSwap(false, true) {
			return nil
		}
		return guard(ctx, q, params)
	})
	return context.WithValue(ctx, issueMoveGuardKey{}, once)
}

func issueMoveGuardFrom(ctx context.Context) issueMoveGuard {
	guard, _ := ctx.Value(issueMoveGuardKey{}).(issueMoveGuard)
	return guard
}

// idleGuardBeforeMove runs between reading the issue and locking it for the
// move. Tests use it to land a competing write in that window.
var idleGuardBeforeMove = func() {}

// isStaleMove reports a move that lost to a concurrent writer or to new
// activity. It is not a refusal and leaves no receipt: the next pass decides
// again from the issue as it is then.
func isStaleMove(err error) bool {
	return errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errWorkflowChanged)
}

// actOnIdleFinding moves one idle issue. The move re-checks idleness under the
// issue lock, in the same transaction as the status write; a write that landed
// since the issue was read leaves it where it is. A refused move leaves a
// bounded, visible record instead of vanishing.
func (handler *Handler) actOnIdleFinding(ctx context.Context, settings idleGuardSettings, finding idleGuardFinding) error {
	issue, err := handler.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: finding.WorkspaceID, ID: finding.IssueID})
	if err != nil {
		return err
	}
	prior, _, err := readIdleGuardReceipt(ctx, handler.Queries, issue.WorkspaceID, issue.ID)
	if err != nil {
		return err
	}
	if yields, err := idleGuardYieldsToRecovery(ctx, handler.Queries, issue); err != nil || yields {
		return err
	}
	idleGuardBeforeMove()
	receipt := idleGuardReceipt{State: idleGuardMoved, From: issue.Status, IdleSince: finding.IdleSince.UTC().Format(time.RFC3339Nano)}
	if prior.State == idleGuardRefused {
		receipt.Attempts, receipt.AlertAttempts, receipt.AlertAt, receipt.AlertError = prior.Attempts, prior.AlertAttempts, prior.AlertAt, prior.AlertError
	}
	var unavailable error
	if receipt.To, receipt.Kind, receipt.Wait, unavailable = handler.idleGuardTarget(ctx, issue); unavailable != nil {
		switch {
		case errors.Is(unavailable, errIdleGuardOpenRequest):
			if prior.State == idleGuardRefused {
				return handler.endIdleGuardEpisode(ctx, issue.WorkspaceID, issue.ID)
			}
			return nil
		case errors.Is(unavailable, errIdleGuardNoTarget):
			return handler.refuseIdleMove(ctx, settings, issue, receipt, unavailable)
		}
		return unavailable
	}
	var comment db.Comment
	guard := func(ctx context.Context, q *db.Queries, params *db.UpdateIssueParams) error {
		locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return err
		}
		// The move was built from the row read above. Any write since then
		// (a field edit, a comment, a task) makes its dates, parent, stage and
		// assignee stale; the revision the write expects stays the one it was
		// built from.
		if locked.Revision != params.ExpectedRevision.Int64 {
			return fmt.Errorf("idle guard: issue changed since it was read: %w", pgx.ErrNoRows)
		}
		// Recovery may have been switched on since the pre-lock check.
		if yields, err := idleGuardYieldsToRecovery(ctx, q, locked); err != nil {
			return err
		} else if yields {
			return fmt.Errorf("idle guard: step recovery owns this occurrence: %w", pgx.ErrNoRows)
		}
		still, err := q.ListIdleStartedGuardIssues(ctx, db.ListIdleStartedGuardIssuesParams{
			WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Statuses: settings.statuses(), AfterSeconds: settings.threshold().Seconds(),
			Episode: pgtype.Bool{Bool: true, Valid: true},
		})
		if err != nil {
			return err
		}
		if len(still) == 0 {
			return fmt.Errorf("idle guard: issue is no longer idle: %w", pgx.ErrNoRows)
		}
		receipt.MovedAt = time.Now().UTC().Format(time.RFC3339)
		// The explanation commits with the move, so it survives a notice that
		// cannot be admitted.
		created, err := q.CreateComment(ctx, db.CreateCommentParams{
			ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true},
			Content: fmt.Sprintf("Idle started-issue guard: no run, wakeup or sub-issue was left to continue this issue and it had been idle since %s. Open sub-issues with no active run, wakeup, pending PR check or open decision under 72 hours old do not count as a continuation. Moved from %s to %s (%s).",
				idleGuardWhen(receipt.IdleSince), receipt.From, receipt.To, receipt.reason()),
			Type: "system",
		})
		if err != nil {
			return err
		}
		comment = created.Comment()
		receipt.CommentID = uuidToString(comment.ID)
		if err := writeIdleGuardReceipt(ctx, q, issue, receipt); err != nil {
			return err
		}
		if receipt.To == issuestatus.Blocked {
			// ErrNoRows: the same reason is already set from an earlier episode.
			if _, err := setIssueMetadataValue(ctx, q, issue.WorkspaceID, issue.ID, "blocked_reason", receipt.blockedReason()); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		// The comment and the metadata write bumped the revision the status
		// write expects.
		current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
		if err != nil {
			return err
		}
		params.ExpectedRevision = pgtype.Int8{Int64: current.Revision, Valid: true}
		return nil
	}
	extra := map[string]any{"kind": receipt.Kind, "idle_since": idleGuardWhen(receipt.IdleSince)}
	moved, _, err := handler.tryMoveIssueOnEdge(withIssueMoveGuard(ctx, guard), issue, receipt.To, "idle_started_guard", extra, false)
	switch {
	case err != nil && isStaleMove(err):
		return nil
	case err != nil:
		return handler.refuseIdleMove(ctx, settings, issue, receipt, err)
	case !moved:
		return nil
	}
	slog.Info("idle_started_guard moved", "issue_id", uuidToString(issue.ID), "from", receipt.From, "to", receipt.To, "kind", receipt.Kind)
	handler.publishIdleGuardComment(ctx, issue.WorkspaceID, issue.ID, comment)
	return handler.noticeIdleGuardLeader(ctx, settings, issue.WorkspaceID, issue.ID)
}

var errIdleGuardNoTarget = errors.New("idle guard: the issue's workflow lists neither need_decision nor blocked")

// errIdleGuardOpenRequest marks an open decision request on a workflow without
// need_decision. The wait is legitimate: no move, no receipt, no comment.
var errIdleGuardOpenRequest = errors.New("idle guard: an open decision request is the legitimate wait")

// idleGuardTarget picks where an idle issue goes. Only an open decision request
// earns need_decision: a person asked, so the issue waits on that answer. Every
// other idle issue is blocked; when a person is the wait (a member-filtered
// wakeup, a mention of a member in the newest comment or a person-handled
// workflow step) the kind is human_wait and wait names it.
// An open decision request on a workflow without need_decision stays where it is.
func (handler *Handler) idleGuardTarget(ctx context.Context, issue db.Issue) (to, kind, wait string, err error) {
	kind = idleGuardKindNoContinuation
	requests, err := handler.Queries.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
	if err != nil {
		return "", "", "", err
	}
	for _, request := range requests {
		if request.Status == "open" {
			kind = idleGuardKindOpenRequest
		}
	}
	if kind == idleGuardKindNoContinuation {
		if wait, err = handler.idleGuardHumanWait(ctx, issue); err != nil {
			return "", "", "", err
		}
		if wait != "" {
			kind = idleGuardKindHumanWait
		}
	}
	for _, candidate := range []string{idleGuardNeedDecision, issuestatus.Blocked} {
		if candidate == idleGuardNeedDecision && kind != idleGuardKindOpenRequest {
			continue
		}
		available, err := handler.idleGuardStatusAvailable(ctx, issue, candidate)
		if err != nil {
			return "", "", "", err
		}
		if available {
			return candidate, kind, wait, nil
		}
		if kind == idleGuardKindOpenRequest {
			return "", "", "", errIdleGuardOpenRequest
		}
	}
	return "", "", "", errIdleGuardNoTarget
}

// idleGuardHumanWait names the wait on a person, or returns "" when there is none.
func (handler *Handler) idleGuardHumanWait(ctx context.Context, issue db.Issue) (string, error) {
	return idleGuardHumanWaitQ(ctx, handler.Queries, issue)
}

func idleGuardHumanWaitQ(ctx context.Context, q *db.Queries, issue db.Issue) (string, error) {
	wait, err := q.IdleStartedGuardHumanWait(ctx, issue.ID)
	if err != nil || wait != "" {
		return wait, err
	}
	def, _, err := issueworkflow.ForIssue(ctx, q, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil {
		return "", err
	}
	step, ok := def.Step(issue.Status)
	if !ok {
		return "", nil
	}
	switch step.Handler.Type {
	case issueworkflow.HandlerMember, issueworkflow.HandlerProjectLead, issueworkflow.HandlerCreator, issueworkflow.HandlerHumanByRole, issueworkflow.HandlerHumanInCharge:
		return "workflow step " + issue.Status + " handled by a person", nil
	}
	return "", nil
}

// idleGuardYieldsToRecovery reports whether the legacy guard must leave issue
// to step recovery (CHE-11670). It does when the workspace has step_watchdog
// on at this moment, the issue is an agent in_progress or agent_review
// occurrence inside the recovery's handler scope, and it is not a genuine wait
// on a person: an open decision request or a member wait keeps the legacy
// visible outcome (CHE-11662), because recovery never treats a wait as
// dispatch permission. Exactly one branch owns each occurrence. The caller
// reads the mode through q so a locked caller sees the current setting.
func idleGuardYieldsToRecovery(ctx context.Context, q *db.Queries, issue db.Issue) (bool, error) {
	if issue.Status != "in_progress" && issue.Status != "agent_review" {
		return false, nil
	}
	ws, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return false, err
	}
	if !stepWatchdogPolicyFromSettings(ws.Settings).CanMutate() {
		return false, nil
	}
	inScope, err := stepWatchdogAgentStepScope(ctx, q, issue)
	if err != nil || !inScope {
		return false, err
	}
	requests, err := q.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
	if err != nil {
		return false, err
	}
	for _, request := range requests {
		if request.Status == "open" {
			return false, nil
		}
	}
	wait, err := idleGuardHumanWaitQ(ctx, q, issue)
	if err != nil {
		return false, err
	}
	return wait == "", nil
}

// idleGuardStatusAvailable reports whether the issue can sit in status: its
// workflow lists it, or, with no workflow, the workspace catalog knows it.
func (handler *Handler) idleGuardStatusAvailable(ctx context.Context, issue db.Issue, status string) (bool, error) {
	return statusAvailableToIssue(ctx, handler.Queries, issue, status)
}

func statusAvailableToIssue(ctx context.Context, queries *db.Queries, issue db.Issue, status string) (bool, error) {
	def, _, err := issueworkflow.ForIssue(ctx, queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		return false, err
	}
	if def != nil {
		return def.Has(status), nil
	}
	if _, err := issuestatus.CategoryWithError(ctx, queries, issue.WorkspaceID, status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// refuseIdleMove records a move that did not happen, counts the attempt and,
// on the last one, gives up with a comment and a leader alert.
func (handler *Handler) refuseIdleMove(ctx context.Context, settings idleGuardSettings, issue db.Issue, receipt idleGuardReceipt, cause error) error {
	if receipt.To == "" {
		receipt.To = issuestatus.Blocked
	}
	receipt.State, receipt.MovedAt, receipt.Error = idleGuardRefused, "", truncateIdleGuardError(cause)
	receipt.Attempts = min(receipt.Attempts+1, idleGuardAttempts)
	slog.Warn("idle_started_guard move refused", "issue_id", uuidToString(issue.ID), "attempt", receipt.Attempts, "err", cause)
	if receipt.Attempts < idleGuardAttempts {
		return writeIdleGuardReceipt(ctx, handler.Queries, issue, receipt)
	}
	return handler.giveUpIdleMove(ctx, settings, issue, receipt)
}

// giveUpIdleMove ends a refused episode. Under the issue lock it first checks
// that the issue is still idle and still waits on nobody; anything that shows
// life ends the episode with no note and no alert. It then queues the leader
// alert. gave_up commits only with a delivered alert and its note, so a gave_up
// receipt means the leader was told. A failed alert leaves the receipt refused
// with the admission error, spaced by a cooldown; when the attempts run out the
// note still commits, says the alert failed, and the receipt records that.
func (handler *Handler) giveUpIdleMove(ctx context.Context, settings idleGuardSettings, issue db.Issue, receipt idleGuardReceipt) error {
	tx, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := handler.Queries.WithTx(tx)
	if _, err := q.LockWorkspaceForChatSessionCreate(ctx, issue.WorkspaceID); err != nil {
		return err
	}
	if _, err := q.LockDecisionIssueNowait(ctx, db.LockDecisionIssueNowaitParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID}); err != nil {
		return err
	}
	current, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID})
	if err != nil {
		return err
	}
	waiting, err := handler.idleGuardGiveUpOver(ctx, q, settings, current, receipt)
	if err != nil {
		return err
	}
	if waiting {
		if err := deleteIdleGuardReceipt(ctx, q, issue.WorkspaceID, issue.ID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	note := fmt.Sprintf("Idle started-issue guard: gave up after %d attempts to move this issue from %s to %s (idle since %s). Last error: %s",
		receipt.Attempts, receipt.From, receipt.To, idleGuardWhen(receipt.IdleSince), receipt.Error)
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	alert, admitErr := handler.admitIdleGuardLeaderTask(ctx, handler.Queries.WithTx(savepoint), current, note)
	if admitErr != nil {
		err = savepoint.Rollback(ctx)
	} else {
		err = savepoint.Commit(ctx)
	}
	if err != nil {
		return err
	}
	if admitErr != nil {
		slog.Warn("idle_started_guard could not alert the leader after giving up", "issue_id", uuidToString(issue.ID), "err", admitErr)
		receipt.AlertAttempts++
		receipt.AlertAt, receipt.AlertError = time.Now().UTC().Format(time.RFC3339Nano), truncateIdleGuardError(admitErr)
		if receipt.AlertAttempts < idleGuardAttempts {
			if err := writeIdleGuardReceipt(ctx, q, issue, receipt); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
		note += " The leader alert could not be queued after " + fmt.Sprint(receipt.AlertAttempts) + " attempts: " + receipt.AlertError
	}
	receipt.State = idleGuardGaveUp
	created, err := q.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Content: note, Type: "system",
	})
	if err != nil {
		return err
	}
	receipt.CommentID = uuidToString(created.ID)
	if alert.ID.Valid {
		receipt.AlertID = uuidToString(alert.ID)
	}
	if err := writeIdleGuardReceipt(ctx, q, issue, receipt); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	handler.publishIdleGuardComment(ctx, issue.WorkspaceID, issue.ID, created.Comment())
	if alert.ID.Valid {
		handler.TaskService.PublishTaskEnqueued(ctx, alert)
	}
	return nil
}

// idleGuardGiveUpOver reports that the issue no longer needs a give-up: it left
// the status, new activity, a run, a continuation or an open decision request
// showed up since the retry scan. It runs under the give-up locks.
func (handler *Handler) idleGuardGiveUpOver(ctx context.Context, q *db.Queries, settings idleGuardSettings, current db.Issue, receipt idleGuardReceipt) (bool, error) {
	if current.Status != receipt.From {
		return true, nil
	}
	idle, err := q.ListIdleStartedGuardIssues(ctx, db.ListIdleStartedGuardIssuesParams{
		WorkspaceID: current.WorkspaceID, IssueID: current.ID, Statuses: []string{receipt.From}, AfterSeconds: settings.threshold().Seconds(),
		Episode: pgtype.Bool{Bool: true, Valid: true},
	})
	if err != nil || len(idle) == 0 {
		return true, err
	}
	requests, err := q.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: current.WorkspaceID, IssueID: current.ID})
	if err != nil {
		return false, err
	}
	for _, request := range requests {
		if request.Status == "open" {
			return true, nil
		}
	}
	return false, nil
}

// idleGuardWhen shows a receipt's exact idle time to the second.
func idleGuardWhen(exact string) string {
	at, err := time.Parse(time.RFC3339Nano, exact)
	if err != nil {
		return exact
	}
	return at.UTC().Format(time.RFC3339)
}

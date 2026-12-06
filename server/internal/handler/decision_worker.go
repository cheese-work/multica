package handler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	decisionWorkerTick  = 5 * time.Second
	decisionLeaseRenew  = 10 * time.Second
	decisionBatchSize   = 100
	decisionMaxAttempts = 2
)

// Runtime teardown cancels tasks, unbinds user agents, then detaches task history.
// Decision consequences do not join those baseline transactions. A delivery merge
// can change trigger_comment_id, whose FK locks the trigger comment FOR KEY SHARE.
type DecisionWorker struct {
	handler *Handler
	holder  string
	token   pgtype.UUID
	notify  chan struct{}
	done    chan struct{}
	pass    sync.Mutex
	// leaseWake tells RunLeaseExpiry that a lease with a possibly earlier deadline exists.
	leaseWake chan struct{}
}

func NewDecisionWorker(handler *Handler) *DecisionWorker {
	token := dbid.NewV7()
	return &DecisionWorker{
		handler: handler, holder: uuidToString(token), token: token,
		notify: make(chan struct{}, 1), done: make(chan struct{}), leaseWake: make(chan struct{}, 1),
	}
}

func (worker *DecisionWorker) Notify() {
	if worker == nil {
		return
	}
	select {
	case worker.notify <- struct{}{}:
	default:
	}
}

func (worker *DecisionWorker) Run(ctx context.Context) {
	if worker == nil {
		return
	}
	defer close(worker.done)
	go worker.RunLeaseExpiry(ctx)
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := worker.handler.Queries.ReleaseDecisionWorkerLease(releaseCtx, db.ReleaseDecisionWorkerLeaseParams{Holder: worker.holder, Token: worker.token}); err != nil {
			slog.Warn("decision worker lease release failed", "error", err)
		}
	}()
	ticker := time.NewTicker(decisionWorkerTick)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if _, err := worker.ProcessPass(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("decision worker pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-worker.notify:
		case <-ticker.C:
		}
	}
}

func (worker *DecisionWorker) WaitWithTimeout(timeout time.Duration) bool {
	if worker == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-worker.done:
		return true
	case <-timer.C:
		return false
	}
}

// WakeLeaseExpiry makes RunLeaseExpiry re-read the next deadline after a lease is minted.
func (worker *DecisionWorker) WakeLeaseExpiry() {
	if worker == nil {
		return
	}
	select {
	case worker.leaseWake <- struct{}{}:
	default:
	}
}

// leaseExpiryRecheck bounds each sleep, so a decision whose expires_at moved is noticed.
const leaseExpiryRecheck = 5 * time.Second

// leaseExpiryWait turns the seconds to the next deadline (-1: none) into a sleep. With no
// deadline it rests the whole recheck interval; a due one retries after 10 ms.
func leaseExpiryWait(seconds float64) time.Duration {
	if seconds < 0 {
		return leaseExpiryRecheck
	}
	return min(leaseExpiryRecheck, time.Duration(seconds*float64(time.Second))+10*time.Millisecond)
}

// RunLeaseExpiry revokes the leases of a decision at its expires_at, even an answered one
// (CHE-4742). It sleeps until the earliest live deadline instead of waiting for a worker
// tick; revoking is idempotent, so any server instance may run it.
func (worker *DecisionWorker) RunLeaseExpiry(ctx context.Context) {
	if worker == nil {
		return
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-worker.leaseWake:
		case <-timer.C:
		}
		wait := leaseExpiryRecheck
		if err := worker.handler.revokeLeasesOfExpiredDecisions(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("decision lease expiry failed", "error", err)
		} else if seconds, err := worker.handler.Queries.NextDecisionBrowserLeaseDeadline(ctx); err == nil {
			wait = leaseExpiryWait(seconds)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
	}
}

func (worker *DecisionWorker) ProcessPass(ctx context.Context) (bool, error) {
	if !worker.pass.TryLock() {
		return false, nil
	}
	defer worker.pass.Unlock()
	_, err := worker.handler.Queries.AcquireDecisionWorkerLease(ctx, db.AcquireDecisionWorkerLeaseParams{Holder: worker.holder, Token: worker.token})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	passCtx, cancel := context.WithCancel(ctx)
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		ticker := time.NewTicker(decisionLeaseRenew)
		defer ticker.Stop()
		for {
			select {
			case <-passCtx.Done():
				return
			case <-ticker.C:
				renewCtx, stopRenew := context.WithTimeout(passCtx, decisionWorkerTick)
				rows, err := worker.handler.Queries.RenewDecisionWorkerLease(renewCtx, db.RenewDecisionWorkerLeaseParams{Holder: worker.holder, Token: worker.token})
				stopRenew()
				if err != nil || rows != 1 {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-renewed }()
	return true, worker.processConsequences(passCtx)
}

func decisionAttempt(ctx context.Context, operation func() error) error {
	var err error
	for attempt := 0; attempt < decisionMaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = operation()
		if !decisiontx.IsRetryable(err) {
			return err
		}
	}
	return err
}

func (worker *DecisionWorker) processConsequences(ctx context.Context) error {
	handler := worker.handler
	scopes, err := handler.Queries.ListDecisionOrphanScopes(ctx, decisionBatchSize)
	if err != nil {
		return err
	}
	var failures error
	for _, scope := range scopes {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.cleanupDecisionOrphans(ctx, scope.WorkspaceID, scope.IssueID)
		}))
	}
	for _, stage := range []struct {
		list  func(context.Context, int32) ([]db.DecisionRequest, error)
		apply func(context.Context, pgtype.UUID, pgtype.UUID) (decisiontx.Withdrawal, error)
	}{
		{handler.Queries.ListDecisionLifecycleCancellations, handler.CancelDecisionLifecycle},
		{handler.Queries.ListDecisionSourceChecks, handler.CheckDecisionSource},
		{handler.Queries.ListDecisionFinalizations, handler.FinalizeDecisionAnswer},
	} {
		requests, err := stage.list(ctx, decisionBatchSize)
		if err != nil {
			return errors.Join(failures, err)
		}
		for _, request := range requests {
			failures = errors.Join(failures, decisionAttempt(ctx, func() error {
				result, err := stage.apply(ctx, request.WorkspaceID, request.ID)
				if err == nil && len(result.Comments) > 0 {
					worker.handler.publishWithdrawal(result)
				}
				return err
			}))
		}
	}
	intents, err := handler.Queries.ListDecisionSealIntents(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, intent := range intents {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			_, err := handler.SealDecisionIntent(ctx, intent.WorkspaceID, intent.ID)
			return err
		}))
	}
	notices, err := handler.Queries.ListDecisionVetoNotices(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, answer := range notices {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.deliverDecisionVetoNotice(ctx, answer.WorkspaceID, answer.ID)
		}))
	}
	requests, err := handler.Queries.ListDecisionPingRetries(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, request := range requests {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			item, err := decisiontx.NotifyPing(ctx, handler.TxStarter, handler.Queries, request.WorkspaceID, request.ID)
			if err == nil && item != nil {
				handler.publish(protocol.EventInboxNew, uuidToString(request.WorkspaceID), "agent", uuidToString(request.AskingAgentID), map[string]any{"item": inboxToResponse(*item)})
			}
			return err
		}))
	}
	// CHE-2689: the pinged ask of a coalesced group was answered or cancelled.
	repings, err := handler.Queries.ListDecisionPingRepings(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, request := range repings {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			item, err := decisiontx.RepingCoalesced(ctx, handler.TxStarter, handler.Queries, request.WorkspaceID, request.ID)
			if err == nil && item != nil {
				handler.publish(protocol.EventInboxNew, uuidToString(request.WorkspaceID), "agent", uuidToString(request.AskingAgentID), map[string]any{"item": inboxToResponse(*item)})
			}
			return err
		}))
	}
	orphans, err := handler.Queries.ListDecisionActionsAwaitingPostCommit(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, action := range orphans {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.completeDecisionActionPostCommit(ctx, action)
		}))
	}
	wakes, err := listDecisionWakeCandidates(ctx, handler.TxStarter, handler.Queries, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, request := range wakes {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.DeliverDecisionWake(ctx, request.WorkspaceID, request.ID)
		}))
	}
	failures = errors.Join(failures, handler.deliverDecisionWakeReceipts(ctx))
	retractions, err := handler.Queries.ListDecisionRetractionCandidates(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, answer := range retractions {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.deliverDecisionItem(ctx, answer.WorkspaceID, answer.ID, "retraction")
		}))
	}
	reasks, err := handler.Queries.ListDecisionReaskCandidates(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, request := range reasks {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.deliverDecisionItem(ctx, request.WorkspaceID, request.ID, "reask")
		}))
	}
	waits, err := handler.Queries.ListDecisionEpisodeCandidates(ctx, db.ListDecisionEpisodeCandidatesParams{
		BatchSize: decisionBatchSize, Rotation: time.Now().Unix() / int64(decisionWorkerTick/time.Second),
	})
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, wait := range waits {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.deliverDecisionItem(ctx, wait.WorkspaceID, wait.ID, "episode")
		}))
	}
	reminders, err := handler.Queries.ListDecisionReminderCandidates(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, wait := range reminders {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.deliverDecisionReminder(ctx, wait.WorkspaceID, wait.ID)
		}))
	}
	recipients, err := handler.Queries.ListDecisionExpiryDigestRecipients(ctx, decisionBatchSize)
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, recipient := range recipients {
		failures = errors.Join(failures, decisionAttempt(ctx, func() error {
			return handler.deliverDecisionExpiryDigest(ctx, recipient.WorkspaceID, recipient.HumanUserID)
		}))
	}
	failures = errors.Join(failures, handler.revokeLeasesOfExpiredDecisions(ctx))
	failures = errors.Join(failures, handler.deliverAgentDecisionNotices(ctx), handler.reconcileAskGuard(ctx), handler.deliverAskRecoveries(ctx), handler.repairAsks(ctx))
	return errors.Join(failures, handler.checkDecisionWaits(ctx))
}

func listDecisionWakeCandidates(ctx context.Context, starter txStarter, queries *db.Queries, batchSize int32) ([]db.DecisionRequest, error) {
	tx, err := starter.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL jit = off`); err != nil {
		return nil, err
	}
	wakes, err := queries.WithTx(tx).ListDecisionWakeCandidates(ctx, batchSize)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return wakes, nil
}

func (handler *Handler) publishWithdrawal(result decisiontx.Withdrawal) {
	workspaceID, agentID := uuidToString(result.Request.WorkspaceID), uuidToString(result.Request.AskingAgentID)
	for _, comment := range result.Comments {
		handler.publish(protocol.EventCommentCreated, workspaceID, "agent", agentID, map[string]any{"comment": commentToResponse(comment, nil, nil)})
	}
	handler.TaskService.PublishThreadUnresolvedOnReply(result.ClearedComments, workspaceID, "agent", agentID)
	handler.revokeLeasesOfWithdrawal(workspaceID, result)
	if result.Answer.DisclaimedAt.Valid {
		handler.publishDecisionAnswerUpdated(workspaceID, "agent", agentID, result.Answer.ID, result.Request.IssueID, decisionStateDisclaimed)
	}
	for _, item := range result.Covered {
		handler.publishWithdrawalEvents(workspaceID, "agent", agentID, item, nil)
	}
}

func (handler *Handler) cleanupDecisionOrphans(ctx context.Context, workspaceID, issueID pgtype.UUID) error {
	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)
	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, workspaceID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	intents, err := queries.LockDecisionOrphanIntents(ctx, db.LockDecisionOrphanIntentsParams{WorkspaceID: workspaceID, IssueID: issueID})
	if err != nil {
		return err
	}
	for _, intentID := range intents {
		if err := queries.DeleteDecisionOrphanIntent(ctx, db.DeleteDecisionOrphanIntentParams{WorkspaceID: workspaceID, ID: intentID}); err != nil {
			return err
		}
	}
	requests, err := queries.LockDecisionOrphanRequests(ctx, db.LockDecisionOrphanRequestsParams{WorkspaceID: workspaceID, IssueID: issueID})
	if err != nil {
		return err
	}
	var withdrawn []decisiontx.Withdrawal
	for _, request := range requests {
		requestID := request.ID
		// An orphaned batch request takes its answer with it: the cards it closed
		// reopen with their answers disclaimed, as for any withdrawn batch answer.
		result := decisiontx.Withdrawal{Request: request}
		if err := withdrawCoveredAnswers(ctx, queries, request, &result, pgtype.UUID{}); err != nil {
			return err
		}
		if len(result.Covered) > 0 {
			withdrawn = append(withdrawn, result)
		}
		if err := queries.DeleteDecisionOrphanRequestAction(ctx, requestID); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanBoundWrite(ctx, db.DeleteDecisionOrphanBoundWriteParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanWakeReceipts(ctx, db.DeleteDecisionOrphanWakeReceiptsParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanWakeEvents(ctx, db.DeleteDecisionOrphanWakeEventsParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanAgentUndo(ctx, db.DeleteDecisionOrphanAgentUndoParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanAgentNotice(ctx, db.DeleteDecisionOrphanAgentNoticeParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanAgentReliance(ctx, db.DeleteDecisionOrphanAgentRelianceParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanAgentSettlement(ctx, db.DeleteDecisionOrphanAgentSettlementParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanAgentScope(ctx, db.DeleteDecisionOrphanAgentScopeParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
		if err := queries.DeleteDecisionOrphanRequest(ctx, db.DeleteDecisionOrphanRequestParams{WorkspaceID: workspaceID, ID: requestID}); err != nil {
			return err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return err
	}
	for _, result := range withdrawn {
		handler.publishWithdrawal(result)
	}
	return nil
}

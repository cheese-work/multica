package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type RecoveryMode string

const (
	RecoveryModeFreshReplay   RecoveryMode = "fresh_replay"
	RecoveryModeNativeResume  RecoveryMode = "native_resume"
	RecoveryModeNativeRelease RecoveryMode = "native_release"
)

type RecoveryState string

const (
	RecoveryStateCompleted  RecoveryState = "completed"
	RecoveryStateFailed     RecoveryState = "failed"
	RecoveryStateReconciled RecoveryState = "reconciled"
	RecoveryStateReleased   RecoveryState = "released"
)

type RecoveryClaimOutcome string

const (
	RecoveryAdmitted            RecoveryClaimOutcome = "admitted"
	RecoveryDuplicate           RecoveryClaimOutcome = "duplicate"
	RecoveryIssueAllowanceSpent RecoveryClaimOutcome = "issue_allowance_spent"
	RecoveryNativeCeiling       RecoveryClaimOutcome = "native_ceiling"
	RecoveryWaitCap             RecoveryClaimOutcome = "wait_cap"
	RecoveryWaitSpacing         RecoveryClaimOutcome = "wait_spacing"
)

type RecoveryClaim struct {
	ID pgtype.UUID
}

type RecoveryClaimParams struct {
	WorkspaceID, IssueID, FailedTaskID pgtype.UUID
	Mode                               RecoveryMode
	NativeCeiling, PacedCap            int
	Spacing                            time.Duration
	Now                                time.Time
}

type RecoveryClaimStore struct {
	pool *pgxpool.Pool
	// gate bounds the writers that hold a pooled connection across a dispatch
	// (the watchdog rerun's fence transaction) to a quarter of the pool. Each
	// holder needs up to three connections, so the rest of the pool stays free
	// for other work and the holders cannot starve one another.
	gate chan struct{}
}

func NewRecoveryClaimStore(pool *pgxpool.Pool) *RecoveryClaimStore {
	n := 1
	if pool != nil {
		n = max(1, int(pool.Config().MaxConns)/4)
	}
	return &RecoveryClaimStore{pool: pool, gate: make(chan struct{}, n)}
}

// Enter admits one connection-holding writer, waiting while the gate is full.
// Call it before taking any pooled connection; the returned func leaves the gate.
func (s *RecoveryClaimStore) Enter(ctx context.Context) (func(), error) {
	select {
	case s.gate <- struct{}{}:
		return func() { <-s.gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Claim admits at most one recovery per failed run. Admission is serialized
// per workspace so the paced cap and spacing hold across concurrent callers.
// Native resume retries are recorded and bounded by the native ceiling but are
// exempt from the paced cap and spacing.
func (s *RecoveryClaimStore) Claim(ctx context.Context, p RecoveryClaimParams) (RecoveryClaim, RecoveryClaimOutcome, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return RecoveryClaim{}, "", fmt.Errorf("begin recovery claim: %w", err)
	}
	defer tx.Rollback(ctx)
	claim, outcome, err := s.ClaimIn(ctx, tx, p)
	if err != nil || outcome != RecoveryAdmitted {
		return claim, outcome, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RecoveryClaim{}, "", fmt.Errorf("commit recovery claim: %w", err)
	}
	return claim, outcome, nil
}

// ClaimIn is Claim on the caller's transaction, so a writer that already holds
// a connection admits without taking a second one. The workspace lock and the
// claim row then live until that transaction ends.
func (s *RecoveryClaimStore) ClaimIn(ctx context.Context, tx pgx.Tx, p RecoveryClaimParams) (RecoveryClaim, RecoveryClaimOutcome, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('recovery_claim:' || $1::text, 0))`, p.WorkspaceID); err != nil {
		return RecoveryClaim{}, "", fmt.Errorf("lock recovery claims: %w", err)
	}
	var existing RecoveryClaim
	err := tx.QueryRow(ctx, `SELECT id FROM recovery_claim WHERE failed_task_id = $1`, p.FailedTaskID).Scan(&existing.ID)
	if err == nil {
		return existing, RecoveryDuplicate, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return RecoveryClaim{}, "", fmt.Errorf("read existing recovery claim: %w", err)
	}

	root, err := lineageRoot(ctx, tx, p.FailedTaskID)
	if err != nil {
		return RecoveryClaim{}, "", err
	}
	if outcome, err := s.refusal(ctx, tx, p, root); err != nil || outcome != "" {
		return RecoveryClaim{}, outcome, err
	}
	var claim RecoveryClaim
	if err := tx.QueryRow(ctx, `
		INSERT INTO recovery_claim (workspace_id, issue_id, failed_task_id, lineage_root_task_id, mode, claimed_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		p.WorkspaceID, p.IssueID, p.FailedTaskID, root, string(p.Mode), p.Now).Scan(&claim.ID); err != nil {
		return RecoveryClaim{}, "", fmt.Errorf("insert recovery claim: %w", err)
	}
	return claim, RecoveryAdmitted, nil
}

// lineageRoot returns the top of the failed run's ancestry, or the run itself
// when it has no recorded task row. A native retry points at its parent via
// parent_task_id and a fresh replay at its source via rerun_of_task_id; both
// are retries of one lineage. The depth bound stops a corrupt cycle from
// recursing forever.
func lineageRoot(ctx context.Context, tx pgx.Tx, failedTaskID pgtype.UUID) (pgtype.UUID, error) {
	var root pgtype.UUID
	err := tx.QueryRow(ctx, `
		WITH RECURSIVE chain(id, parent_task_id, depth) AS (
			SELECT id, COALESCE(parent_task_id, rerun_of_task_id), 0 FROM agent_task_queue WHERE id = $1
			UNION ALL
			SELECT q.id, COALESCE(q.parent_task_id, q.rerun_of_task_id), chain.depth + 1
			FROM agent_task_queue q JOIN chain ON q.id = chain.parent_task_id
			WHERE chain.depth < 1000
		)
		SELECT id FROM chain ORDER BY depth DESC LIMIT 1`, failedTaskID).Scan(&root)
	if errors.Is(err, pgx.ErrNoRows) {
		return failedTaskID, nil
	}
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("resolve recovery lineage: %w", err)
	}
	return root, nil
}

func (s *RecoveryClaimStore) refusal(ctx context.Context, tx pgx.Tx, p RecoveryClaimParams, root pgtype.UUID) (RecoveryClaimOutcome, error) {
	// Every automatic retry of the lineage, native or replay, spends one budget:
	// the original attempt is attempt one, so retries stop at ceiling-1, and an
	// exhausted lineage never earns another retry from any writer.
	var retries int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM recovery_claim WHERE workspace_id = $1 AND issue_id IS NOT DISTINCT FROM $2 AND lineage_root_task_id = $3 AND state <> 'released'`,
		p.WorkspaceID, p.IssueID, root).Scan(&retries); err != nil {
		return "", fmt.Errorf("count recovery attempts: %w", err)
	}
	if retries >= p.NativeCeiling-1 {
		return RecoveryNativeCeiling, nil
	}
	if p.Mode == RecoveryModeNativeResume {
		return "", nil
	}
	if p.Mode == RecoveryModeFreshReplay {
		// One automatic replay per issue; a run with no issue gets one per
		// lineage, since the failed run is the only thing to key it by.
		var spent bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recovery_claim WHERE workspace_id = $1 AND mode = 'fresh_replay' AND state <> 'released'
				AND CASE WHEN $2::uuid IS NULL THEN lineage_root_task_id = $3 ELSE issue_id = $2 END)`,
			p.WorkspaceID, p.IssueID, root).Scan(&spent); err != nil {
			return "", fmt.Errorf("read fresh replay allowance: %w", err)
		}
		if spent {
			return RecoveryIssueAllowanceSpent, nil
		}
	}
	var inFlight int
	var lastClaimedAt pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE state IN ('claimed', 'submitted', 'ambiguous')), max(claimed_at)
		FROM recovery_claim
		WHERE workspace_id = $1 AND mode <> 'native_resume' AND state <> 'released'`,
		p.WorkspaceID).Scan(&inFlight, &lastClaimedAt); err != nil {
		return "", fmt.Errorf("read paced recovery load: %w", err)
	}
	if inFlight >= p.PacedCap {
		return RecoveryWaitCap, nil
	}
	if lastClaimedAt.Valid && p.Now.Sub(lastClaimedAt.Time) < p.Spacing {
		return RecoveryWaitSpacing, nil
	}
	return "", nil
}

// MarkSubmitted records the successor task of a claim whose submission is known.
func (s *RecoveryClaimStore) MarkSubmitted(ctx context.Context, id, successorTaskID pgtype.UUID) error {
	return s.MarkSubmittedIn(ctx, s.pool, id, successorTaskID)
}

// MarkSubmittedIn is MarkSubmitted on the caller's executor. Inside the
// dispatch transaction it commits with the dispatch and rolls back with it, so
// a claim is never submitted for a task that was not minted (CHE-4568).
func (s *RecoveryClaimStore) MarkSubmittedIn(ctx context.Context, ex db.DBTX, id, successorTaskID pgtype.UUID) error {
	return transition(ctx, ex, id, `state = 'submitted', successor_task_id = $2`, `state = 'claimed'`, successorTaskID)
}

// RenewIn fences a writer's claim on the executor that will dispatch. It
// restarts the stale window and, inside a transaction, keeps the row locked
// until the transaction ends, so the reaper skips it. It fails when the claim
// is gone: the reaper freed it while the writer was paused, and the writer must
// not dispatch.
func (s *RecoveryClaimStore) RenewIn(ctx context.Context, ex db.DBTX, id pgtype.UUID) error {
	return transition(ctx, ex, id, `claimed_at = now()`, `state = 'claimed'`)
}

// MarkAmbiguous keeps the claim's slot until Settle reconciles it.
func (s *RecoveryClaimStore) MarkAmbiguous(ctx context.Context, id pgtype.UUID) error {
	return transition(ctx, s.pool, id, `state = 'ambiguous'`, `state IN ('claimed', 'submitted')`)
}

// Settle ends a claim and frees its paced slot.
func (s *RecoveryClaimStore) Settle(ctx context.Context, id pgtype.UUID, state RecoveryState) error {
	return s.SettleIn(ctx, s.pool, id, state)
}

// SettleIn is Settle on the executor that holds the claim row's lock.
func (s *RecoveryClaimStore) SettleIn(ctx context.Context, ex db.DBTX, id pgtype.UUID, state RecoveryState) error {
	return transition(ctx, ex, id, `state = $2, settled_at = now()`, `state IN ('claimed', 'submitted', 'ambiguous')`, string(state))
}

func transition(ctx context.Context, ex db.DBTX, id pgtype.UUID, set, from string, args ...any) error {
	tag, err := ex.Exec(ctx, `UPDATE recovery_claim SET `+set+` WHERE id = $1 AND `+from, append([]any{id}, args...)...)
	if err != nil {
		return fmt.Errorf("update recovery claim: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("recovery claim %s is not in a state that allows this transition", util.UUIDToString(id))
	}
	return nil
}

// Policy shared by every automatic retry writer, so one failed lineage spends
// one budget whichever writer asks (CHE-4568).
const (
	recoveryPacedCap   = 2
	recoverySpacing    = 2 * time.Minute
	recoveryStaleClaim = 5 * time.Minute
)

// ErrRecoveryNotAdmitted: the claim store refused a recovery dispatch.
var ErrRecoveryNotAdmitted = errors.New("recovery claim not admitted")

// Discard drops a claim that never dispatched anything, so the failed run can
// still be recovered later. Released claims stay: they record a decision.
func (s *RecoveryClaimStore) Discard(ctx context.Context, id pgtype.UUID) error {
	return s.DiscardIn(ctx, s.pool, id)
}

// DiscardIn is Discard on the executor that holds the claim row's lock.
func (s *RecoveryClaimStore) DiscardIn(ctx context.Context, ex db.DBTX, id pgtype.UUID) error {
	_, err := ex.Exec(ctx, `DELETE FROM recovery_claim WHERE id = $1 AND state = 'claimed'`, id)
	if err != nil {
		return fmt.Errorf("discard recovery claim: %w", err)
	}
	return nil
}

// reapBatch bounds how many claims one reaper statement touches, so a table
// full of stale claims is drained over several passes instead of one statement
// that outlives the caller's context. Every statement picks its batch from
// rows it can still change, so each pass makes progress.
const reapBatch = 200

// openClaimStates are the states that hold a paced slot.
const openClaimStates = `('claimed', 'submitted', 'ambiguous')`

// derivedTasksOf yields (id, rank, created_at) for every task a claim's writer
// may have dispatched: the recorded successor (rank 0), a task derived from the
// failed run, or a task of the autopilot run a provider-failure reservation
// anchored (rank 1). c is the claim's table alias. Each branch is one equality
// on an indexed column; one OR across the columns would force a scan of
// agent_task_queue per claim.
func derivedTasksOf(c string) string {
	return `SELECT q.id, 0 AS rank, q.created_at, q.status FROM agent_task_queue q WHERE q.id = ` + c + `.successor_task_id
		UNION ALL SELECT q.id, 1, q.created_at, q.status FROM agent_task_queue q WHERE q.parent_task_id = ` + c + `.failed_task_id
		UNION ALL SELECT q.id, 1, q.created_at, q.status FROM agent_task_queue q WHERE q.retry_of_task_id = ` + c + `.failed_task_id
		UNION ALL SELECT q.id, 1, q.created_at, q.status FROM agent_task_queue q WHERE q.rerun_of_task_id = ` + c + `.failed_task_id
		UNION ALL SELECT q.id, 1, q.created_at, q.status FROM provider_failure_recovery pfr
			JOIN agent_task_queue q ON q.autopilot_run_id = pfr.recovery_run_id WHERE pfr.failed_task_id = ` + c + `.failed_task_id`
}

// dispatchedTaskOf is the task a stale claim's writer dispatched, found from
// evidence rather than from the claim's own state. NULL means nothing was
// dispatched.
func dispatchedTaskOf(c string) string {
	return `(SELECT d.id FROM (` + derivedTasksOf(c) + `) d ORDER BY d.rank, d.created_at LIMIT 1)`
}

// liveWorkOf is true while a task the claim dispatched can still run, or an
// autopilot run the claim's reservation anchored has not finished. Reconcile
// never expires such a claim.
func liveWorkOf(c string) string {
	return `(EXISTS (SELECT 1 FROM (` + derivedTasksOf(c) + `) d WHERE d.status IN ('queued', 'dispatched', 'running'))
	OR EXISTS (SELECT 1 FROM provider_failure_recovery pfr JOIN autopilot_run ar ON ar.id = pfr.recovery_run_id
		WHERE pfr.failed_task_id = ` + c + `.failed_task_id AND ar.status IN ('pending', 'issue_created', 'running')))`
}

// reapBatchOf is a CTE named batch holding, oldest first and at most reapBatch
// at a time, the stale open claims no live writer holds that also match where,
// with the extra columns cols selected from them. It is MATERIALIZED so the
// limit is applied once; a semi-join over the same subquery may be rescanned
// and would exceed it. SKIP LOCKED passes over a claim a dispatching writer has
// fenced (RenewIn), and the stale test is re-evaluated against a row a writer
// just renewed.
func reapBatchOf(cols, where string) string {
	return `WITH batch AS MATERIALIZED (SELECT r.id` + cols + ` FROM recovery_claim r
		WHERE r.workspace_id = $1 AND r.claimed_at < $2 AND r.state IN ` + openClaimStates + ` AND ` + where + `
		ORDER BY r.claimed_at LIMIT ` + strconv.Itoa(reapBatch) + ` FOR UPDATE OF r SKIP LOCKED)`
}

// ReapSettled settles claims nobody else will, from what the database shows.
// A stale claim whose dispatch committed (crash before MarkSubmitted, or an
// autopilot task minted after the reservation) is bound to that task and keeps
// its slot until the task ends. A stale claim with no dispatch and no
// reservation never reached the queue, so it is removed and the failed run
// becomes recoverable again. A reservation with no task yet stays ambiguous,
// which holds its slot. Without this the paced cap saturates forever.
func (s *RecoveryClaimStore) ReapSettled(ctx context.Context, workspaceID pgtype.UUID, now time.Time) error {
	return s.ReapSettledIn(ctx, s.pool, workspaceID, now)
}

// ReapSettledIn is ReapSettled on the executor the caller already holds.
func (s *RecoveryClaimStore) ReapSettledIn(ctx context.Context, ex db.DBTX, workspaceID pgtype.UUID, now time.Time) error {
	stale := now.Add(-recoveryStaleClaim)
	for _, stmt := range []string{
		// Bind a claim to the task it dispatched.
		reapBatchOf(`, `+dispatchedTaskOf("r")+` AS task`, `r.successor_task_id IS NULL AND `+dispatchedTaskOf("r")+` IS NOT NULL`) + `
		 UPDATE recovery_claim c SET state = 'submitted', successor_task_id = batch.task FROM batch WHERE c.id = batch.id`,
		// Settle a submitted claim by how its task ended. The batch locks the
		// claim (a writer renewing it holds the row) and the update rechecks
		// its state, age and task, so a claim a writer renewed or redispatched
		// is never settled by the outcome of its old task.
		`WITH batch AS MATERIALIZED (SELECT r.id, r.successor_task_id AS task, t.status FROM recovery_claim r JOIN agent_task_queue t ON t.id = r.successor_task_id
		   WHERE r.workspace_id = $1 AND r.state = 'submitted' AND r.claimed_at < $2 AND t.status IN ('completed', 'failed', 'cancelled')
		   ORDER BY r.claimed_at LIMIT ` + strconv.Itoa(reapBatch) + ` FOR UPDATE OF r SKIP LOCKED)
		 UPDATE recovery_claim c SET state = CASE batch.status WHEN 'completed' THEN 'completed' ELSE 'failed' END, settled_at = now()
		 FROM batch WHERE c.id = batch.id AND c.state = 'submitted' AND c.claimed_at < $2 AND c.successor_task_id = batch.task`,
		// Nothing was dispatched and nothing is reserved: the failed run is recoverable again.
		reapBatchOf(``, `r.state IN ('claimed', 'submitted') AND r.successor_task_id IS NULL AND `+dispatchedTaskOf("r")+` IS NULL
		   AND NOT EXISTS (SELECT 1 FROM provider_failure_recovery p WHERE p.failed_task_id = r.failed_task_id)`) + `
		 DELETE FROM recovery_claim c USING batch WHERE c.id = batch.id`,
		// A reservation with no task yet keeps its slot.
		reapBatchOf(``, `r.state IN ('claimed', 'submitted') AND `+dispatchedTaskOf("r")+` IS NULL
		   AND EXISTS (SELECT 1 FROM provider_failure_recovery p WHERE p.failed_task_id = r.failed_task_id)`) + `
		 UPDATE recovery_claim c SET state = 'ambiguous' FROM batch WHERE c.id = batch.id`,
	} {
		if _, err := ex.Exec(ctx, stmt, workspaceID, stale); err != nil {
			return fmt.Errorf("reap recovery claims: %w", err)
		}
	}
	return nil
}

// RecoveryClaimOccupant is one open claim, the rows that count against the
// paced cap, as an operator reads it.
type RecoveryClaimOccupant struct {
	ID, IssueID, FailedTaskID, SuccessorTaskID pgtype.UUID
	State, Mode                                string
	ClaimedAt                                  time.Time
	// Live: a task the claim dispatched can still run, or its autopilot run has
	// not finished. A live claim is never reconciled.
	Live bool
}

// Paced reports whether the claim counts toward wait_cap. A native_resume claim
// is listed with the paced ones but is exempt from the cap, so reconciling it
// frees no slot.
func (o RecoveryClaimOccupant) Paced() bool { return o.Mode != "native_resume" }

// Age is how long the claim has been open.
func (o RecoveryClaimOccupant) Age(now time.Time) time.Duration { return now.Sub(o.ClaimedAt) }

// Stale reports whether the reaper's stale window has passed.
func (o RecoveryClaimOccupant) Stale(now time.Time) bool {
	return o.ClaimedAt.Before(now.Add(-recoveryStaleClaim))
}

// RecoveryClaimCursor is the keyset position after the last claim of a page:
// the next page starts strictly after (ClaimedAt, ID).
type RecoveryClaimCursor struct {
	ClaimedAt time.Time
	ID        pgtype.UUID
}

// ListOpenPage returns up to limit of the workspace's open claims, oldest
// first, starting strictly after cursor (nil starts at the oldest). next is nil
// on the last page; otherwise it is the cursor for the following page, so an
// operator can walk every occupant however many there are.
func (s *RecoveryClaimStore) ListOpenPage(ctx context.Context, workspaceID pgtype.UUID, limit int, cursor *RecoveryClaimCursor) ([]RecoveryClaimOccupant, *RecoveryClaimCursor, error) {
	var afterAt any
	var afterID pgtype.UUID
	if cursor != nil {
		afterAt, afterID = cursor.ClaimedAt, cursor.ID
	}
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.issue_id, c.failed_task_id, c.successor_task_id, c.state, c.mode, c.claimed_at, `+liveWorkOf("c")+`
		FROM recovery_claim c
		WHERE c.workspace_id = $1 AND c.state IN `+openClaimStates+`
		  AND ($3::timestamptz IS NULL OR (c.claimed_at, c.id) > ($3::timestamptz, $4::uuid))
		ORDER BY c.claimed_at, c.id LIMIT $2`, workspaceID, limit+1, afterAt, afterID)
	if err != nil {
		return nil, nil, fmt.Errorf("list recovery claims: %w", err)
	}
	defer rows.Close()
	var out []RecoveryClaimOccupant
	for rows.Next() {
		var o RecoveryClaimOccupant
		if err := rows.Scan(&o.ID, &o.IssueID, &o.FailedTaskID, &o.SuccessorTaskID, &o.State, &o.Mode, &o.ClaimedAt, &o.Live); err != nil {
			return nil, nil, fmt.Errorf("scan recovery claim: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(out) <= limit {
		return out, nil, nil
	}
	out = out[:limit]
	last := out[limit-1]
	return out, &RecoveryClaimCursor{ClaimedAt: last.ClaimedAt, ID: last.ID}, nil
}

// ReconcileMayHaveMore reports whether a reconcile that settled n claims hit
// the per-statement bound, so another stale claim may remain.
func ReconcileMayHaveMore(n int) bool { return n >= reapBatch }

// ReconcileIn frees the paced slots stale claims hold that the reaper cannot
// settle: it marks as reconciled every stale open claim whose work is not live
// (a reservation that never produced a task, a claim bound to a task that no
// longer exists). A claim with live work, or one a writer holds locked, is left
// alone. claimID narrows it to one claim; the zero value means all. It returns
// how many claims it settled, at most reapBatch. Run ReapSettled first so claims
// with a finished task settle by their task's outcome.
func (s *RecoveryClaimStore) ReconcileIn(ctx context.Context, ex db.DBTX, workspaceID, claimID pgtype.UUID, now time.Time) (int, error) {
	tag, err := ex.Exec(ctx, reapBatchOf(``, `($3::uuid IS NULL OR r.id = $3) AND NOT `+liveWorkOf("r"))+`
		UPDATE recovery_claim c SET state = 'reconciled', settled_at = now() FROM batch WHERE c.id = batch.id`,
		workspaceID, now.Add(-recoveryStaleClaim), claimID)
	if err != nil {
		return 0, fmt.Errorf("reconcile recovery claims: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// recoveryHold carries an admitted claim from a writer's gate to its outcome.
type recoveryHold struct {
	claim     RecoveryClaim
	held      bool
	submitted bool // marked inside the dispatch transaction
	// ex is the transaction that holds the renewed claim row's lock, set by a
	// writer that fences inside a transaction it outlives. The writer settles the claim on it: any other connection would wait
	// on the lock for ever. nil means no lock is held (pool autocommit).
	ex db.DBTX
	// owned is the fence transaction this writer began (watchdog rerun); the
	// writer ends it when it settles the claim. nil when the caller's own
	// transaction holds the lock.
	owned pgx.Tx
	// leave frees the admission slot a connection-holding writer took.
	leave func()
	// refusal is why the shared store refused to admit the dispatch, "" when it did not refuse.
	refusal RecoveryClaimOutcome
}

// claimRecovery asks the shared store to admit one recovery dispatch for the
// failed run. admitted=false with a nil error is a refusal; the caller must
// not dispatch. A nil store admits everything (isolated test services). A run
// with no issue (a run-only autopilot) claims by the failed run and takes its
// workspace from the failed run's agent.
//
// q is the writer's own executor. A writer inside a transaction admits on that
// transaction, so it never waits for a second pooled connection while it holds
// the first (pool starvation under concurrent failures).
func (s *TaskService) claimRecovery(ctx context.Context, q *db.Queries, hold *recoveryHold, issueID, failedTaskID pgtype.UUID, mode RecoveryMode, ceiling int) (bool, error) {
	if s.RecoveryClaims == nil {
		return true, nil
	}
	if s.beforeRecoveryClaim != nil {
		s.beforeRecoveryClaim(ctx)
	}
	var workspaceID pgtype.UUID
	if issueID.Valid {
		issue, err := q.GetIssue(ctx, issueID)
		if err != nil {
			return false, fmt.Errorf("recovery claim: load issue: %w", err)
		}
		workspaceID = issue.WorkspaceID
	} else {
		failed, err := q.GetAgentTask(ctx, failedTaskID)
		if err != nil {
			return false, fmt.Errorf("recovery claim: load failed task: %w", err)
		}
		agent, err := q.GetAgent(ctx, failed.AgentID)
		if err != nil {
			return false, fmt.Errorf("recovery claim: load agent: %w", err)
		}
		workspaceID = agent.WorkspaceID
	}
	now := time.Now()
	params := RecoveryClaimParams{
		WorkspaceID: workspaceID, IssueID: issueID, FailedTaskID: failedTaskID, Mode: mode,
		NativeCeiling: ceiling, PacedCap: recoveryPacedCap, Spacing: recoverySpacing, Now: now,
	}
	var claim RecoveryClaim
	var outcome RecoveryClaimOutcome
	var err error
	if tx, ok := q.Conn().(pgx.Tx); ok {
		claim, outcome, err = s.claimOnTx(ctx, tx, params)
	} else {
		if mode != RecoveryModeNativeResume {
			if rerr := s.RecoveryClaims.ReapSettled(ctx, workspaceID, now); rerr != nil {
				slog.Warn("recovery claim: reap failed", "error", rerr)
			}
		}
		claim, outcome, err = s.RecoveryClaims.Claim(ctx, params)
	}
	if err != nil {
		return false, err
	}
	if outcome != RecoveryAdmitted {
		slog.Info("recovery claim refused", "failed_task_id", util.UUIDToString(failedTaskID), "mode", string(mode), "outcome", string(outcome))
		hold.refusal = outcome
		return false, nil
	}
	hold.claim, hold.held = claim, true
	if s.afterRecoveryClaim != nil {
		s.afterRecoveryClaim(ctx)
	}
	return true, nil
}

// claimOnTx admits inside a savepoint: a failed statement must not abort the
// writer's transaction, which may also carry the failed run's own status.
func (s *TaskService) claimOnTx(ctx context.Context, tx pgx.Tx, p RecoveryClaimParams) (RecoveryClaim, RecoveryClaimOutcome, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return RecoveryClaim{}, "", fmt.Errorf("begin recovery claim savepoint: %w", err)
	}
	defer sp.Rollback(ctx) // no-op once released
	if p.Mode != RecoveryModeNativeResume {
		if err := s.RecoveryClaims.ReapSettledIn(ctx, sp, p.WorkspaceID, p.Now); err != nil {
			return RecoveryClaim{}, "", err
		}
	}
	claim, outcome, err := s.RecoveryClaims.ClaimIn(ctx, sp, p)
	if err != nil {
		return RecoveryClaim{}, "", err
	}
	if err := sp.Commit(ctx); err != nil {
		return RecoveryClaim{}, "", fmt.Errorf("release recovery claim savepoint: %w", err)
	}
	return claim, outcome, nil
}

// fenceRecoveryClaim renews the writer's claim on the executor that dispatches,
// just before the dispatch. False means the claim was reaped while the writer
// was paused: the writer must not dispatch, and its hold is dropped. Inside a
// transaction the renewed row stays locked until commit, so no reaper can take
// it between the fence and the dispatch.
func (s *TaskService) fenceRecoveryClaim(ctx context.Context, hold *recoveryHold, ex db.DBTX) bool {
	if hold == nil || !hold.held {
		return true
	}
	if err := s.RecoveryClaims.RenewIn(ctx, ex, hold.claim.ID); err != nil {
		slog.Warn("recovery claim: lost before dispatch", "claim_id", util.UUIDToString(hold.claim.ID), "error", err)
		hold.held = false
		return false
	}
	if s.afterRecoveryFence != nil {
		s.afterRecoveryFence(ctx)
	}
	return true
}

// fenceRecoveryClaimOwned fences a writer that has no transaction of its own
// (watchdog rerun): it begins one, renews the claim on it and keeps it open
// until finishRecoveryClaim, so the row lock covers the whole dispatch however
// long the writer pauses. A writer holding no claim (nil store, refusal) passes.
// ponytail: costs one pooled connection for the length of the rerun.
func (s *TaskService) fenceRecoveryClaimOwned(ctx context.Context, hold *recoveryHold) bool {
	if hold == nil || !hold.held {
		return true
	}
	tx, err := s.RecoveryClaims.pool.Begin(ctx)
	if err != nil {
		slog.Warn("recovery claim: fence transaction failed", "claim_id", util.UUIDToString(hold.claim.ID), "error", err)
		return false
	}
	if !s.fenceRecoveryClaim(ctx, hold, tx) {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return false
	}
	hold.owned, hold.ex = tx, tx
	return true
}

// submitRecoveryClaim marks the claim submitted on the dispatch transaction's
// own executor, so it commits or rolls back with the dispatch. A failure is
// logged, not returned: the reaper resolves the claim from the queue.
func (s *TaskService) submitRecoveryClaim(ctx context.Context, hold *recoveryHold, q *db.Queries, successorTaskID pgtype.UUID) {
	if hold == nil || !hold.held {
		return
	}
	if err := s.RecoveryClaims.MarkSubmittedIn(ctx, q.Conn(), hold.claim.ID, successorTaskID); err != nil {
		slog.Warn("recovery claim: submit failed", "claim_id", util.UUIDToString(hold.claim.ID), "error", err)
		return
	}
	hold.submitted = true
}

// finishRecoveryClaim records what the writer did with its claim: a failed
// write discards it (nothing was dispatched, the run stays recoverable), a
// dispatch outside a transaction marks it submitted, and a decision not to
// dispatch releases it. A claim submitted inside the transaction is already
// final once the write succeeded.
// ponytail: a RerunIssue crash between its enqueue and this call leaves a
// claimed row; ReapSettled binds it to the dispatched task.
func (s *TaskService) finishRecoveryClaim(ctx context.Context, hold *recoveryHold, successorTaskID pgtype.UUID, dispatched bool, writeErr error) {
	if hold == nil || !hold.held || hold.submitted && writeErr == nil {
		return
	}
	if writeErr != nil && hold.ex != nil && hold.owned == nil {
		// The caller's transaction holds the claim row and is failing: it rolls
		// back, and the reaper frees the claim after the stale window.
		return
	}
	ctx = context.WithoutCancel(ctx)
	var ex db.DBTX = s.RecoveryClaims.pool
	if hold.ex != nil {
		ex = hold.ex
	}
	var err error
	switch {
	case writeErr != nil:
		err = s.RecoveryClaims.DiscardIn(ctx, ex, hold.claim.ID)
	case dispatched:
		err = s.RecoveryClaims.MarkSubmittedIn(ctx, ex, hold.claim.ID, successorTaskID)
	default:
		err = s.RecoveryClaims.SettleIn(ctx, ex, hold.claim.ID, RecoveryStateReleased)
	}
	if tx := hold.owned; tx != nil {
		hold.owned = nil
		if err != nil {
			_ = tx.Rollback(ctx)
		} else if cerr := tx.Commit(ctx); cerr != nil {
			err = cerr
		}
	}
	if err != nil {
		slog.Warn("recovery claim: finish failed", "claim_id", util.UUIDToString(hold.claim.ID), "error", err)
	}
}

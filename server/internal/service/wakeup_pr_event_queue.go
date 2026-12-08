package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Next-turn fallback for PR events (CHE-2298 a3). An event no mid-run delivery
// takes (no capability, no live run, a claim that lost the race with turn end)
// is handed to the issue's pr_needs_attention rule as a receipt: the rule keeps
// at most one pending wake, and the receipts it holds are the causes that wake
// lists. The event stays next_turn until the carrying run starts; a wake that
// ends unstarted, or a receipt the rule discarded, hands the cause back here.
const (
	wakeupPREventType    = "pr.event"
	wakeupPREventKeyBase = "pr_event:"
	wakeupPREventBatch   = 100
)

// prEventCursor makes the bridge walk the eligible events in batches. Events a
// rule cannot take now (switched off, held) keep no receipt, so without a
// cursor the same oldest batch would be selected on every pass and starve every
// later event. The cursor lives in memory: a restart begins a new walk.
type prEventCursor struct {
	mu     sync.Mutex
	at     pgtype.Timestamptz
	id     pgtype.UUID
	shrunk bool
}

func (c *prEventCursor) position() (pgtype.Timestamptz, pgtype.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at, c.id
}

func (c *prEventCursor) advance(at pgtype.Timestamptz, id pgtype.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.id = at, id
}

func (c *prEventCursor) rewind() { c.advance(pgtype.Timestamptz{}, pgtype.UUID{}) }

// limit is the batch size of the next read: the default, or the shrunk batch
// after an expired attempt, until a commit.
func (c *prEventCursor) limit() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shrunk {
		return prEventShrunkBatch
	}
	return wakeupPREventBatch
}

func (c *prEventCursor) committed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.shrunk = false
}

// expired records an attempt that hit a time bound. The next batch shrinks. If
// this one already was the shrunk size and its rows were read, the cursor moves
// past them, so a batch that always expires cannot hold back later events; they
// are retried when the walk rewinds. It returns the ids it skipped.
func (c *prEventCursor) expired(batch int, events []db.ListNextTurnPREventsRow) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.shrunk = true
	if batch > prEventShrunkBatch || len(events) == 0 {
		return nil
	}
	skipped := make([]string, len(events))
	for i, e := range events {
		skipped[i] = util.UUIDToString(e.ID)
	}
	last := events[len(events)-1]
	c.at, c.id = last.ObservedAt, last.ID
	return skipped
}

// queueNextTurnPREvents settles started wakes, then bridges every event no
// receipt is carrying. It follows TriggerPullRequestWakeup: same issue and
// configuration checks, same rebase, so a cause is never recorded under a
// revision dispatch would retire. A rule that is off or held records nothing
// but a visible note; the event stays stored for when the rule is back.
//
// The bridge transaction is bounded on the server and on the client (CHE-9240,
// wakeup_pr_event_bound.go). An expired attempt writes nothing, because
// receipts are written only inside the transaction; the next attempt reads a
// batch of prEventShrunkBatch, and if that batch expires after its rows were
// read the cursor moves past them so later events still progress. The walk
// rewinds at its end as before, so the skipped events are retried then.
func (s *IssueWakeupService) queueNextTurnPREvents(ctx context.Context, workspaceIDs []pgtype.UUID) error {
	limits := s.prEventLimits.orDefault()
	settleCtx, settleCancel := context.WithTimeout(ctx, limits.Client)
	err := func() error {
		tx, err := s.Tasks.TxStarter.Begin(settleCtx)
		if err != nil {
			return err
		}
		defer func() {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limits.Rollback)
			defer cancel()
			if err := tx.Rollback(rollbackCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
				slog.WarnContext(ctx, "pr event settlement: rollback failed", "error", err)
			}
		}()
		if err := setPREventBounds(settleCtx, tx, limits); err != nil {
			return err
		}
		if s.prEventSeam != nil {
			if err := s.prEventSeam(settleCtx, tx, prEventStageSettle, nil); err != nil {
				return err
			}
		}
		if err := markStartedPREventsDelivered(settleCtx, tx, s.Tasks.Queries, workspaceIDs); err != nil {
			return err
		}
		return tx.Commit(settleCtx)
	}()
	expired := prEventExpired(ctx, settleCtx, err)
	settleCancel()
	if expired {
		s.prEvents.expired(s.prEvents.limit(), nil)
		slog.WarnContext(ctx, "pr event settlement: expired", "error", err)
	} else if err != nil {
		return err
	}
	batch := s.prEvents.limit()
	afterAt, afterID := s.prEvents.position()
	boundedCtx, cancel := context.WithTimeout(ctx, limits.Client)
	defer cancel()
	var (
		events    []db.ListNextTurnPREventsRow
		withdrawn []db.AgentTaskQueue
		noted     []wakeupActivity
		readTook  time.Duration
	)
	began := time.Now()
	err = func() error {
		tx, err := s.Tasks.TxStarter.Begin(boundedCtx)
		if err != nil {
			return err
		}
		// The rollback must not depend on the caller or bound context: a
		// cancelled one would skip it. If it still fails pgx closes the
		// connection and the server aborts the transaction on disconnect.
		defer func() {
			rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), limits.Rollback)
			defer rollbackCancel()
			if err := tx.Rollback(rollbackCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
				slog.WarnContext(ctx, "pr event bridge: rollback failed", "error", err)
			}
		}()
		if err := setPREventBounds(boundedCtx, tx, limits); err != nil {
			return err
		}
		q := s.Tasks.Queries.WithTx(tx)
		if s.prEventSeam != nil {
			if err := s.prEventSeam(boundedCtx, tx, prEventStageRead, nil); err != nil {
				return err
			}
		}
		readBegan := time.Now()
		events, err = q.ListNextTurnPREvents(boundedCtx, db.ListNextTurnPREventsParams{
			WorkspaceIds: workspaceIDs, RowLimit: int32(batch), AfterObservedAt: afterAt, AfterID: afterID,
		})
		readTook = time.Since(readBegan)
		if err != nil {
			events = nil
			return err
		}
		if len(events) == 0 {
			return nil
		}
		if s.prEventSeam != nil {
			if err := s.prEventSeam(boundedCtx, tx, prEventStageBridge, events); err != nil {
				return err
			}
		}
		for _, e := range events {
			tasks, activity, err := s.bridgePREvent(boundedCtx, tx, q, e)
			if err != nil {
				return err
			}
			withdrawn = append(withdrawn, tasks...)
			noted = append(noted, activity...)
		}
		return tx.Commit(boundedCtx)
	}()
	took := time.Since(began)
	fields := []any{
		"batch", batch, "events", len(events), "read_ms", readTook.Milliseconds(), "tx_ms", took.Milliseconds(),
		"cursor_at", afterAt.Time, "cursor_id", util.UUIDToString(afterID),
	}
	if prEventExpired(ctx, boundedCtx, err) {
		skipped := s.prEvents.expired(batch, events)
		slog.WarnContext(ctx, "pr event bridge: expired", append(fields, "skipped_ids", skipped, "error", err)...)
		return err
	}
	if err != nil {
		return err
	}
	if took > prEventSlowTransaction {
		slog.WarnContext(ctx, "pr event bridge: slow transaction", fields...)
	} else {
		slog.DebugContext(ctx, "pr event bridge: tick", fields...)
	}
	if len(events) == 0 {
		s.prEvents.rewind()
		return nil
	}
	s.prEvents.committed()
	if len(events) < batch {
		s.prEvents.rewind()
	} else {
		last := events[len(events)-1]
		s.prEvents.advance(last.ObservedAt, last.ID)
	}
	for _, task := range withdrawn {
		s.Tasks.broadcastTaskEvent(ctx, protocol.EventTaskCancelled, task)
	}
	s.publishWakeupActivities(noted...)
	return nil
}

// markStartedPREventsDelivered disables JIT only for this high-cost sweep.
// Its plan is already index-backed; compiling that plan costs seconds and
// exceeds the wakeup tick's useful work window. The setting is transaction
// local and cannot affect later queries on the pooled connection.
func markStartedPREventsDelivered(ctx context.Context, tx pgx.Tx, queries *db.Queries, workspaceIDs []pgtype.UUID) error {
	if _, err := tx.Exec(ctx, `SET LOCAL jit = off`); err != nil {
		return err
	}
	if _, err := queries.WithTx(tx).MarkStartedPREventsDelivered(ctx, workspaceIDs); err != nil {
		return err
	}
	return nil
}

func (s *IssueWakeupService) bridgePREvent(ctx context.Context, tx pgx.Tx, q *db.Queries, e db.ListNextTurnPREventsRow) ([]db.AgentTaskQueue, []wakeupActivity, error) {
	var workspace pgtype.UUID
	if err := tx.QueryRow(ctx, "SELECT w.id FROM workspace w WHERE w.id=$1 FOR KEY SHARE OF w", e.WorkspaceID).Scan(&workspace); err != nil {
		return nil, nil, err
	}
	issue, err := q.LockWakeupIssue(ctx, e.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if active, err := systemWakeupIssueActive(ctx, q, issue, true); err != nil || !active {
		return nil, nil, err
	}
	// The event was selected before this issue lock: a legacy rule wake that
	// committed in between already carries it (CHE-2540).
	if covered, err := q.PREventCoveredByLegacyWake(ctx, e.ID); err != nil || covered {
		return nil, nil, err
	}
	ws, err := q.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return nil, nil, err
	}
	w, err := q.GetSystemWakeup(ctx, db.GetSystemWakeupParams{IssueID: issue.ID, SystemRule: systemRuleText(SystemRulePRAttention)})
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	var legacy *db.IssueWakeup
	if exists {
		legacy = &w
	}
	config, err := loadBuiltinWakeup(ctx, q, issue, SystemRulePRAttention, legacy)
	held := false
	switch {
	case errors.Is(err, errWakeupConfigHeld):
		config, held, err = nil, true, nil
	case errors.Is(err, errMalformedPRWakeupSettings):
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	enabled, err := prRuleEnabled(ws.Settings, SystemRulePRAttention, config != nil)
	if errors.Is(err, errMalformedPRWakeupSettings) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if config != nil {
		enabled = enabled && config.enabled()
	}
	if !exists {
		w, err = q.CreateSystemWakeup(ctx, db.CreateSystemWakeupParams{
			ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
			EventTypes: []string{}, Enabled: true, SystemRule: systemRuleText(SystemRulePRAttention),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			w, err = q.GetSystemWakeup(ctx, db.GetSystemWakeupParams{IssueID: issue.ID, SystemRule: systemRuleText(SystemRulePRAttention)})
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if !enabled || held || config.expired(w.CreatedAt.Time, time.Now()) {
		activity, err := s.notePREventQueued(ctx, q, w, e)
		return nil, activity, err
	}
	own, err := s.prEventIsOwnChange(ctx, tx, q, issue, config, w, e)
	if err != nil {
		return nil, nil, err
	}
	if own {
		activity, err := s.notePREventOwnChange(ctx, tx, q, w, e)
		return nil, activity, err
	}
	var withdrawn []db.AgentTaskQueue
	if w, withdrawn, err = rebaseBuiltinConfig(ctx, tx, q, issue, w, config); err != nil {
		return nil, nil, err
	}
	payload, err := json.Marshal(map[string]any{
		"event_id": util.UUIDToString(e.ID), "kind": e.Kind, "pr_number": e.PrNumber,
		"repo_owner": e.RepoOwner, "repo_name": e.RepoName, "head_sha": e.HeadSha, "base_sha": e.BaseSha,
		"old_head_sha": e.OldHeadSha, "check_name": e.CheckName,
	})
	if err != nil {
		return nil, nil, err
	}
	// A key per attempt: a receipt the rule discarded or a wake that never
	// started must not hide the cause from the next attempt.
	if _, err := q.RecordWakeupReceipt(ctx, db.RecordWakeupReceiptParams{
		ID: dbid.NewV7(), WakeupID: w.ID, Revision: w.Revision,
		EventKey: wakeupPREventKeyBase + util.UUIDToString(e.ID) + ":" + util.UUIDToString(dbid.NewV7()), EventType: wakeupPREventType, Payload: payload,
	}); err != nil {
		return nil, nil, err
	}
	return withdrawn, nil, q.MarkPREventNextTurn(ctx, e.ID)
}

// notePREventQueued keeps a cause the rule cannot take now on the timeline,
// once per event.
func (s *IssueWakeupService) notePREventQueued(ctx context.Context, q *db.Queries, w db.IssueWakeup, e db.ListNextTurnPREventsRow) ([]wakeupActivity, error) {
	id := util.UUIDToString(e.ID)
	if done, err := q.PREventQueuedNoted(ctx, db.PREventQueuedNotedParams{IssueID: e.IssueID, EventID: id}); err != nil || done {
		return nil, err
	}
	a, err := recordWakeupActivity(ctx, q, w, wakeupActivityTriggered, "system", pgtype.UUID{}, map[string]any{
		"rule": SystemRulePRAttention, "outcome": wakeupOutcomeQueuedNextTurn, "event_id": id,
		"message": fmt.Sprintf("PR event queued for next turn: %s on PR #%d", e.Kind, e.PrNumber),
	})
	return []wakeupActivity{a}, err
}

// ownChangeGrace is how long after a run ends a push or close it made can still
// reach the server: the webhook and the snapshot refresh trail the action.
const ownChangeGrace = 5 * time.Minute

// prEventIsOwnChange reports whether the agent this event would wake caused the
// event itself (CHE-5184): a head_changed or closed event observed while a run of
// that agent on the issue was live, or within ownChangeGrace after one ended.
// GitHub cannot say which agent acted. Agents share one bot identity and one git
// author, so the push actor, the commit author and the installation all name the
// same account for every agent. The run window on the issue is the only
// per-agent signal the server holds. Other kinds (checks_failed, conflict) and
// events with no agent target (member, squad without a leader) always wake.
func (s *IssueWakeupService) prEventIsOwnChange(ctx context.Context, tx pgx.Tx, q *db.Queries, issue db.Issue, config *builtinWakeup, w db.IssueWakeup, e db.ListNextTurnPREventsRow) (bool, error) {
	if e.Kind != "head_changed" && e.Kind != "closed" {
		return false, nil
	}
	target, err := builtinTarget(ctx, s, q, issue, config, w)
	if err != nil || target.Refused != "" || !target.Agent.ID.Valid {
		return false, err
	}
	var own bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM agent_task_queue t
		WHERE t.issue_id=$1 AND t.agent_id=$2 AND t.started_at IS NOT NULL
		  AND t.started_at <= $3
		  AND (t.completed_at IS NULL OR t.completed_at + $4::interval >= $3))`,
		issue.ID, target.Agent.ID, e.ObservedAt, ownChangeGrace.String()).Scan(&own)
	return own, err
}

// notePREventOwnChange retires an own-change event so no later pass offers it
// again, and keeps it on the timeline.
func (s *IssueWakeupService) notePREventOwnChange(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.IssueWakeup, e db.ListNextTurnPREventsRow) ([]wakeupActivity, error) {
	if _, err := tx.Exec(ctx, `UPDATE issue_pr_event SET status='superseded' WHERE id=$1 AND status IN ('accepted','next_turn')`, e.ID); err != nil {
		return nil, err
	}
	a, err := recordWakeupActivity(ctx, q, w, wakeupActivityTriggered, "system", pgtype.UUID{}, map[string]any{
		"rule": SystemRulePRAttention, "outcome": wakeupOutcomeOwnChange, "event_id": util.UUIDToString(e.ID),
		"message": fmt.Sprintf("PR event not delivered, the agent made it: %s on PR #%d", e.Kind, e.PrNumber),
	})
	return []wakeupActivity{a}, err
}

// prEventCause names one pending PR fact for the "queued for next turn" activity.
func prEventCause(r db.IssueWakeupReceipt) string {
	var p struct {
		Kind     string `json:"kind"`
		PRNumber int32  `json:"pr_number"`
	}
	_ = json.Unmarshal(r.Payload, &p)
	if p.Kind == "" {
		p.Kind = r.EventType
	}
	return fmt.Sprintf("%s on PR #%d", p.Kind, p.PRNumber)
}

// maxPREventSentences bounds the instruction of a wake that carries many
// causes; the trigger facts list every one of them.
const maxPREventSentences = 5

// prAttentionInstruction words the instruction of a pr_needs_attention wake from
// every cause it carries, one sentence per distinct cause. A pr.event cause is
// worded by its kind from its own receipt, so each names its own PR and a field
// the event does not carry is left out with its clause. Any other receipt is a
// mergeability or returned-to-draft cause and keeps its own text. A wake with
// no receipt falls back to the latest facts.
func prAttentionInstruction(receipts []db.IssueWakeupReceipt, pr string, facts map[string]any) string {
	var sentences []string
	seen := map[string]bool{}
	add := func(key, sentence string) {
		if !seen[key] {
			seen[key] = true
			sentences = append(sentences, sentence)
		}
	}
	// notMerge is set by any cause that says the PR cannot merge; legacy marks
	// causes that bring their own closing guidance.
	notMerge, legacy := false, false
	for _, r := range receipts {
		if r.EventType != wakeupPREventType {
			var own map[string]any
			if json.Unmarshal(r.Payload, &own) != nil {
				continue
			}
			number, _ := own["pr_number"].(float64)
			url, _ := own["pr_url"].(string)
			label := prLabel(int64(number), url)
			if number == 0 {
				label = pr
			}
			legacy = true
			notMerge = notMerge || own["reason"] != PRAttentionDraft
			add(fmt.Sprintf("%s|%v|%v|%v|%v", r.EventType, number, own["reason"], own["merge_state"], own["head_sha"]), prAttentionLegacyText(label, own))
			continue
		}
		var p struct {
			Kind       string `json:"kind"`
			PRNumber   int64  `json:"pr_number"`
			RepoOwner  string `json:"repo_owner"`
			RepoName   string `json:"repo_name"`
			HeadSHA    string `json:"head_sha"`
			BaseSHA    string `json:"base_sha"`
			OldHeadSHA string `json:"old_head_sha"`
			CheckName  string `json:"check_name"`
		}
		if json.Unmarshal(r.Payload, &p) != nil {
			continue
		}
		notMerge = notMerge || p.Kind == "conflict"
		sentence := prEventSentence(prLabel(p.PRNumber, ""), p.Kind, p.HeadSHA, p.BaseSHA, p.OldHeadSHA, p.CheckName)
		add(p.RepoOwner+"/"+p.RepoName+"|"+sentence, sentence)
	}
	if len(sentences) == 0 {
		return prAttentionLegacyText(pr, facts)
	}
	text := strings.Join(sentences[:min(len(sentences), maxPREventSentences)], " ")
	if more := len(sentences) - maxPREventSentences; more > 0 {
		text += fmt.Sprintf(" %d more PR events are in the trigger facts.", more)
	}
	// The guard rides on the causes, not on which sentences fit: a conflict
	// never loses "Do not merge" to a draft cause or to the sentence cap.
	switch {
	case notMerge && !strings.Contains(text, "Do not merge"):
		text += " Update the branch or resolve the conflicts, or say on this issue who owns that. Do not merge."
	case !notMerge && !legacy:
		text += " Read the current PR and issue state, then decide what follow-up is needed."
	}
	return text
}

func prLabel(number int64, url string) string {
	label := fmt.Sprintf("PR #%d", number)
	if url != "" {
		label += " (" + url + ")"
	}
	return label
}

func prEventSentence(pr, kind, head, base, oldHead, check string) string {
	onHead := ""
	if head != "" {
		onHead = " on head " + head
	}
	switch kind {
	case "head_changed":
		text := "Linked " + pr + " has a new head"
		if head != "" {
			text += ": " + head
		}
		if oldHead != "" {
			text += ", replacing " + oldHead
		}
		return text + "."
	case "conflict":
		text := "Linked " + pr + " has a merge conflict" + onHead
		if base != "" {
			text += " against base " + base
		}
		return text + "."
	case "checks_failed":
		text := "Checks for linked " + pr + " failed" + onHead
		if check != "" {
			text += "; failing check: " + check
		}
		return text + "."
	default:
		if kind == "" {
			kind = "event"
		}
		return "Linked " + pr + " reported " + kind + onHead + "."
	}
}

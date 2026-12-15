package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/askguard"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const askRepairBatch = 20

// askRepairFault lets a test stop an admission just before its commit.
var askRepairFault func(point string) error

func askRepairFaultAt(point string) error {
	if askRepairFault == nil {
		return nil
	}
	return askRepairFault(point)
}

// Why a root failed. The agent that produced the event owns the failure.
const (
	askRepairAgentUnavailable = "agent_unavailable"
	askRepairRefused          = "admission_refused"
	askRepairCreatedAsk       = "repair_created_ask"
	askRepairNoRequest        = "no_matching_request"
)

var askRepairFailureText = map[string]string{
	askRepairAgentUnavailable: "the agent that asked is archived or missing, so no repair run could start",
	askRepairRefused:          "a repair run for the agent was refused by the run gates",
	askRepairCreatedAsk:       "the repair run produced another ask that did not reach a person",
	askRepairNoRequest:        "the repair run ended without the decision request",
}

// repairAsks gives each event that cannot be sent as a notice one repair run
// for its agent, then closes every root whose repair run has ended.
func (handler *Handler) repairAsks(ctx context.Context) error {
	return errors.Join(handler.admitAskRepairs(ctx), handler.settleAskRepairs(ctx))
}

// askRepairScanPages bounds how many batches one pass reads past held events.
const askRepairScanPages = 10

// admitAskRepairs admits at most one repair run per recovery root. One failing
// event does not hold back the others. A held event (CHE-11131) does not count
// toward the batch, so a pass reads on past held events, up to a bound.
func (handler *Handler) admitAskRepairs(ctx context.Context) error {
	var failures []error
	acted := 0
	after := pgtype.UUID{}
	for page := 0; page < askRepairScanPages && acted < askRepairBatch; page++ {
		events, err := handler.Queries.ListAskRepairEvents(ctx, db.ListAskRepairEventsParams{AfterID: after, BatchSize: askRepairBatch})
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, event := range events {
			held, err := handler.admitAskRepair(ctx, event)
			if err != nil {
				slog.Warn("ask repair admission failed", "event_id", uuidToString(event.ID), "error", err)
				failures = append(failures, err)
			}
			if !held {
				acted++
			}
			after = event.ID
		}
		if len(events) < askRepairBatch {
			break
		}
	}
	return errors.Join(failures...)
}

// admitAskRepair writes the root row and enqueues the repair run in one
// transaction, so a restart finds both or neither. A refusal rolls back only
// the enqueue and records the failed root. It reports held when the ask waits
// for the person's open card or repair run (CHE-11131) and nothing changed.
func (handler *Handler) admitAskRepair(ctx context.Context, listed db.AskGuardEvent) (held bool, err error) {
	err = handler.admitAskRepairTx(ctx, listed, &held)
	return held, err
}

func (handler *Handler) admitAskRepairTx(ctx context.Context, listed db.AskGuardEvent, held *bool) error {
	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)
	event, err := queries.LockAskGuardEvent(ctx, db.LockAskGuardEventParams{ID: listed.ID, WorkspaceID: listed.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if event.ClearedAt.Valid || event.RepairHandledAt.Valid || !event.RepairReason.Valid {
		return nil
	}
	handled := func() error {
		if err := queries.SetAskGuardEventRepairHandled(ctx, db.SetAskGuardEventRepairHandledParams{ID: event.ID, WorkspaceID: event.WorkspaceID}); err != nil {
			return err
		}
		return transaction.Commit(ctx)
	}
	issue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: event.WorkspaceID, ID: event.IssueID})
	if errors.Is(err, pgx.ErrNoRows) {
		return handled()
	}
	if err != nil {
		return err
	}
	task, err := queries.GetAgentTask(ctx, event.TaskID)
	if err != nil {
		return err
	}
	rootID := event.ID
	if event.RootID.Valid {
		rootID = event.RootID
	}
	// CHE-11131: an ask of an earlier run (its own root) merges per issue and
	// person. An ask a repair run left keeps the root rule below.
	if rootID == event.ID {
		outcome, err := coalesceAskRepair(ctx, transaction, queries, event)
		if err != nil {
			return err
		}
		switch outcome {
		case askRepairHeld:
			*held = true
			return nil
		case askRepairSuperseded:
			return transaction.Commit(ctx)
		}
	}
	root, err := queries.InsertAskRepairRoot(ctx, db.InsertAskRepairRootParams{ID: rootID, WorkspaceID: event.WorkspaceID, IssueID: event.IssueID, AgentID: task.AgentID})
	if errors.Is(err, pgx.ErrNoRows) {
		// The root has its repair run. An open ask beyond it is not repaired twice.
		if root, err = queries.LockAskRepairRoot(ctx, db.LockAskRepairRootParams{ID: rootID, WorkspaceID: event.WorkspaceID}); err != nil {
			return err
		}
		if err := handler.failAskRepairRoot(ctx, queries, root, askRepairCreatedAsk); err != nil {
			return err
		}
		return handled()
	}
	if err != nil {
		return err
	}
	agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: event.WorkspaceID, ID: task.AgentID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) || agent.ArchivedAt.Valid {
		if err := handler.failAskRepairRoot(ctx, queries, root, askRepairAgentUnavailable); err != nil {
			return err
		}
		return handled()
	}
	// A savepoint keeps the root row when the normal enqueue gates (project
	// stop, run budget, role and approval) refuse the run.
	admission, err := transaction.Begin(ctx)
	if err != nil {
		return err
	}
	defer admission.Rollback(ctx)
	repair, enqueueErr := handler.TaskService.EnqueueAskRepairTaskInTx(ctx, queries.WithTx(admission), issue, agent.ID, askRepairMessage(event, issue))
	if enqueueErr != nil {
		if err := admission.Rollback(ctx); err != nil {
			return errors.Join(enqueueErr, err)
		}
		slog.Warn("ask repair run refused", "event_id", uuidToString(event.ID), "error", enqueueErr)
		if err := handler.failAskRepairRoot(ctx, queries, root, askRepairRefused); err != nil {
			return err
		}
		return handled()
	}
	if err := queries.SetAskRepairRootTask(ctx, db.SetAskRepairRootTaskParams{ID: root.ID, WorkspaceID: root.WorkspaceID, RepairTaskID: repair.ID}); err != nil {
		return err
	}
	if err := admission.Commit(ctx); err != nil {
		return err
	}
	if err := queries.SetAskGuardEventRepairHandled(ctx, db.SetAskGuardEventRepairHandledParams{ID: event.ID, WorkspaceID: event.WorkspaceID}); err != nil {
		return err
	}
	if err := askRepairFaultAt("before_commit"); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return err
	}
	handler.TaskService.PublishTaskEnqueued(ctx, repair)
	return nil
}

type askRepairCoalesce int

const (
	askRepairProceed askRepairCoalesce = iota
	askRepairHeld
	askRepairSuperseded
)

// coalesceAskRepair (CHE-11131) decides, for an ask of an earlier run, whether
// it still needs its own repair run. The person is the event's member, or the
// one member its source mentions; an ask with no single person proceeds as
// before. A card that carries this very ask (its intent or its comment;
// CHE-12522) settles it when it is open or was answered inside the re-ask
// window: the server clears the ask. A card for another question never settles
// the ask, even one the same run opened or one answered later: an open one
// holds the ask, an answered one lets it proceed, so a genuine ask is never
// dropped. The one exception is the answered card of a repair run that
// recovered another ask of the person: repair runs merge a person's stale asks
// into one card (CHE-11131), so its answer serves the later asks. Another admitted repair run for
// the same person on the issue holds it: a second run would send a second
// card. A transaction lock per issue keeps two passes from admitting two asks
// of one person at once.
func coalesceAskRepair(ctx context.Context, transaction pgx.Tx, queries *db.Queries, event db.AskGuardEvent) (askRepairCoalesce, error) {
	person := askRepairPerson(event.MemberID, event.SourceText.String)
	if !person.Valid {
		return askRepairProceed, nil
	}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('ask-repair:' || $1::text, 0))`, uuidToString(event.IssueID)); err != nil {
		return askRepairProceed, err
	}
	supersede := func(card pgtype.UUID, why string) (askRepairCoalesce, error) {
		if err := queries.ClearSupersededAskGuardEvent(ctx, db.ClearSupersededAskGuardEventParams{ID: event.ID, WorkspaceID: event.WorkspaceID}); err != nil {
			return askRepairProceed, err
		}
		slog.Info("ask repair superseded by "+why, "event_id", uuidToString(event.ID), "request_id", uuidToString(card))
		return askRepairSuperseded, nil
	}
	// A card of this ask, answered inside the re-ask window or open, supersedes
	// it even when it opened before the ask: the server would refuse a repair
	// run's request as a re-ask, so the run could only end in a failure.
	card, status, err := relatedAskCard(ctx, queries, event, person)
	if err != nil {
		return askRepairProceed, err
	}
	if card.Valid {
		return supersede(card, "its own "+status+" card")
	}
	// The card of a repair run that recovered another ask of this person, once
	// answered, serves the later asks: repair runs merge a person's stale asks
	// into one card (CHE-11131). A plain answered card of another question does
	// not (CHE-12522).
	card, err = queries.GetAnsweredRecoveryCardSince(ctx, db.GetAnsweredRecoveryCardSinceParams{WorkspaceID: event.WorkspaceID, IssueID: event.IssueID, HumanUserID: person, AskedAt: event.CreatedAt})
	if err == nil {
		return supersede(card, "an answered recovery card")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return askRepairProceed, err
	}
	open, err := queries.HasOpenAskCard(ctx, db.HasOpenAskCardParams{WorkspaceID: event.WorkspaceID, IssueID: event.IssueID, HumanUserID: person})
	if err != nil || open {
		return askRepairHeld, err
	}
	admitted, err := queries.ListAdmittedAskRepairRootAsks(ctx, db.ListAdmittedAskRepairRootAsksParams{WorkspaceID: event.WorkspaceID, IssueID: event.IssueID, RootID: event.ID})
	if err != nil {
		return askRepairProceed, err
	}
	for _, other := range admitted {
		if askRepairPerson(other.MemberID, other.Source) == person {
			return askRepairHeld, nil
		}
	}
	return askRepairProceed, nil
}

// relatedAskCard is a card of the person that carries this very ask and can
// settle it: open, or answered inside the re-ask window before the ask. The
// card matches by the ask's intent or comment, never by issue and person alone.
// It returns no card (invalid id) when none matches.
func relatedAskCard(ctx context.Context, queries *db.Queries, event db.AskGuardEvent, person pgtype.UUID) (pgtype.UUID, string, error) {
	window := event.CreatedAt
	window.Time = window.Time.Add(-decisionReaskWindow)
	for _, status := range []string{"answered", "open"} {
		card, err := queries.GetRelatedAskCard(ctx, db.GetRelatedAskCardParams{WorkspaceID: event.WorkspaceID, IssueID: event.IssueID, HumanUserID: person,
			Status: status, Since: window, IntentID: event.IntentID, CommentID: event.CommentID})
		if err == nil {
			return card, status, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, "", err
		}
	}
	return pgtype.UUID{}, "", nil
}

// askRepairPerson is the person an ask is for: the event's member, else the
// one member its source mentions. Zero or several mentioned members give none.
func askRepairPerson(member pgtype.UUID, source string) pgtype.UUID {
	if member.Valid {
		return member
	}
	var person pgtype.UUID
	for _, id := range askguard.MentionedMembers(source) {
		parsed := parseUUID(id)
		if person.Valid && person != parsed {
			return pgtype.UUID{}
		}
		person = parsed
	}
	return person
}

// askRepairMessage is the repair run's message: the exact request command and
// why the ask did not reach the person. It carries no source text, so a run for
// an event whose recipient lost access learns nothing the recipient could not read.
func askRepairMessage(event db.AskGuardEvent, issue db.Issue) string {
	// Without a named person the request command omits --for: the server asks
	// the issue's requester, else the workspace owner.
	person := ""
	if event.MemberID.Valid {
		person = " --for " + uuidToString(event.MemberID)
	}
	return fmt.Sprintf("Ask recovery: an ask from your earlier run on issue %s did not reach a person (reason: %s). "+
		"Ask the person now with one decision request, one question in a file: "+
		"`multica decision request --issue %s%s --class <reversible|spend|deploy|publish|irreversible|product_direction> --recovers %s --ask-file <ask.json>`. "+
		"If you make no matching request, the ask counts as failed and the failure stays with you. "+
		"This message grants no decision, merge or deploy authority.",
		uuidToString(issue.ID), event.RepairReason.String, uuidToString(issue.ID), person, uuidToString(event.ID))
}

// settleAskRepairs closes each root whose repair run has ended: settled when
// the event was answered by a request and nothing new is open, failed otherwise.
func (handler *Handler) settleAskRepairs(ctx context.Context) error {
	roots, err := handler.Queries.ListEndedAskRepairRoots(ctx, askRepairBatch)
	if err != nil {
		return err
	}
	var failures []error
	for _, root := range roots {
		if err := handler.settleAskRepair(ctx, root); err != nil {
			slog.Warn("ask repair settle failed", "root_id", uuidToString(root.ID), "error", err)
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (handler *Handler) settleAskRepair(ctx context.Context, listed db.AskRepairRoot) error {
	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)
	root, err := queries.LockAskRepairRoot(ctx, db.LockAskRepairRootParams{ID: listed.ID, WorkspaceID: listed.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if root.State != "admitted" {
		return nil
	}
	reason := ""
	original, err := queries.GetAskGuardEventInWorkspace(ctx, db.GetAskGuardEventInWorkspaceParams{ID: root.ID, WorkspaceID: root.WorkspaceID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	open, err := queries.CountOpenAskRepairRootEvents(ctx, db.CountOpenAskRepairRootEventsParams{RootID: root.ID, WorkspaceID: root.WorkspaceID})
	if err != nil {
		return err
	}
	switch {
	case open > 0:
		reason = askRepairCreatedAsk
	case errors.Is(err, pgx.ErrNoRows) || !original.ClearedAt.Valid:
		reason = askRepairNoRequest
	}
	if reason == "" {
		if err := queries.SettleAskRepairRoot(ctx, db.SettleAskRepairRootParams{ID: root.ID, WorkspaceID: root.WorkspaceID}); err != nil {
			return err
		}
	} else if err := handler.failAskRepairRoot(ctx, queries, root, reason); err != nil {
		return err
	}
	return transaction.Commit(ctx)
}

// failAskRepairRoot sets an open root to failed and writes the one system
// comment, in the caller's transaction. The comment names the owning agent in
// plain text and mentions nobody.
func (handler *Handler) failAskRepairRoot(ctx context.Context, queries *db.Queries, root db.AskRepairRoot, reason string) error {
	commentID := dbid.NewV7()
	failed, err := queries.FailAskRepairRoot(ctx, db.FailAskRepairRootParams{ID: root.ID, WorkspaceID: root.WorkspaceID, FailureReason: pgtype.Text{String: reason, Valid: true}, FailureCommentID: commentID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// The one record of why recovery stopped: a failed root is never retried.
	slog.Warn("ask recovery failed", "root_id", uuidToString(failed.ID), "issue_id", uuidToString(failed.IssueID), "reason", reason, "detail", askRepairFailureText[reason])
	name := uuidToString(failed.AgentID)
	if agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: failed.WorkspaceID, ID: failed.AgentID}); err == nil {
		name = agent.Name
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	content := fmt.Sprintf("Ask recovery failed for event %s: %s. Owner: agent %s. The failure is listed in the decision brief.", uuidToString(failed.ID), askRepairFailureText[reason], plainName(name))
	_, err = queries.CreateComment(ctx, db.CreateCommentParams{ID: commentID, IssueID: failed.IssueID, WorkspaceID: failed.WorkspaceID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Content: content, Type: "system"})
	return err
}

// plainName drops the characters that could turn a name into a mention link.
func plainName(name string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune("[]()<>@`", r) {
			return -1
		}
		return r
	}, name)
}

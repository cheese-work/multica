package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/askguard"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// reconcileAskGuard is the ask guard pass of the decision worker. It writes one
// event for each unserved target of a sealed intent once the intent's run has
// ended (S3). A restart or a second pass finds the same rows: the unique index
// on (intent, member) makes the insert a no-op. A workspace with the guard off
// is skipped in the query, so it never holds up a batch.
func (h *Handler) reconcileAskGuard(ctx context.Context) error {
	targets, err := h.Queries.ListAskGuardIntentTargets(ctx, decisionBatchSize)
	if err != nil {
		return err
	}
	var failures error
	for _, t := range targets {
		sum := sha256.Sum256([]byte(uuidToString(t.IntentID) + ":" + uuidToString(t.HumanUserID)))
		_, err := h.Queries.InsertAskGuardIntentTargetEvent(ctx, db.InsertAskGuardIntentTargetEventParams{
			ID: dbid.NewV7(), WorkspaceID: t.WorkspaceID, IssueID: t.IssueID, TaskID: t.TaskID,
			PayloadSha256: hex.EncodeToString(sum[:]), Mode: t.Mode, IntentID: t.IntentID, MemberID: t.HumanUserID,
		})
		switch {
		case err == nil:
			h.Metrics.RecordAskGuardEvent(t.Mode, "created")
		case !errors.Is(err, pgx.ErrNoRows):
			failures = errors.Join(failures, err)
		}
	}
	return failures
}

// clearAskGuardEvent is the matching outcome of --recovers: the request clears
// the event only when the event is for this issue and the person the request
// asks. A request for A never clears B's event, and a request without recovers
// clears nothing. An event that is already cleared stays cleared. A request
// answers one event: the unique index on the clearing request refuses a retry
// that names a second one, even when two retries race. An event with no member
// is recovered only by the repair run its root admitted, named by taskID. A
// request whose event's run already asked the same person on the same issue is
// refused with the existing request's id.
func clearAskGuardEvent(ctx context.Context, queries *db.Queries, issue db.Issue, eventID, member, requestID, taskID pgtype.UUID) error {
	if !eventID.Valid {
		return nil
	}
	event, err := queries.GetAskGuardEventForMember(ctx, db.GetAskGuardEventForMemberParams{ID: eventID, WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, MemberID: member, TaskID: taskID})
	if errors.Is(err, pgx.ErrNoRows) {
		return decisionIntentRefusal{http.StatusBadRequest, "recovers names no guard event for this issue and the person this request asks"}
	}
	if err != nil {
		return err
	}
	if event.ClearedByRequestID == requestID {
		return nil // a retry of the request that already cleared it
	}
	// The run that left the event already asked this person on this issue: a
	// second card would repeat it (CHE-8752). The server names the first one.
	earlier, err := queries.GetEarlierRequestOfTaskForMember(ctx, db.GetEarlierRequestOfTaskForMemberParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, HumanUserID: member, TaskID: event.TaskID, ID: requestID})
	if err == nil {
		refusal := decisionIntentRefusal{http.StatusConflict, "recovers names an event whose run already asked this person on this issue: decision request " + uuidToString(earlier) + " serves it; do not open another"}
		// The run's earlier card of any kind refuses the request (CHE-8752), but
		// it settles the event only when it carries this very ask and is open or
		// recently answered (CHE-12522): a cancelled card or one for another
		// question of the run must not drop the ask.
		card, _, relatedErr := relatedAskCard(ctx, queries, event, member)
		if relatedErr != nil {
			return relatedErr
		}
		if card.Valid {
			return duplicateAskRefusal{refusal}
		}
		return refusal
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	err = queries.ClearAskGuardEvent(ctx, db.ClearAskGuardEventParams{ID: eventID, ClearedByRequestID: requestID})
	var constraint *pgconn.PgError
	if errors.As(err, &constraint) && constraint.Code == "23505" {
		return decisionIntentRefusal{http.StatusBadRequest, "this request already recovers another guard event"}
	}
	return err
}

// serveAskGuardEventByOpenCard is --recovers for a request that another run's
// open card already answers: the same checks as clearAskGuardEvent (this issue,
// the card's person, the repair run for a memberless event), then the event
// clears without a clearing request, so the card's own event is not displaced.
func serveAskGuardEventByOpenCard(ctx context.Context, queries *db.Queries, issue db.Issue, eventID, member, taskID pgtype.UUID) error {
	if !eventID.Valid {
		return nil
	}
	_, err := queries.GetAskGuardEventForMember(ctx, db.GetAskGuardEventForMemberParams{ID: eventID, WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, MemberID: member, TaskID: taskID})
	if errors.Is(err, pgx.ErrNoRows) {
		return decisionIntentRefusal{http.StatusBadRequest, "recovers names no guard event for this issue and the person this request asks"}
	}
	if err != nil {
		return err
	}
	return queries.ServeAskGuardEventByOpenCard(ctx, eventID)
}

// clearNotifyOnlyAskEvents (CHE-7438) closes the events that a refused comment
// of this task opened, when the task posts the same report with --notify-only:
// the FYI is the exit the refusal named, and it asks nobody. A source that
// names a member the FYI does not link is a real ask and stays open for a
// decision request; a source whose members the FYI already tags needs no second
// ping from recovery (CHE-10352). It runs in the comment's transaction, so the clear and the comment
// commit together.
func clearNotifyOnlyAskEvents(ctx context.Context, queries *db.Queries, issue db.Issue, taskID, commentID pgtype.UUID, content string) error {
	events, err := queries.ListNotifyOnlyClearableAskGuardEvents(ctx, db.ListNotifyOnlyClearableAskGuardEventsParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, TaskID: taskID})
	if err != nil {
		return err
	}
	tagged := map[string]bool{}
	for _, id := range askguard.MentionedMembers(content) {
		tagged[id] = true
	}
	for _, event := range events {
		if !allTagged(askguard.MentionedMembers(event.Source), tagged) {
			continue
		}
		if err := queries.ClearAskGuardEventByComment(ctx, db.ClearAskGuardEventByCommentParams{ID: event.ID, ClearedByCommentID: commentID}); err != nil {
			return err
		}
	}
	return nil
}

// allTagged reports whether every member id is in tagged. No ids is true.
func allTagged(ids []string, tagged map[string]bool) bool {
	for _, id := range ids {
		if !tagged[id] {
			return false
		}
	}
	return true
}

// serveAskGuardEvents clears older asks for the request's person across runs.
func serveAskGuardEvents(ctx context.Context, queries *db.Queries, issue db.Issue, member pgtype.UUID, requestedAt pgtype.Timestamptz) error {
	if err := queries.ServeAskGuardEventsForRequest(ctx, db.ServeAskGuardEventsForRequestParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, MemberID: member, RequestedAt: requestedAt}); err != nil {
		return err
	}
	events, err := queries.ListMemberlessAskEventsForRequest(ctx, db.ListMemberlessAskEventsForRequestParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, RequestedAt: requestedAt})
	if err != nil {
		return err
	}
	for _, event := range events {
		if askRepairPerson(pgtype.UUID{}, event.Source) == member {
			if err := queries.ClearSupersededAskGuardEvent(ctx, db.ClearSupersededAskGuardEventParams{WorkspaceID: issue.WorkspaceID, ID: event.ID}); err != nil {
				return err
			}
		}
	}
	return nil
}

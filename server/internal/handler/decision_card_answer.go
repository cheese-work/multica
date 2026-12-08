package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/commentguard"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const maxDecisionCardTextBytes = 8 << 10

// errCoversAckRequired refuses a batch option answer whose client did not
// acknowledge the covered decisions. Nothing is written or propagated.
var errCoversAckRequired = decisionIntentRefusal{http.StatusBadRequest, "covers_ack_required: this card also answers other decisions; reload the card to see and acknowledge them"}

// decisionCardAnswerInput is one card answer: a chosen option label, free text,
// or both. The label must match one the card offers.
type decisionCardAnswerInput struct {
	Option string `json:"option"`
	Text   string `json:"text"`
	// The DM the person answered from. A mirrored card names its own lane; empty
	// means the card's original lane.
	ViewSessionID string `json:"view_session_id,omitempty"`
	// A gated class also carries the revisions the person saw and the passkey
	// assertion over them.
	AnswerRevision *int32          `json:"answer_revision,omitempty"`
	PolicyRevision int32           `json:"policy_revision,omitempty"`
	Assertion      json.RawMessage `json:"assertion,omitempty"`
	// A batch card's option answer also closes the cards it covers. It carries
	// the digest of the covered decisions the person saw (batchCoverAck); a
	// client that never showed them sends none, and the answer is refused.
	CoversAck string `json:"covers_ack,omitempty"`
}

// AnswerDecisionRequest records the request's human answering on the card. The
// server writes the answer, the quote comment on the issue and the card state in
// one transaction, and schedules the issue wake itself. No DM-agent run is
// enqueued: that is what separates it from typing the answer in the composer.
func (handler *Handler) AnswerDecisionRequest(writer http.ResponseWriter, request *http.Request) {
	if request.Header.Get("X-Actor-Source") != "interactive_jwt" {
		writeError(writer, http.StatusForbidden, "a card answer requires the request's human in the web app")
		return
	}
	workspaceID := handler.resolveWorkspaceID(request)
	if _, ok := handler.requireWorkspaceMember(writer, request, workspaceID, "workspace not found"); !ok {
		return
	}
	workspaceUUID, ok := parseUUIDOrBadRequest(writer, workspaceID, "workspace_id")
	if !ok {
		return
	}
	requestID, ok := parseUUIDOrBadRequest(writer, chi.URLParam(request, "id"), "id")
	if !ok {
		return
	}
	userID, err := util.ParseUUID(request.Header.Get("X-User-ID"))
	if err != nil {
		writeError(writer, http.StatusForbidden, "a card answer requires the request's human in the web app")
		return
	}
	var input decisionCardAnswerInput
	if err := decodeCardAnswer(writer, request, &input); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid request body")
		return
	}
	var result decisionRecordResult
	for attempt := 0; ; attempt++ {
		result, err = handler.answerDecisionRequestTx(request, workspaceUUID, requestID, userID, input)
		if err == nil || !decisiontx.IsRetryable(err) || attempt == 1 {
			break
		}
	}
	if err != nil {
		handler.markSuspectAfterRefusal(request.Context(), err)
		writeDecisionError(writer, err, "decision answer")
		return
	}
	actorID := uuidToString(userID)
	response := commentToResponse(result.Comment, nil, nil)
	response.DecisionCommentFields = handler.decisionCommentFields(request.Context(), workspaceUUID, []db.Comment{result.Comment}, pgtype.UUID{})[response.ID]
	handler.publish(protocol.EventCommentCreated, workspaceID, "member", actorID, map[string]any{"comment": response})
	handler.TaskService.PublishThreadUnresolvedOnReply(result.ClearedComments, workspaceID, "member", actorID)
	handler.publishDecisionAnswerUpdated(workspaceID, "member", actorID, result.Answer.ID, result.Request.IssueID, decisionAnswerState(result.Answer.WokenAt, result.Answer.DisclaimedAt))
	for _, message := range []db.ChatMessage{result.AnswerMessage, result.Message} {
		handler.publishChatFor(protocol.EventChatMessage, workspaceID, "member", actorID, uuidToString(result.Request.HumanUserID), uuidToString(message.ChatSessionID), protocol.ChatMessagePayload{
			MessageKind:   message.MessageKind,
			ChatSessionID: uuidToString(message.ChatSessionID), MessageID: uuidToString(message.ID), Role: message.Role, Content: message.Content, CreatedAt: timestampToString(message.CreatedAt),
		})
	}
	handler.publishCoveredCards(request.Context(), workspaceUUID, workspaceID, actorID, result.Covered)
	writeJSON(writer, http.StatusCreated, response)
}

func decodeCardAnswer(writer http.ResponseWriter, request *http.Request, input *decisionCardAnswerInput) error {
	return json.NewDecoder(http.MaxBytesReader(writer, request.Body, 2*maxDecisionCardTextBytes)).Decode(input)
}

func (handler *Handler) answerDecisionRequestTx(request *http.Request, workspaceID, requestID, userID pgtype.UUID, input decisionCardAnswerInput) (decisionRecordResult, error) {
	ctx := request.Context()
	empty := decisionRecordResult{}
	located, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: workspaceID, ID: requestID})
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, decisionIntentRefusal{http.StatusNotFound, "decision request not found"}
	}
	if err != nil {
		return empty, err
	}
	if hidden, err := handler.decisionRequestInHiddenProject(request, uuidToString(workspaceID), located); err != nil {
		return empty, err
	} else if hidden {
		return empty, decisionIntentRefusal{http.StatusNotFound, "decision request not found"}
	}
	if err := refuseDeadAnswer(located, userID, input, time.Now()); err != nil {
		return empty, err
	}
	if input.Option != "" && located.AskJson == nil && located.Kind != "action" {
		return empty, decisionIntentRefusal{http.StatusBadRequest, "this request has no options to click; type an answer"}
	}
	content, quote, label, err := cardAnswerText(located, input)
	if err != nil {
		return empty, err
	}
	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)
	// First lock of the transaction, so recovery (which holds the user row
	// FOR UPDATE) is ordered before or after the whole answer, never inside it.
	if err := holdCurrentSession(ctx, transaction, queries, userID, request.Header.Get(auth.SessionGenerationHeader)); errors.Is(err, errSessionRevoked) {
		return empty, decisionIntentRefusal{http.StatusUnauthorized, "session revoked"}
	} else if err != nil {
		return empty, err
	}
	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, workspaceID); err != nil {
		return empty, err
	}
	if _, err := queries.LockDecisionSession(ctx, db.LockDecisionSessionParams{WorkspaceID: workspaceID, ID: located.ChatSessionID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, decisionIntentRefusal{http.StatusNotFound, "decision lane not found"}
	} else if err != nil {
		return empty, err
	}
	root, err := commentguard.LockThreadForReplyAndLoadRoot(ctx, queries, workspaceID, located.IssueCommentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}
	if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: workspaceID, ID: located.IssueID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, decisionIntentRefusal{http.StatusNotFound, "decision issue not found"}
	} else if err != nil {
		return empty, err
	}
	issue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: workspaceID, ID: located.IssueID})
	if err != nil {
		return empty, err
	}
	decision, err := queries.LockDecisionRequest(ctx, db.LockDecisionRequestParams{WorkspaceID: workspaceID, ID: requestID})
	if err != nil {
		return empty, err
	}
	if decision.ChatSessionID != located.ChatSessionID || decision.HumanUserID != userID || decision.IssueCommentID != located.IssueCommentID {
		return empty, decisionIntentRefusal{http.StatusConflict, "decision context changed; retry"}
	}
	if err := refuseDeadAnswer(decision, userID, input, time.Now()); err != nil {
		return empty, err
	}
	if decision.Origin != "asked" {
		return empty, decisionIntentRefusal{http.StatusConflict, "this request cannot accept another answer"}
	}
	category, err := issuestatus.CategoryWithError(ctx, queries, workspaceID, issue.Status)
	if err != nil {
		return empty, err
	}
	if category == issuestatus.CategoryDone || category == issuestatus.CategoryClosed {
		return empty, decisionIntentRefusal{http.StatusConflict, "the issue is closed"}
	}
	session, err := queries.GetChatSessionInWorkspace(ctx, db.GetChatSessionInWorkspaceParams{WorkspaceID: workspaceID, ID: decision.ChatSessionID})
	if err != nil {
		return empty, err
	}
	if session.CreatorID != userID || session.ChannelOriginAt.Valid || session.IsAgentIntro {
		return empty, decisionIntentRefusal{http.StatusConflict, "the decision lane is not available"}
	}
	// The answer is recorded in the view the person answered from. The card's own
	// lane may be archived: its history stays read-only, and an active plain DM of
	// the same person, named by the request, records the answer instead.
	cardSession := session
	if input.ViewSessionID == "" && session.Status != "active" {
		return empty, decisionIntentRefusal{http.StatusConflict, "the decision lane is not available"}
	}
	if input.ViewSessionID != "" {
		viewID, err := util.ParseUUID(input.ViewSessionID)
		if err != nil {
			return empty, decisionIntentRefusal{http.StatusBadRequest, "view_session_id must name a decision lane"}
		}
		if viewID != session.ID || session.Status != "active" {
			if session, err = lockAnswerView(ctx, queries, workspaceID, userID, viewID); err != nil {
				return empty, err
			}
		}
	}
	workspace, err := queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return empty, err
	}
	if len(decision.CoversRequestIds) > 0 && input.Option != "" && input.CoversAck != batchCoverAck(decision, input.Option) {
		return empty, errCoversAckRequired
	}
	if err := refuseGatedAnswerWhileRecovering(ctx, queries, workspace, decision, userID); err != nil {
		return empty, err
	}
	if err := handler.verifyGatedAnswer(ctx, queries, workspace, decision, userID, request.Header.Get("X-Session-ID"), input); err != nil {
		return empty, err
	}
	effectiveAt, err := queries.DecisionCardEffectiveAt(ctx, db.DecisionCardEffectiveAtParams{WorkspaceID: workspaceID, ID: decision.ID})
	if err != nil {
		return empty, err
	}
	var undoUntil pgtype.Timestamptz
	if grace := decisionUndoGrace(workspace.Settings); grace > 0 && decision.Kind != "action" {
		undoStart := time.Now()
		if decision.EscalationClass == "product_direction" {
			undoStart = effectiveAt.Time
		}
		undoUntil = pgtype.Timestamptz{Time: undoStart.Add(grace), Valid: true}
		if undoUntil.Time.After(effectiveAt.Time) {
			effectiveAt = undoUntil
		}
	}
	// A task-less user row: the card answer is the human's own message in the
	// DM, so the answer's source rules and the delivery lock hold unchanged.
	answerMessage, err := queries.CreateChatMessage(ctx, db.CreateChatMessageParams{ID: dbid.NewV7(), ChatSessionID: session.ID, Role: "user", Content: content, MessageKind: pgtype.Text{String: "message", Valid: true}, SentVia: pgtype.Text{String: "interactive_jwt", Valid: true}})
	if err != nil {
		return empty, err
	}
	commentID := dbid.NewV7()
	chosen, err := cardOptionIndex(decision, input)
	if err != nil {
		return empty, err
	}
	answer, err := queries.CreateDecisionAnswer(ctx, db.CreateDecisionAnswerParams{DecisionRequestID: decision.ID, AnsweredByUserID: userID, AnswerSource: pgtype.Text{String: "card", Valid: true}, SourceChatSessionID: session.ID, ChatMessageIds: []pgtype.UUID{answerMessage.ID}, ContentSnapshot: content, EffectiveAt: effectiveAt, IssueCommentID: commentID, WakeAt: effectiveAt, ChosenOptionIndex: chosen, ReplyText: pgtype.Text{String: strings.TrimSpace(input.Text), Valid: true}, AnsweredLabel: pgtype.Text{String: label, Valid: label != ""}, UndoUntil: undoUntil})
	if err != nil {
		return empty, err
	}
	var cleared []db.Comment
	if root != nil {
		cleared, err = queries.ClearThreadResolutionForReply(ctx, db.ClearThreadResolutionForReplyParams{ThreadRootID: root.ID, IssueID: issue.ID, WorkspaceID: workspaceID})
		if err != nil {
			return empty, err
		}
	}
	card := fmt.Sprintf("Answered on the decision card: [open the card](/%s/chat?session=%s&message=%s)", workspace.Slug, uuidToString(cardSession.ID), uuidToString(decision.PingMessageID))
	comment, err := queries.CreateComment(ctx, db.CreateCommentParams{ID: commentID, IssueID: issue.ID, WorkspaceID: workspaceID, AuthorType: "agent", AuthorID: decision.AskingAgentID, ParentID: decision.IssueCommentID, Content: blockQuote(quote) + "\n\n" + card, Type: "comment", DecisionAnswerID: answer.ID, DecisionCommentKind: pgtype.Text{String: "quote", Valid: true}})
	if err != nil {
		return empty, err
	}
	note := fmt.Sprintf("Decision recorded for [%s-%d](mention://issue/%s).\nClass: %s.\n%s", workspace.IssuePrefix, issue.Number, uuidToString(issue.ID), decision.EscalationClass, util.OpenIssueFooter(fmt.Sprintf("%s-%d", workspace.IssuePrefix, issue.Number), uuidToString(issue.ID)))
	message, err := queries.CreateChatMessage(ctx, db.CreateChatMessageParams{ID: dbid.NewV7(), ChatSessionID: session.ID, Role: "assistant", Content: note, MessageKind: pgtype.Text{String: "decision_reference", Valid: true}, SentVia: pgtype.Text{String: "interactive_jwt", Valid: true}, DecisionAnswerID: answer.ID})
	if err != nil {
		return empty, err
	}
	if err := queries.TouchChatSession(ctx, session.ID); err != nil {
		return empty, err
	}
	decision, err = handler.markDecisionRequestAnswered(ctx, queries, decision, answer)
	if err != nil {
		return empty, err
	}
	if _, err := queries.MarkInboxReadByDecisionRequest(ctx, db.MarkInboxReadByDecisionRequestParams{WorkspaceID: workspaceID, DecisionRequestID: uuidToString(decision.ID)}); err != nil {
		return empty, err
	}
	covered, err := handler.answerCoveredCards(ctx, queries, workspace, decision, input, content, undoUntil)
	if err != nil {
		return empty, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return empty, err
	}
	handler.DecisionWorker.Notify()
	handler.loopBackDecisionAnswer(ctx, decision, answer, userID)
	return decisionRecordResult{Request: decision, Answer: answer, Comment: comment.Comment(), Message: message, AnswerMessage: answerMessage, ClearedComments: cleared, Covered: covered}, nil
}

// Labels of a kind=action answer (CHE-2394 P5). The card offers Done and Can't
// do; free text alone is "replied". None of them verifies completion.
const (
	actionAnswerDone   = "done"
	actionAnswerCantDo = "cant_do"
	actionAnswerReply  = "replied"
)

// actionAnswerWords maps the two card buttons to the words the answer shows.
var actionAnswerWords = map[string]string{actionAnswerDone: "Done", actionAnswerCantDo: "Can't do"}

// cardAnswerText is the answer snapshot, the issue quote text and the answer
// label for one card answer. A kind=action request takes done, cant_do or text.
func cardAnswerText(decision db.DecisionRequest, input decisionCardAnswerInput) (content, quote, label string, err error) {
	if decision.Kind != "action" {
		content, err = cardAnswerContent(decision, input)
		return content, cardAnswerQuoteText(input), "", err
	}
	text := strings.TrimSpace(input.Text)
	if len(text) > maxDecisionCardTextBytes {
		return "", "", "", decisionIntentRefusal{http.StatusBadRequest, "answer text is too long"}
	}
	words, ok := actionAnswerWords[input.Option]
	switch {
	case input.Option != "" && !ok:
		return "", "", "", decisionIntentRefusal{http.StatusBadRequest, "an action card is answered with done, cant_do or text"}
	case ok && text != "":
		return words + "\n\n" + text, words + "\n\nNote: " + text, input.Option, nil
	case ok:
		return words, words, input.Option, nil
	case text != "":
		return text, text, actionAnswerReply, nil
	}
	return "", "", "", decisionIntentRefusal{http.StatusBadRequest, "an answer needs done, cant_do or text"}
}

// cardAnswerContent joins the chosen option label and the free text into the
// one snapshot the answer, the DM row and the issue quote all carry.
func cardAnswerContent(decision db.DecisionRequest, input decisionCardAnswerInput) (string, error) {
	text := strings.TrimSpace(input.Text)
	if len(text) > maxDecisionCardTextBytes {
		return "", decisionIntentRefusal{http.StatusBadRequest, "answer text is too long"}
	}
	var options []decisiontx.AskOption
	if err := json.Unmarshal(decision.Options, &options); err != nil {
		return "", err
	}
	if input.Option != "" && !slices.ContainsFunc(options, func(option decisiontx.AskOption) bool { return option.Label == input.Option }) {
		return "", decisionIntentRefusal{http.StatusBadRequest, "option is not on this card"}
	}
	switch {
	case input.Option != "" && text != "":
		return input.Option + "\n\n" + text, nil
	case input.Option != "":
		return input.Option, nil
	case text != "":
		return text, nil
	}
	return "", decisionIntentRefusal{http.StatusBadRequest, "an answer needs an option or text"}
}

// cardAnswerQuoteText is the text the issue quote carries. It labels the choice
// and the note, so a later reader cannot take the note for a second option. The
// DM row and the answer snapshot stay the bare label, which approval matching
// relies on (answerIsApproval).
func cardAnswerQuoteText(input decisionCardAnswerInput) string {
	text := strings.TrimSpace(input.Text)
	switch {
	case input.Option != "" && text != "":
		return "Chose: " + input.Option + "\n\nNote: " + text
	case input.Option != "":
		return "Chose: " + input.Option
	}
	return text
}

// cardOptionIndex is the 0-based position of the chosen option on the card, or
// NULL for a text-only answer.
func cardOptionIndex(decision db.DecisionRequest, input decisionCardAnswerInput) (pgtype.Int4, error) {
	if input.Option == "" || decision.Kind == "action" {
		return pgtype.Int4{}, nil
	}
	var options []decisiontx.AskOption
	if err := json.Unmarshal(decision.Options, &options); err != nil {
		return pgtype.Int4{}, err
	}
	index := slices.IndexFunc(options, func(option decisiontx.AskOption) bool { return option.Label == input.Option })
	return pgtype.Int4{Int32: int32(index), Valid: index >= 0}, nil
}

// lockAnswerView returns the active DM a mirrored card was answered from: the
// answering person's own plain DM, whichever agent it is with (CHE-3473 D3 routes
// a decision to a fitting member DM).
func lockAnswerView(ctx context.Context, queries *db.Queries, workspaceID, userID, viewID pgtype.UUID) (db.ChatSession, error) {
	unavailable := decisionIntentRefusal{http.StatusConflict, "the decision lane is not available"}
	if _, err := queries.LockDecisionSession(ctx, db.LockDecisionSessionParams{WorkspaceID: workspaceID, ID: viewID}); errors.Is(err, pgx.ErrNoRows) {
		return db.ChatSession{}, unavailable
	} else if err != nil {
		return db.ChatSession{}, err
	}
	view, err := queries.GetChatSessionInWorkspace(ctx, db.GetChatSessionInWorkspaceParams{WorkspaceID: workspaceID, ID: viewID})
	if err != nil {
		return db.ChatSession{}, err
	}
	if view.CreatorID != userID || view.Status != "active" || view.ChannelOriginAt.Valid || view.IsAgentIntro {
		return db.ChatSession{}, unavailable
	}
	if _, err := queries.GetChannelChatSessionBindingBySessionAny(ctx, view.ID); err == nil {
		return db.ChatSession{}, unavailable
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return db.ChatSession{}, err
	}
	return view, nil
}

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/commentguard"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type jevAnswerInput struct {
	Option     string  `json:"option"`
	Confidence float64 `json:"confidence"`
}

// DecisionJevAnswerScope is the PAT scope that lets the recurring decider job
// settle a reversible card without an agent task. It opens
// POST /api/decisions/{id}/jev-answer and no other route, and only for a
// workspace owner's token. Every Jev gate still applies (jevAnswerRefusal).
const DecisionJevAnswerScope = "decisions:jev_answer"

// JevAnswerDecisionRequest settles an open reversible decision card on behalf
// of the workspace's registered decider agent in live mode.
func (handler *Handler) JevAnswerDecisionRequest(writer http.ResponseWriter, request *http.Request) {
	var workspaceID string
	var agentUUID, taskUUID pgtype.UUID
	viaPAT := false
	switch request.Header.Get("X-Actor-Source") {
	case "task_token":
		workspaceID = handler.resolveWorkspaceID(request)
		if _, ok := handler.requireWorkspaceMember(writer, request, workspaceID, "workspace not found"); !ok {
			return
		}
		var err error
		agentUUID, err = util.ParseUUID(request.Header.Get("X-Agent-ID"))
		if err != nil {
			writeDecisionError(writer, permanentJevRefusal(http.StatusForbidden, "jev-answer requires an agent task token"), "jev decision answer")
			return
		}
		if rawTask := strings.TrimSpace(request.Header.Get("X-Task-ID")); rawTask != "" {
			taskUUID, err = util.ParseUUID(rawTask)
			if err != nil {
				writeDecisionError(writer, permanentJevRefusal(http.StatusForbidden, "invalid task id"), "jev decision answer")
				return
			}
		}
	case "pat":
		// The recurring decider job has no agent task. It calls with a PAT that
		// carries only DecisionJevAnswerScope and belongs to the workspace owner.
		// The acting agent is never read from the request: it is the agent the
		// owner registered in the workspace settings (see jevAnswerDecisionRequestTx).
		if !handler.patCarriesScope(request, DecisionJevAnswerScope) {
			writeDecisionError(writer, permanentJevRefusal(http.StatusForbidden, "jev-answer requires an agent task token or a "+DecisionJevAnswerScope+" PAT"), "jev decision answer")
			return
		}
		workspaceID = ctxWorkspaceID(request.Context())
		member, err := handler.getWorkspaceMember(request.Context(), request.Header.Get("X-User-ID"), workspaceID)
		if err != nil || !roleAllowed(member.Role, "owner") {
			writeDecisionError(writer, permanentJevRefusal(http.StatusForbidden, "the "+DecisionJevAnswerScope+" PAT must belong to a workspace owner"), "jev decision answer")
			return
		}
		viaPAT = true
	default:
		writeDecisionError(writer, permanentJevRefusal(http.StatusForbidden, "jev-answer requires an agent task token or a "+DecisionJevAnswerScope+" PAT"), "jev decision answer")
		return
	}
	workspaceUUID, ok := parseUUIDOrBadRequest(writer, workspaceID, "workspace_id")
	if !ok {
		return
	}
	requestID, err := util.ParseUUID(chi.URLParam(request, "id"))
	if err != nil {
		writeDecisionError(writer, permanentJevRefusal(http.StatusBadRequest, "invalid decision request id"), "jev decision answer")
		return
	}
	var input jevAnswerInput
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 2*maxDecisionCardTextBytes)).Decode(&input); err != nil {
		writeDecisionError(writer, permanentJevRefusal(http.StatusBadRequest, "invalid request body"), "jev decision answer")
		return
	}
	var result decisionRecordResult
	for attempt := 0; ; attempt++ {
		result, err = handler.jevAnswerDecisionRequestTx(request, workspaceUUID, requestID, agentUUID, taskUUID, viaPAT, input)
		if err == nil || !decisiontx.IsRetryable(err) || attempt == 1 {
			break
		}
	}
	if err != nil {
		writeDecisionError(writer, err, "jev decision answer")
		return
	}
	actorID := uuidToString(result.Comment.AuthorID)
	if viaPAT {
		slog.Info("jev answer via service PAT", "workspace_id", workspaceID, "decision_request_id", uuidToString(requestID), "agent_id", actorID, "user_id", request.Header.Get("X-User-ID"))
	}
	response := commentToResponse(result.Comment, nil, nil)
	response.DecisionCommentFields = handler.decisionCommentFields(request.Context(), workspaceUUID, []db.Comment{result.Comment}, pgtype.UUID{})[response.ID]
	handler.publish(protocol.EventCommentCreated, workspaceID, "agent", actorID, map[string]any{"comment": response})
	handler.TaskService.PublishThreadUnresolvedOnReply(result.ClearedComments, workspaceID, "agent", actorID)
	handler.publishDecisionAnswerUpdated(workspaceID, "agent", actorID, result.Answer.ID, result.Request.IssueID, decisionAnswerState(result.Answer.WokenAt, result.Answer.DisclaimedAt))
	if result.Message.ID.Valid {
		handler.publishChatFor(protocol.EventChatMessage, workspaceID, "agent", actorID, uuidToString(result.Request.HumanUserID), uuidToString(result.Message.ChatSessionID), protocol.ChatMessagePayload{
			MessageKind:   result.Message.MessageKind,
			ChatSessionID: uuidToString(result.Message.ChatSessionID),
			MessageID:     uuidToString(result.Message.ID),
			Role:          result.Message.Role,
			Content:       result.Message.Content,
			CreatedAt:     timestampToString(result.Message.CreatedAt),
		})
	}
	writeJSON(writer, http.StatusCreated, response)
}

func (handler *Handler) jevAnswerDecisionRequestTx(request *http.Request, workspaceID, requestID, agentID, taskID pgtype.UUID, viaPAT bool, input jevAnswerInput) (decisionRecordResult, error) {
	ctx := request.Context()
	empty := decisionRecordResult{}
	located, err := handler.Queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: workspaceID, ID: requestID})
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, permanentJevRefusal(http.StatusNotFound, "decision request not found")
	}
	if err != nil {
		return empty, err
	}
	if hidden, err := handler.decisionRequestInHiddenProject(request, uuidToString(workspaceID), located); err != nil {
		return empty, err
	} else if hidden {
		return empty, permanentJevRefusal(http.StatusNotFound, "decision request not found")
	}
	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)
	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, workspaceID); err != nil {
		return empty, err
	}
	if _, err := queries.LockDecisionSession(ctx, db.LockDecisionSessionParams{WorkspaceID: workspaceID, ID: located.ChatSessionID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, permanentJevRefusal(http.StatusNotFound, "decision lane not found")
	} else if err != nil {
		return empty, err
	}
	root, err := commentguard.LockThreadForReplyAndLoadRoot(ctx, queries, workspaceID, located.IssueCommentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}
	if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: workspaceID, ID: located.IssueID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, permanentJevRefusal(http.StatusNotFound, "decision issue not found")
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
	if decision.ChatSessionID != located.ChatSessionID || decision.IssueCommentID != located.IssueCommentID {
		return empty, decisionIntentRefusal{http.StatusConflict, "decision context changed; retry"}
	}
	workspace, err := queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return empty, err
	}
	category, err := issuestatus.CategoryWithError(ctx, queries, workspaceID, issue.Status)
	if err != nil {
		return empty, err
	}
	hasJev, err := queries.HasJevDecisionAnswer(ctx, decision.ID)
	if err != nil {
		return empty, err
	}
	options, err := jevDecisionOptionLabels(decision)
	if err != nil {
		return empty, err
	}
	regAgentID, mode, enabled, stopped := parseWorkspaceJevSettings(workspace.Settings)
	if viaPAT {
		// A service PAT acts as the registered agent and as nobody else. The agent
		// must still exist in this workspace and not be archived.
		registered, err := util.ParseUUID(regAgentID)
		if err != nil {
			return empty, permanentJevRefusal(http.StatusForbidden, "caller is not the registered decider agent")
		}
		agent, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: registered, WorkspaceID: workspaceID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
			return empty, permanentJevRefusal(http.StatusForbidden, "caller is not the registered decider agent")
		}
		if err != nil {
			return empty, err
		}
		agentID = registered
	}
	facts := jevAnswerFacts{
		CallerAgentID:        uuidToString(agentID),
		RegisteredAgentID:    regAgentID,
		Mode:                 mode,
		DecisionsEnabled:     enabled,
		DecisionsStopped:     stopped,
		AlreadyAnsweredByJev: hasJev,
		Status:               decision.Status,
		Origin:               decision.Origin,
		Kind:                 decision.Kind,
		EscalationClass:      decision.EscalationClass,
		IssueClosed:          category == issuestatus.CategoryDone || category == issuestatus.CategoryClosed,
		Expired:              decision.ExpiresAt.Valid && !decision.ExpiresAt.Time.After(time.Now()),
		Options:              options,
		Option:               input.Option,
		Confidence:           input.Confidence,
	}
	if err := jevAnswerRefusal(facts); err != nil {
		return empty, err
	}
	chosenIdx := slices.Index(options, input.Option)
	chosen := pgtype.Int4{Int32: int32(chosenIdx), Valid: chosenIdx >= 0}
	effectiveAt, err := queries.DecisionCardEffectiveAt(ctx, db.DecisionCardEffectiveAtParams{WorkspaceID: workspaceID, ID: decision.ID})
	if err != nil {
		return empty, err
	}
	var undoUntil pgtype.Timestamptz
	if grace := decisionUndoGrace(workspace.Settings); grace > 0 {
		undoStart := time.Now()
		undoUntil = pgtype.Timestamptz{Time: undoStart.Add(grace), Valid: true}
		if undoUntil.Time.After(effectiveAt.Time) {
			effectiveAt = undoUntil
		}
	}
	commentID := dbid.NewV7()
	answer, err := queries.CreateDecisionAnswer(ctx, db.CreateDecisionAnswerParams{
		DecisionRequestID: decision.ID,
		AnsweredByTaskID:  taskID,
		AnswerSource:      pgtype.Text{String: "jev", Valid: true},
		ChatMessageIds:    []pgtype.UUID{},
		ContentSnapshot:   input.Option,
		EffectiveAt:       effectiveAt,
		IssueCommentID:    commentID,
		WakeAt:            effectiveAt,
		ChosenOptionIndex: chosen,
		ReplyText:         pgtype.Text{String: "", Valid: true},
		UndoUntil:         undoUntil,
		JevConfidence:     pgtype.Float8{Float64: input.Confidence, Valid: true},
	})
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
	confStr := strconv.FormatFloat(input.Confidence, 'f', -1, 64)
	quote := fmt.Sprintf("Chose: %s (%s, confidence %s)", input.Option, agentDecisionDeciderJev, confStr)
	card := fmt.Sprintf("Settled by %s on the decision card: [open the card](/%s/chat?session=%s&message=%s)", agentDecisionDeciderJev, workspace.Slug, uuidToString(decision.ChatSessionID), uuidToString(decision.PingMessageID))
	comment, err := queries.CreateComment(ctx, db.CreateCommentParams{
		ID:                  commentID,
		IssueID:             issue.ID,
		WorkspaceID:         workspaceID,
		AuthorType:          "agent",
		AuthorID:            agentID,
		SourceTaskID:        taskID,
		ParentID:            decision.IssueCommentID,
		Content:             blockQuote(quote) + "\n\n" + card,
		Type:                "comment",
		DecisionAnswerID:    answer.ID,
		DecisionCommentKind: pgtype.Text{String: "quote", Valid: true},
	})
	if err != nil {
		return empty, err
	}
	note := fmt.Sprintf("Decision settled by %s for [%s-%d](mention://issue/%s).\nClass: %s.\n%s", agentDecisionDeciderJev, workspace.IssuePrefix, issue.Number, uuidToString(issue.ID), decision.EscalationClass, util.OpenIssueFooter(fmt.Sprintf("%s-%d", workspace.IssuePrefix, issue.Number), uuidToString(issue.ID)))
	sentVia := "task_token"
	if viaPAT {
		sentVia = "pat"
	}
	message, err := queries.CreateChatMessage(ctx, db.CreateChatMessageParams{
		ID:               dbid.NewV7(),
		ChatSessionID:    decision.ChatSessionID,
		Role:             "assistant",
		Content:          note,
		MessageKind:      pgtype.Text{String: "decision_reference", Valid: true},
		SentVia:          pgtype.Text{String: sentVia, Valid: true},
		DecisionAnswerID: answer.ID,
	})
	if err != nil {
		return empty, err
	}
	if err := queries.TouchChatSession(ctx, decision.ChatSessionID); err != nil {
		return empty, err
	}
	decision, err = handler.markDecisionRequestAnswered(ctx, queries, decision, answer)
	if err != nil {
		return empty, err
	}
	if _, err := queries.MarkInboxReadByDecisionRequest(ctx, db.MarkInboxReadByDecisionRequestParams{WorkspaceID: workspaceID, DecisionRequestID: uuidToString(decision.ID)}); err != nil {
		return empty, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return empty, err
	}
	handler.DecisionWorker.Notify()
	return decisionRecordResult{Request: decision, Answer: answer, Comment: comment.Comment(), Message: message, ClearedComments: cleared}, nil
}

func parseWorkspaceJevSettings(settings []byte) (agentID, mode string, enabled, stopped bool) {
	var parsed struct {
		Enabled bool            `json:"agent_decisions_enabled"`
		Stopped json.RawMessage `json:"agent_decisions_stopped"`
		Jev     struct {
			AgentID string `json:"agent_id"`
			Mode    string `json:"mode"`
		} `json:"agent_decisions_jev"`
	}
	_ = json.Unmarshal(settings, &parsed)
	return parsed.Jev.AgentID, parsed.Jev.Mode, parsed.Enabled, len(parsed.Stopped) > 0 && string(parsed.Stopped) != "null"
}

func jevDecisionOptionLabels(decision db.DecisionRequest) ([]string, error) {
	var options []decisiontx.AskOption
	if len(decision.Options) > 0 {
		if err := json.Unmarshal(decision.Options, &options); err != nil {
			return nil, err
		}
	}
	if len(options) == 0 && len(decision.AskJson) > 0 {
		var ask struct {
			Options []decisiontx.AskOption `json:"options"`
		}
		if err := json.Unmarshal(decision.AskJson, &ask); err == nil {
			options = ask.Options
		}
	}
	labels := make([]string, 0, len(options))
	for _, opt := range options {
		labels = append(labels, opt.Label)
	}
	return labels, nil
}

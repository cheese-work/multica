package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/commentguard"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type decisionSupersedeResult struct {
	decisionRequestResult
	PreviousIssue    db.Issue
	UnparkedIssue    db.Issue
	UnparkedActivity *db.ActivityLog
}

// SupersedeDecision closes an open duplicate decision request by linking it to
// an already-answered decision request of the same or higher escalation class
// answered by the same target human in the same workspace (CHE-11088).
func (handler *Handler) SupersedeDecision(writer http.ResponseWriter, request *http.Request) {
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
	var input struct {
		ByDecisionID string `json:"by_decision_id"`
		Reason       string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, maxCommentContentBytes)).Decode(&input); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid supersede request")
		return
	}
	byDecisionID, ok := parseUUIDOrBadRequest(writer, input.ByDecisionID, "by_decision_id")
	if !ok {
		return
	}
	if strings.TrimSpace(input.Reason) == "" || len(input.Reason) > 2000 {
		writeError(writer, http.StatusBadRequest, "reason must contain 1 to 2000 bytes of nonblank text")
		return
	}
	if requestID == byDecisionID {
		writeError(writer, http.StatusConflict, "a decision request cannot supersede itself")
		return
	}
	stored, err := handler.Queries.GetDecisionRequest(request.Context(), db.GetDecisionRequestParams{WorkspaceID: workspaceUUID, ID: requestID})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(writer, http.StatusNotFound, "decision request not found")
		return
	}
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to read decision request")
		return
	}
	if _, ok := handler.loadDecisionIssueForUser(writer, request, workspaceUUID, stored, "decision request not found"); !ok {
		return
	}
	byStored, err := handler.Queries.GetDecisionRequest(request.Context(), db.GetDecisionRequestParams{WorkspaceID: workspaceUUID, ID: byDecisionID})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(writer, http.StatusNotFound, "superseding decision request not found")
		return
	}
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to read superseding decision request")
		return
	}
	if _, ok := handler.loadDecisionIssueForUser(writer, request, workspaceUUID, byStored, "superseding decision request not found"); !ok {
		return
	}
	var result decisionSupersedeResult
	_, err = retryDecisionTx(request, func() (decisionRequestResult, error) {
		out, txErr := handler.supersedeDecisionRequestTx(request, stored, byStored, input.Reason)
		result = out
		return out.decisionRequestResult, txErr
	})
	if err != nil {
		writeDecisionError(writer, err, "decision supersede")
		return
	}
	if !result.Replayed {
		handler.publishDecisionSupersede(request.Context(), workspaceID, result)
	}
	writeJSON(writer, http.StatusOK, result.Request)
}

// decisionClassCanSupersede reports whether an attested answer on byClass may
// supersede an open ask on openClass. Distinct escalation domains never waive
// each other; any escalation class may supersede a reversible ask.
func decisionClassCanSupersede(byClass, openClass string) bool {
	if byClass == openClass {
		return true
	}
	if openClass == "reversible" {
		switch byClass {
		case "spend", "deploy", "publish", "irreversible", "product_direction":
			return true
		}
	}
	return false
}

func (handler *Handler) supersedeDecisionRequestTx(request *http.Request, located, byLocated db.DecisionRequest, reason string) (decisionSupersedeResult, error) {
	ctx := request.Context()
	empty := decisionSupersedeResult{}
	deny := decisionIntentRefusal{http.StatusForbidden, "only an authorized running task or the named human can supersede this ask"}
	if isServerDecision(located) {
		return empty, decisionIntentRefusal{http.StatusForbidden, "the platform opened this request; it cannot be superseded"}
	}
	var actorType string
	var actorID, taskID, userID pgtype.UUID
	var err error
	switch request.Header.Get("X-Actor-Source") {
	case "task_token":
		actorType = "agent"
		actorID, err = util.ParseUUID(request.Header.Get("X-Agent-ID"))
		if err != nil {
			return empty, deny
		}
		taskID, err = util.ParseUUID(request.Header.Get("X-Task-ID"))
		if err != nil {
			return empty, deny
		}
	case "interactive_jwt", "cli_jwt", "pat":
		actorType = "member"
		actorID, err = util.ParseUUID(request.Header.Get("X-User-ID"))
		if err != nil {
			return empty, deny
		}
		userID = actorID
		if userID != located.HumanUserID {
			return empty, deny
		}
	default:
		return empty, deny
	}

	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)

	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, located.WorkspaceID); err != nil {
		return empty, err
	}
	if _, err := queries.LockDecisionSession(ctx, db.LockDecisionSessionParams{WorkspaceID: located.WorkspaceID, ID: located.ChatSessionID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, decisionIntentRefusal{http.StatusNotFound, "decision lane not found"}
	} else if err != nil {
		return empty, err
	}
	root, err := commentguard.LockThreadForReplyAndLoadRoot(ctx, queries, located.WorkspaceID, located.IssueCommentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}
	// Lock issues in deterministic UUID order to prevent cross-issue deadlocks.
	for _, issueID := range orderedUUIDs(located.IssueID, byLocated.IssueID) {
		if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: located.WorkspaceID, ID: issueID}); err != nil {
			return empty, err
		}
	}
	if taskID.Valid {
		if _, err := queries.LockDecisionCallingTask(ctx, db.LockDecisionCallingTaskParams{WorkspaceID: located.WorkspaceID, ID: taskID}); err != nil {
			return empty, err
		}
		task, err := queries.GetAgentTask(ctx, taskID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (task.AgentID != actorID || task.Status != "running") {
			return empty, deny
		}
		if err != nil {
			return empty, err
		}
		allowed, err := taskCanSupersedeIssue(ctx, queries, located.WorkspaceID, located.IssueID, byLocated.IssueID, task)
		if err != nil {
			return empty, err
		}
		if !allowed {
			return empty, deny
		}
	}
	// Lock both decision requests in deterministic UUID order.
	for _, id := range orderedUUIDs(located.ID, byLocated.ID) {
		if _, err := queries.LockDecisionRequest(ctx, db.LockDecisionRequestParams{WorkspaceID: located.WorkspaceID, ID: id}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return empty, decisionIntentRefusal{http.StatusNotFound, "decision request not found"}
			}
			return empty, err
		}
	}
	current, err := queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: located.WorkspaceID, ID: located.ID})
	if err != nil {
		return empty, err
	}
	byCurrent, err := queries.GetDecisionRequest(ctx, db.GetDecisionRequestParams{WorkspaceID: located.WorkspaceID, ID: byLocated.ID})
	if err != nil {
		return empty, err
	}
	if current.IssueID != located.IssueID || current.ChatSessionID != located.ChatSessionID || current.HumanUserID != located.HumanUserID {
		return empty, decisionIntentRefusal{http.StatusConflict, "decision context changed; retry"}
	}
	if current.Status == "superseded" && current.SupersededByDecisionID == byCurrent.ID && current.SupersededReason == reason {
		return decisionSupersedeResult{decisionRequestResult: decisionRequestResult{Request: current, Replayed: true}}, nil
	}
	if current.Origin != "asked" || current.Status != "open" {
		return empty, decisionIntentRefusal{http.StatusConflict, "only an open unanswered ask can be superseded"}
	}
	if byCurrent.Status != "answered" {
		return empty, decisionIntentRefusal{http.StatusConflict, "superseding decision must be an already-answered request"}
	}
	byAnswer, err := queries.LockDecisionLiveAnswer(ctx, db.LockDecisionLiveAnswerParams{WorkspaceID: located.WorkspaceID, ID: byCurrent.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, decisionIntentRefusal{http.StatusConflict, "superseding decision has no live non-disclaimed answer"}
	}
	if err != nil {
		return empty, err
	}
	if byCurrent.HumanUserID != current.HumanUserID || !byAnswer.AnsweredByUserID.Valid || byAnswer.AnsweredByUserID != current.HumanUserID {
		return empty, decisionIntentRefusal{http.StatusForbidden, "superseding decision must be answered directly by the same target human"}
	}
	if !decisionClassCanSupersede(byCurrent.EscalationClass, current.EscalationClass) {
		return empty, decisionIntentRefusal{http.StatusForbidden, fmt.Sprintf("superseding decision class %q cannot supersede %q", byCurrent.EscalationClass, current.EscalationClass)}
	}
	if _, err := queries.GetDecisionActionByRequest(ctx, db.GetDecisionActionByRequestParams{DecisionRequestID: current.ID, WorkspaceID: current.WorkspaceID}); err == nil {
		return empty, decisionIntentRefusal{http.StatusConflict, "a decision with a privileged action cannot be superseded by another card; approve, reject or withdraw it"}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}

	parentID := pgtype.UUID{}
	if root != nil {
		parentID = current.IssueCommentID
	}
	auditNote := fmt.Sprintf("Decision superseded by decision %s (answer %s): %s", uuidToString(byCurrent.ID), uuidToString(byAnswer.ID), reason)
	commentRow, err := queries.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), WorkspaceID: current.WorkspaceID, IssueID: current.IssueID, ParentID: parentID,
		AuthorType: actorType, AuthorID: actorID, SourceTaskID: taskID, Type: "comment",
		Content: auditNote, DecisionRequestID: current.ID, DecisionCommentKind: pgtype.Text{String: "cancel", Valid: true},
	})
	if err != nil {
		return empty, err
	}
	comment := commentRow.Comment()
	current, err = queries.SupersedeOpenDecisionRequest(ctx, db.SupersedeOpenDecisionRequestParams{
		WorkspaceID: current.WorkspaceID, ID: current.ID, ByDecisionID: byCurrent.ID, ByAnswerID: byAnswer.ID,
		Reason: reason, TaskID: taskID, UserID: userID,
	})
	if err != nil {
		return empty, err
	}
	session, err := queries.GetChatSessionInWorkspace(ctx, db.GetChatSessionInWorkspaceParams{WorkspaceID: current.WorkspaceID, ID: current.ChatSessionID})
	if err != nil {
		return empty, err
	}
	var message db.ChatMessage
	if session.Status == "active" {
		message, err = queries.CreateChatMessage(ctx, db.CreateChatMessageParams{
			ID: dbid.NewV7(), ChatSessionID: session.ID, Role: "assistant",
			Content:     auditNote + "\n\nOriginal ask:\n" + current.Ask,
			MessageKind: pgtype.Text{String: protocol.ChatMessageKindDecisionCancelNotice, Valid: true},
			SentVia:     pgtype.Text{String: "task_token", Valid: true},
		})
		if err != nil {
			return empty, err
		}
		if err := queries.StampDecisionCancelMessageRequests(ctx, db.StampDecisionCancelMessageRequestsParams{ID: message.ID, ChatSessionID: session.ID, RequestIds: []pgtype.UUID{current.ID}}); err != nil {
			return empty, err
		}
		if err := queries.TouchChatSession(ctx, session.ID); err != nil {
			return empty, err
		}
	}
	var cleared []db.Comment
	if root != nil {
		cleared, err = queries.ClearThreadResolutionForReply(ctx, db.ClearThreadResolutionForReplyParams{ThreadRootID: root.ID, WorkspaceID: current.WorkspaceID, IssueID: current.IssueID})
		if err != nil {
			return empty, err
		}
	}
	if _, err := queries.MarkInboxReadByDecisionRequest(ctx, db.MarkInboxReadByDecisionRequestParams{WorkspaceID: current.WorkspaceID, DecisionRequestID: uuidToString(current.ID)}); err != nil {
		return empty, err
	}

	// Clear need_decision wait state if no other open decision request remains on the issue.
	openIssue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: current.WorkspaceID, ID: current.IssueID})
	if err != nil {
		return empty, err
	}
	previousIssue := openIssue
	unparkedIssue, unparkedActivity, err := clearNeedDecisionAfterSupersede(ctx, queries, openIssue)
	if err != nil {
		return empty, err
	}

	// Fire any decision-bound wakeup waiting on this superseded request using
	// the exact live attested answer_id (never fabricating a decision_answer row).
	if err := captureDecisionSupersededWakeup(ctx, transaction, current.IssueID, current.ID, current.WorkspaceID, comment.ID); err != nil {
		return empty, err
	}

	if err := transaction.Commit(ctx); err != nil {
		return empty, err
	}
	handler.DecisionWorker.Notify()
	return decisionSupersedeResult{
		decisionRequestResult: decisionRequestResult{Request: current, Comment: comment, Message: message, ClearedComments: cleared},
		PreviousIssue:         previousIssue,
		UnparkedIssue:         unparkedIssue,
		UnparkedActivity:      unparkedActivity,
	}, nil
}

// clearNeedDecisionAfterSupersede restores a parked issue or leaves a manually
// set need_decision issue when no other open decision card remains.
func clearNeedDecisionAfterSupersede(ctx context.Context, queries *db.Queries, issue db.Issue) (db.Issue, *db.ActivityLog, error) {
	_, parkErr := queries.GetIssueDecisionPark(ctx, db.GetIssueDecisionParkParams{IssueID: issue.ID, WorkspaceID: issue.WorkspaceID})
	hasPark := parkErr == nil
	if parkErr != nil && !errors.Is(parkErr, pgx.ErrNoRows) {
		return issue, nil, parkErr
	}
	restored, recorded, err := unparkIssueAfterDecision(ctx, queries, issue, nil)
	if err != nil {
		return issue, nil, err
	}
	hasOpen, err := queries.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
	if err != nil {
		return restored, recorded, err
	}
	if hasOpen {
		return restored, recorded, nil
	}
	// If a park row exists and unparkIssueAfterDecision kept the park (for example,
	// because another answered request has not been delivered yet), preserve it.
	if hasPark && recorded == nil {
		return restored, nil, nil
	}
	// If the issue was placed in need_decision without a park row, exit need_decision
	// to in_progress when the workflow supports it.
	if !hasPark {
		restored, recorded, err = exitUnparkedNeedDecision(ctx, queries, restored, recorded)
		if err != nil {
			return restored, recorded, err
		}
	}
	for _, key := range decisionWaitKeys {
		if _, err := queries.DeleteIssueMetadataKey(ctx, db.DeleteIssueMetadataKeyParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID, Key: key}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return restored, recorded, err
		}
	}
	return restored, recorded, nil
}

// captureDecisionSupersededWakeup fires event wakeups bound to requestID via
// its attested superseded_by_answer_id without fabricating a decision_answer row.
func captureDecisionSupersededWakeup(ctx context.Context, transaction pgx.Tx, issueID, requestID, workspaceID, commentID pgtype.UUID) error {
	_, err := transaction.Exec(ctx, `SELECT capture_issue_wakeup($1, 'comment.created', c.id::text, NULL, NULL,
		jsonb_build_object(
			'comment_id', c.id,
			'author_type', c.author_type,
			'author_id', c.author_id,
			'actor_type', 'member',
			'actor_id', r.human_user_id,
			'decision_answer_id', r.superseded_by_answer_id,
			'superseded_by_decision_id', r.superseded_by_decision_id,
			'superseded_decision_id', r.id
		))
		FROM decision_request r
		JOIN decision_answer a ON a.id = r.superseded_by_answer_id
		JOIN comment c ON c.id = $4
		WHERE r.authority = 'human' AND r.id = $2 AND r.workspace_id = $3 AND r.issue_id = $1
		  AND r.status = 'superseded' AND a.disclaimed_at IS NULL
		  AND c.issue_id = $1 AND c.deleted_at IS NULL`, issueID, requestID, workspaceID, commentID)
	return err
}

func (handler *Handler) publishDecisionSupersede(ctx context.Context, workspaceID string, result decisionSupersedeResult) {
	actorType, actorID := result.Comment.AuthorType, uuidToString(result.Comment.AuthorID)
	handler.publish(protocol.EventCommentCreated, workspaceID, actorType, actorID, map[string]any{"comment": commentToResponse(result.Comment, nil, nil)})
	handler.TaskService.PublishThreadUnresolvedOnReply(result.ClearedComments, workspaceID, actorType, actorID)
	handler.revokeLeasesOfDecision(workspaceID, result.Request.ID, "superseded")
	if result.Message.ID.Valid {
		message := result.Message
		handler.publishChatFor(protocol.EventChatMessage, workspaceID, actorType, actorID, uuidToString(result.Request.HumanUserID), uuidToString(message.ChatSessionID), protocol.ChatMessagePayload{
			ChatSessionID: uuidToString(message.ChatSessionID), MessageID: uuidToString(message.ID),
			Role: message.Role, Content: message.Content, CreatedAt: timestampToString(message.CreatedAt), MessageKind: message.MessageKind,
		})
	}
	if result.UnparkedActivity != nil {
		handler.publishDecisionStatusChange(ctx, result.PreviousIssue, result.UnparkedIssue, result.UnparkedActivity, "decision_supersede")
	}
}

func taskCanSupersedeIssue(ctx context.Context, queries *db.Queries, workspaceID, openIssueID, byIssueID pgtype.UUID, task db.AgentTaskQueue) (bool, error) {
	if !task.IssueID.Valid {
		return false, nil
	}
	if task.IssueID == openIssueID || task.IssueID == byIssueID {
		return true, nil
	}
	// Allow an ancestor coordinator task (e.g. umbrella parent) to reconcile child cards.
	cursor := openIssueID
	visited := map[pgtype.UUID]bool{cursor: true}
	for depth := 0; depth < maxDecisionTopicDepth; depth++ {
		issue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: workspaceID, ID: cursor})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !issue.ParentIssueID.Valid || visited[issue.ParentIssueID] {
			return false, nil
		}
		if issue.ParentIssueID == task.IssueID {
			return true, nil
		}
		visited[issue.ParentIssueID] = true
		cursor = issue.ParentIssueID
	}
	return false, nil
}

func orderedUUIDs(a, b pgtype.UUID) []pgtype.UUID {
	if a == b {
		return []pgtype.UUID{a}
	}
	list := []pgtype.UUID{a, b}
	slices.SortFunc(list, func(x, y pgtype.UUID) int {
		return strings.Compare(uuidToString(x), uuidToString(y))
	})
	return list
}

func formatSupersededReason(byDecisionID, byAnswerID pgtype.UUID, reason string) string {
	prefix := "Superseded"
	if byDecisionID.Valid && byAnswerID.Valid {
		prefix = fmt.Sprintf("Superseded by decision %s (answer %s)", uuidToString(byDecisionID), uuidToString(byAnswerID))
	} else if byDecisionID.Valid {
		prefix = fmt.Sprintf("Superseded by decision %s", uuidToString(byDecisionID))
	}
	if strings.TrimSpace(reason) == "" {
		return prefix
	}
	return prefix + ": " + reason
}

// exitUnparkedNeedDecision moves an issue that sits in need_decision without a
// park row (an agent or guard put it there; the answer has nothing to restore)
// to in_progress when its workflow lists that status. Any other issue is
// returned as is, with the activity the caller already holds. The caller holds
// the issue lock and has checked that no open request remains (CHE-12589).
func exitUnparkedNeedDecision(ctx context.Context, queries *db.Queries, issue db.Issue, recorded *db.ActivityLog) (db.Issue, *db.ActivityLog, error) {
	if issue.Status != idleGuardNeedDecision {
		return issue, recorded, nil
	}
	available, err := statusAvailableToIssue(ctx, queries, issue, issuestatus.InProgress)
	if err != nil || !available {
		return issue, recorded, err
	}
	previous := issue
	issue, err = queries.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{ID: issue.ID, Status: issuestatus.InProgress, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return previous, recorded, err
	}
	if err := queries.RestampActiveTasksWorkflowStep(ctx, db.RestampActiveTasksWorkflowStepParams{
		IssueID: issue.ID, ToStep: pgtype.Text{String: issuestatus.InProgress, Valid: true},
		FromSteps: []string{idleGuardNeedDecision},
	}); err != nil {
		return previous, recorded, err
	}
	recorded, err = recordSystemStatusChange(ctx, queries, previous, issue, service.StatusCauseDecision, nil)
	if err != nil {
		return previous, nil, err
	}
	return issue, recorded, nil
}

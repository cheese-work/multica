package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/askguard"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Process-ask routing (CHE-12195). Standing Delivery Authorization (CHE-584)
// reserves a person's attention for five classes: spend, deploy, publish,
// irreversible and product_direction. A plain agent question of the reversible
// class is a process ask (a round-limit split, a notify-only confirmation, a
// cleanup). With decision_process_routing in mode route the server hands it to
// the workspace's leader agent as an issue comment and a run, writes a
// decision_delegation row for visibility, and creates no decision_request, so
// no person gets a card. Off is the default and changes nothing.
//
// Routing covers only the plain decision card an agent sends. Action requests,
// proposals, batch cards, topic asks, the Discovery brief and any ask sent from
// a DM lane keep their path: they need a person's approval or conversation by
// design, and an agent cannot apply a bound write.

// decisionDelegationResponse is the 200 body of a routed ask. Routed names the
// destination so a caller can tell it from a stored request (which has no such field).
type decisionDelegationResponse struct {
	Routed         string                `json:"routed"`
	Delegation     db.DecisionDelegation `json:"delegation"`
	LeaderAgentID  string                `json:"leader_agent_id"`
	Replayed       bool                  `json:"replayed,omitempty"`
	Hints          []string              `json:"hints,omitempty"`
	CommentID      string                `json:"comment_id"`
	EscalationNote string                `json:"escalation_note"`
}

const decisionRoutedLeader = "leader"

const processAskEscalationNote = "A reversible question needs no person (CHE-584): the leader agent decides and records it on the issue. Ask a person only for spend, deploy, publish, irreversible or product_direction."

// processAskEligible reports whether the request is the plain reversible card
// that routing may take over.
func processAskEligible(input decisionRequestInput, parsed decisiontx.Ask, hasAction bool, covers int, dmSession pgtype.UUID) bool {
	switch {
	case input.EscalationClass != "reversible", hasAction, covers > 0, dmSession.Valid:
		return false
	case input.Kind != "" && input.Kind != decisiontx.KindDecision, parsed.Topic != "", parsed.IsDiscoveryBrief():
		return false
	}
	return true
}

// loadProcessRouteLeader returns the leader agent when routing is on and the
// leader can take the ask. ok is false when the ask keeps its normal path: the
// mode is off or warn, the setting is unreadable, or the leader is missing,
// archived, without a runtime, or the asker itself.
func (handler *Handler) loadProcessRouteLeader(ctx context.Context, issue db.Issue, workspace db.Workspace, askingAgent pgtype.UUID) (db.Agent, bool) {
	route, err := askguard.ProcessRouteFromSettings(workspace.Settings)
	if err != nil {
		slog.Warn("process ask routing: setting unreadable; asking a person", "workspace_id", uuidToString(issue.WorkspaceID), "error", err)
		return db.Agent{}, false
	}
	if route.Mode == askguard.ProcessRouteOff {
		return db.Agent{}, false
	}
	if route.Mode == askguard.ProcessRouteWarn {
		slog.Warn("process ask routing: would route a reversible ask to the leader", "issue_id", uuidToString(issue.ID))
		return db.Agent{}, false
	}
	leaderID, err := util.ParseUUID(route.LeaderAgentID)
	if err != nil || leaderID == askingAgent {
		return db.Agent{}, false
	}
	leader, err := handler.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: leaderID, WorkspaceID: issue.WorkspaceID})
	if err != nil || leader.ArchivedAt.Valid || !leader.RuntimeID.Valid {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("process ask routing: leader lookup failed", "issue_id", uuidToString(issue.ID), "error", err)
		}
		return db.Agent{}, false
	}
	return leader, true
}

// routeProcessAsk delegates the ask to leader in one transaction: the comment,
// the leader's run and the delegation row commit together or not at all. A retry
// of the same ask by the same task finds the first row and writes nothing.
func (handler *Handler) routeProcessAsk(request *http.Request, issue db.Issue, leader db.Agent, askingAgent, askingTask pgtype.UUID, ask string, hints []string) (decisionDelegationResponse, error) {
	ctx := request.Context()
	empty := decisionDelegationResponse{}
	sum := sha256.Sum256([]byte(uuidToString(askingAgent) + "\x00" + uuidToString(askingTask) + "\x00" + ask))
	fingerprint := hex.EncodeToString(sum[:])
	transaction, err := handler.TxStarter.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer transaction.Rollback(ctx)
	queries := handler.Queries.WithTx(transaction)
	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, issue.WorkspaceID); err != nil {
		return empty, err
	}
	if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID}); err != nil {
		return empty, err
	}
	prior, err := queries.GetDecisionDelegationByFingerprint(ctx, db.GetDecisionDelegationByFingerprintParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, Fingerprint: fingerprint})
	if err == nil {
		return decisionDelegationReply(prior, hints, true), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}
	asker, err := queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: askingAgent, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return empty, err
	}
	content := delegatedAskComment(leader, asker, ask)
	comment, err := queries.CreateComment(ctx, db.CreateCommentParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, AuthorType: "agent", AuthorID: askingAgent,
		Type: "comment", Content: content, SourceTaskID: askingTask,
	})
	if err != nil {
		return empty, err
	}
	handoff := "Process ask delegated to you under CHE-584: decide it and record the decision on this issue. No person is asked."
	task, err := handler.TaskService.EnqueueDecisionTaskInTx(ctx, queries, issue, leader.ID, pgtype.UUID{}, comment.ID, []pgtype.UUID{comment.ID}, handoff)
	if err != nil {
		return empty, err
	}
	delegation, err := queries.InsertDecisionDelegation(ctx, db.InsertDecisionDelegationParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, AskingAgentID: askingAgent, LeaderAgentID: leader.ID,
		Ask: ask, Fingerprint: fingerprint, CommentID: comment.ID, TaskID: task.ID,
	})
	if err != nil {
		return empty, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return empty, err
	}
	handler.publish(protocol.EventCommentCreated, uuidToString(issue.WorkspaceID), "agent", uuidToString(askingAgent), map[string]any{"comment": commentToResponse(comment.Comment(), nil, nil)})
	if task.ID.Valid {
		handler.TaskService.PublishTaskEnqueued(ctx, task)
	}
	return decisionDelegationReply(delegation, hints, false), nil
}

func decisionDelegationReply(delegation db.DecisionDelegation, hints []string, replayed bool) decisionDelegationResponse {
	return decisionDelegationResponse{
		Routed: decisionRoutedLeader, Delegation: delegation, LeaderAgentID: uuidToString(delegation.LeaderAgentID), Replayed: replayed,
		Hints: hints, CommentID: uuidToString(delegation.CommentID), EscalationNote: processAskEscalationNote,
	}
}

// delegatedAskComment is the issue comment that hands the ask to the leader. It
// mentions the leader by id link, never by a bare id.
func delegatedAskComment(leader, asker db.Agent, ask string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "[@%s](mention://agent/%s) process ask from %s (class reversible). Decide it under Standing Delivery Authorization (CHE-584) and record the decision on this issue. No person is asked.\n\n%s", leader.Name, uuidToString(leader.ID), asker.Name, ask)
	return body.String()
}

// delegatedDecisionResponse is one row of the Decisions view's Leader-delegated filter.
type delegatedDecisionResponse struct {
	ID              string `json:"id"`
	IssueID         string `json:"issue_id"`
	IssueIdentifier string `json:"issue_identifier"`
	AskingAgentID   string `json:"asking_agent_id"`
	AskingAgentName string `json:"asking_agent_name"`
	LeaderAgentID   string `json:"leader_agent_id"`
	LeaderAgentName string `json:"leader_agent_name"`
	EscalationClass string `json:"escalation_class"`
	Ask             string `json:"ask"`
	SourceCommentID string `json:"source_comment_id"`
	CreatedAt       string `json:"created_at"`
}

// ListDecisionDelegations lists the latest process asks the server routed to
// the leader agent, so a person keeps full visibility without a card or inbox item.
func (handler *Handler) ListDecisionDelegations(writer http.ResponseWriter, request *http.Request) {
	if isMachineCredentialActor(request) {
		writeError(writer, http.StatusForbidden, "this endpoint is only available to human actors")
		return
	}
	member, ok := handler.requireWorkspaceMember(writer, request, ctxWorkspaceID(request.Context()), "workspace not found")
	if !ok {
		return
	}
	workspace, err := handler.Queries.GetWorkspace(request.Context(), member.WorkspaceID)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to load workspace")
		return
	}
	rows, err := handler.Queries.ListDecisionDelegations(request.Context(), member.WorkspaceID)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "failed to list delegated decisions")
		return
	}
	prefix := issuePrefixForWorkspace(workspace)
	out := make([]delegatedDecisionResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, delegatedDecisionResponse{
			ID: uuidToString(row.ID), IssueID: uuidToString(row.IssueID), IssueIdentifier: fmt.Sprintf("%s-%d", prefix, row.IssueNumber),
			AskingAgentID: uuidToString(row.AskingAgentID), AskingAgentName: row.AskingAgentName,
			LeaderAgentID: uuidToString(row.LeaderAgentID), LeaderAgentName: row.LeaderAgentName,
			EscalationClass: row.EscalationClass, Ask: row.Ask, SourceCommentID: uuidToString(row.CommentID),
			CreatedAt: timestampToString(row.CreatedAt),
		})
	}
	writeJSON(writer, http.StatusOK, out)
}

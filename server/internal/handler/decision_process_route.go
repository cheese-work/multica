package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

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
// that routing takes over. A DM-lane ask is eligible: a reversible question
// needs no person wherever it is asked.
func processAskEligible(input decisionRequestInput, parsed decisiontx.Ask, hasAction bool, covers int) bool {
	switch {
	case input.EscalationClass != "reversible", hasAction, covers > 0:
		return false
	case input.Kind != "" && input.Kind != decisiontx.KindDecision, parsed.Topic != "", parsed.IsDiscoveryBrief():
		return false
	}
	return true
}

// validateProcessRouteSetting refuses a settings write whose decision_process_routing
// is malformed or names mode warn or route with no usable leader id, so a bad value
// is stopped at the write instead of surfacing as a refused ask.
func validateProcessRouteSetting(settings any) error {
	config, ok := settings.(map[string]any)
	if !ok {
		return nil
	}
	if _, present := config[askguard.ProcessRouteSettingKey]; !present {
		return nil
	}
	raw, err := json.Marshal(map[string]any{askguard.ProcessRouteSettingKey: config[askguard.ProcessRouteSettingKey]})
	if err != nil {
		return err
	}
	_, err = askguard.ProcessRouteFromSettings(raw)
	return err
}

const processRouteUnavailable = "process ask routing is on and this reversible question cannot be routed: the leader agent is unset, archived, has no runtime, or is you. " +
	"Decide it yourself under Standing Delivery Authorization (CHE-584) and record the decision on the issue; ask a person only for spend, deploy, publish, irreversible or product_direction"

// processRouteDecision is what the setting does with one eligible ask.
type processRouteDecision int

const (
	processRoutePass   processRouteDecision = iota // keep the normal path (mode off or warn, or a setting that names no mode)
	processRouteLeader                             // hand the ask to the leader agent
	processRouteRefuse                             // routing is on but cannot run: refuse, never ask a person
)

// resolveProcessRoute reads the setting. In route mode an ask never becomes a
// person's card: when the leader cannot take it the ask is refused with a safe
// error, so the asking agent decides under CHE-584 instead of waiting on a person.
func (handler *Handler) resolveProcessRoute(ctx context.Context, issue db.Issue, workspace db.Workspace, askingAgent pgtype.UUID) (db.Agent, processRouteDecision) {
	route, err := askguard.ProcessRouteFromSettings(workspace.Settings)
	if err != nil {
		if route.Mode == askguard.ProcessRouteRoute {
			// The setting asks for route but names no usable leader: refuse, never fall back to a person.
			slog.Warn("process ask routing: route mode has an invalid leader; refusing the ask", "workspace_id", uuidToString(issue.WorkspaceID), "error", err)
			return db.Agent{}, processRouteRefuse
		}
		slog.Warn("process ask routing: setting unreadable; keeping the normal path", "workspace_id", uuidToString(issue.WorkspaceID), "error", err)
		return db.Agent{}, processRoutePass
	}
	switch route.Mode {
	case askguard.ProcessRouteOff:
		return db.Agent{}, processRoutePass
	case askguard.ProcessRouteWarn:
		slog.Warn("process ask routing: would route a reversible ask to the leader", "issue_id", uuidToString(issue.ID))
		return db.Agent{}, processRoutePass
	}
	leaderID, err := util.ParseUUID(route.LeaderAgentID)
	if err != nil || leaderID == askingAgent {
		return db.Agent{}, processRouteRefuse
	}
	leader, err := handler.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: leaderID, WorkspaceID: issue.WorkspaceID})
	if err != nil || leader.ArchivedAt.Valid || !leader.RuntimeID.Valid {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("process ask routing: leader lookup failed", "issue_id", uuidToString(issue.ID), "error", err)
		}
		return db.Agent{}, processRouteRefuse
	}
	return leader, processRouteLeader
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
	handler.publish(protocol.EventDecisionDelegationCreated, uuidToString(issue.WorkspaceID), "agent", uuidToString(askingAgent), map[string]any{"delegation_id": uuidToString(delegation.ID), "issue_id": uuidToString(issue.ID)})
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

const (
	delegatedDecisionPageSize = 50
	delegatedDecisionMaxPage  = 100
)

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

// ListDecisionDelegations lists, newest first, the process asks the server routed
// to the leader agent, so a person keeps full visibility without a card or inbox
// item. created_at is RFC 3339 with fractional seconds: it is the paging cursor,
// and a whole-second value would skip rows that share the second. It pages with limit (default 50, at most 100) and the before and before_id
// cursor of the last row seen.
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
	page := db.ListDecisionDelegationsParams{WorkspaceID: member.WorkspaceID, PageSize: delegatedDecisionPageSize}
	if raw := request.URL.Query().Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > delegatedDecisionMaxPage {
			writeError(writer, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		page.PageSize = int32(limit)
	}
	// A page is keyed by the last row of the previous one: (before, before_id) are its created_at and id.
	if before := request.URL.Query().Get("before"); before != "" {
		at, err := time.Parse(time.RFC3339Nano, before)
		id, idErr := util.ParseUUID(request.URL.Query().Get("before_id"))
		if err != nil || idErr != nil {
			writeError(writer, http.StatusBadRequest, "before takes an RFC 3339 time and before_id the row id")
			return
		}
		page.BeforeCreatedAt = pgtype.Timestamptz{Time: at, Valid: true}
		page.BeforeID = id
	}
	rows, err := handler.Queries.ListDecisionDelegations(request.Context(), page)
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
			CreatedAt: row.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		})
	}
	writeJSON(writer, http.StatusOK, out)
}

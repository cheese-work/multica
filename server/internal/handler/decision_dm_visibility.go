package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/weblink"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const duplicateParentDecisionCode = "duplicate_parent_decision"

// effectiveDecisionScopeKey resolves the normalized dedup scope key for a
// decision request: an explicit scope_key if provided, otherwise the canonical
// decisiontx.SubjectKey of the structured ask.
func effectiveDecisionScopeKey(explicit, kind string, parsed *decisiontx.Ask) string {
	if trimmed := strings.Join(strings.Fields(strings.ToLower(explicit)), " "); trimmed != "" {
		return "scope:" + trimmed
	}
	if parsed == nil {
		return ""
	}
	if kind == "" {
		kind = decisiontx.KindDecision
	}
	key, err := decisiontx.SubjectKey(kind, *parsed)
	if err != nil {
		return ""
	}
	return key
}

// storedDecisionScopeKey returns a stored request's scope_key, falling back to
// its structured ask_json SubjectKey for rows created before scope_key existed.
func storedDecisionScopeKey(row db.DecisionRequest) string {
	if row.ScopeKey != "" {
		return row.ScopeKey
	}
	if len(row.AskJson) == 0 {
		return ""
	}
	var ask decisiontx.Ask
	if err := json.Unmarshal(row.AskJson, &ask); err != nil {
		return ""
	}
	kind := row.Kind
	if kind == "" {
		kind = decisiontx.KindDecision
	}
	key, err := decisiontx.SubjectKey(kind, ask)
	if err != nil {
		return ""
	}
	return key
}

// findOpenSameIssueScopeCard returns the open card on this very issue that
// already asks the same person the same (escalation_class, scope_key), so a
// later ask replays it instead of opening a duplicate card and a second
// "Decision needed" banner. The asker does not matter: another agent's ask and
// a later run of the same agent both replay it, whatever the prose (CHE-12570).
// The same agent repeating its own unanswered ask word for word replays the
// open card for as long as it stays open; if it rewords the ask, the card is
// replayed only under an explicit scope_key, else a new card opens. Root and
// child issues alike.
//
// recovering is true when the ask answers an ask-guard event (--recovers). The
// person already answered that scope when the issue has an answered card for
// it, so the recovery ask replays the latest such card and opens nothing: the
// ask reached them. A plain ask with no event is a new question and may open a
// card again. The caller holds LockDecisionIssue.
func findOpenSameIssueScopeCard(ctx context.Context, queries *db.Queries, issue db.Issue, agentID, humanID pgtype.UUID, escalationClass, scopeKey, identity string, recovering bool) (db.DecisionRequest, bool, error) {
	if scopeKey == "" {
		return db.DecisionRequest{}, false, nil
	}
	cards, err := queries.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
	if err != nil {
		return db.DecisionRequest{}, false, err
	}
	var answered db.DecisionRequest
	foundAnswered := false
	for _, card := range cards { // oldest first, so the last answered match is the latest
		if card.HumanUserID != humanID || card.EscalationClass != escalationClass || card.ProposalFingerprint.Valid || card.BatchID.Valid || storedDecisionScopeKey(card) != scopeKey {
			continue
		}
		switch card.Status {
		case "open":
			// The same agent rewording its ask on a derived (not explicit) scope
			// is a different ask, not a repeat of this card.
			if card.AskingAgentID == agentID && !strings.HasPrefix(scopeKey, "scope:") && rowIdentity(card.AskIdentity, card.Ask) != identity {
				continue
			}
			return card, true, nil
		case "answered":
			answered, foundAnswered = card, true
		}
	}
	if recovering && foundAnswered {
		return answered, true, nil
	}
	return db.DecisionRequest{}, false, nil
}

// requireNoDuplicateParentDecision refuses opening a decision card on a child
// issue when an ancestor issue already has an open card of the same escalation
// class and scope key (CHE-11088).
func requireNoDuplicateParentDecision(ctx context.Context, queries *db.Queries, issue db.Issue, escalationClass, scopeKey string) error {
	if !issue.ParentIssueID.Valid || scopeKey == "" {
		return nil
	}
	visited := map[pgtype.UUID]bool{issue.ID: true}
	parentID := issue.ParentIssueID
	for depth := 0; parentID.Valid && depth < maxDecisionTopicDepth; depth++ {
		if visited[parentID] {
			return nil
		}
		visited[parentID] = true
		parent, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: issue.WorkspaceID, ID: parentID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		openCards, err := queries.ListOpenDecisionRequestsByIssueAndClass(ctx, db.ListOpenDecisionRequestsByIssueAndClassParams{
			WorkspaceID: issue.WorkspaceID, IssueID: parent.ID, EscalationClass: escalationClass,
		})
		if err != nil {
			return err
		}
		for _, open := range openCards {
			if storedDecisionScopeKey(open) == scopeKey {
				return decisionCodedRefusal{
					status: http.StatusConflict,
					code:   duplicateParentDecisionCode,
					message: fmt.Sprintf("parent issue %s already has an open %s decision card (%s) for the same scope; wait on that parent card instead of opening a duplicate",
						uuidToString(parent.ID), escalationClass, uuidToString(open.ID)),
				}
			}
		}
		parentID = parent.ParentIssueID
	}
	return nil
}

// surfaceActiveDMDecisionLinks posts a concise 1-tap clickable card link banner
// into each active DM of the target human that follows or originated the issue,
// when the decision card itself was opened in a different session (CHE-11088).
func surfaceActiveDMDecisionLinks(ctx context.Context, queries *db.Queries, issue db.Issue, created db.DecisionRequest, cardSession db.ChatSession, commentID pgtype.UUID, appURL, slug string, backingLane bool) ([]db.ChatMessage, error) {
	sessions, err := queries.ListActiveDMFollowSessionsForIssue(ctx, db.ListActiveDMFollowSessionsForIssueParams{
		WorkspaceID:      issue.WorkspaceID,
		IssueID:          issue.ID,
		HumanUserID:      created.HumanUserID,
		ExcludeSessionID: cardSession.ID,
	})
	if err != nil || len(sessions) == 0 {
		return nil, err
	}
	workspace, err := queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if slug == "" {
		slug = workspace.Slug
	}
	identifier := fmt.Sprintf("%s-%d", issuePrefixForWorkspace(workspace), issue.Number)
	var cardLink string
	if backingLane {
		rel := weblink.Comment(slug, identifier, uuidToString(commentID))
		if abs := weblink.Build(appURL, rel); abs != "" {
			cardLink = abs
		} else {
			cardLink = rel
		}
	} else {
		cardLink = decisionRequestCardLink(appURL, slug, cardSession.ID, created.PingMessageID)
	}
	headline := decisionRequestHeadline(created)
	var content string
	if headline != "" {
		content = fmt.Sprintf("Decision needed on %s (%s): %s\n[Open decision card](%s)", identifier, created.EscalationClass, headline, cardLink)
	} else {
		content = fmt.Sprintf("Decision needed on %s (%s).\n[Open decision card](%s)", identifier, created.EscalationClass, cardLink)
	}
	notices := make([]db.ChatMessage, 0, len(sessions))
	for _, dm := range sessions {
		msg, err := queries.CreateChatMessage(ctx, db.CreateChatMessageParams{
			ID:            dbid.NewV7(),
			ChatSessionID: dm.ID,
			Role:          "assistant",
			Content:       content,
			MessageKind:   pgtype.Text{String: protocol.ChatMessageKindDecisionReference, Valid: true},
			SentVia:       pgtype.Text{String: "task_token", Valid: true},
		})
		if err != nil {
			return nil, err
		}
		if err := queries.TouchChatSession(ctx, dm.ID); err != nil {
			return nil, err
		}
		notices = append(notices, msg)
	}
	return notices, nil
}

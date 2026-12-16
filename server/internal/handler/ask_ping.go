package handler

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/askguard"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// One tag per ask (CHE-10352). These helpers answer whether a member has
// already been pinged, so ask recovery and the comment guard never ping them
// twice. A comment pings a member only through a structural link that the
// notification parser reads; a bare mention URI in text does not.

// linksMember reports whether content links the member the way notification
// dispatch reads a link.
func linksMember(content, member string) bool {
	return slices.Contains(askguard.MentionedMembers(content), member)
}

// linkComments lists the live agent comments on the issue that link the member,
// newest first. since keeps newer comments only; task keeps one run's.
func linkComments(ctx context.Context, queries *db.Queries, workspace, issue, member, task pgtype.UUID, since pgtype.Timestamptz) ([]db.ListAgentMemberLinkCommentsRow, error) {
	rows, err := queries.ListAgentMemberLinkComments(ctx, db.ListAgentMemberLinkCommentsParams{
		WorkspaceID: workspace, IssueID: issue, MemberID: member, Since: since, TaskID: task,
	})
	if err != nil {
		return nil, err
	}
	memberText := uuidToString(member)
	var linked []db.ListAgentMemberLinkCommentsRow
	for _, row := range rows {
		if linksMember(row.Content, memberText) {
			linked = append(linked, row)
		}
	}
	return linked, nil
}

// memberPinged reports whether the member holds an unanswered ping on the issue:
// an open decision card, a delivered recovery notice, or a live agent comment
// that links them, with no comment or decision answer of theirs since.
func memberPinged(ctx context.Context, queries *db.Queries, workspace, issue, member pgtype.UUID) (bool, error) {
	state, err := queries.MemberPingStateOnIssue(ctx, db.MemberPingStateOnIssueParams{WorkspaceID: workspace, IssueID: issue, MemberID: member})
	if err != nil {
		return false, err
	}
	if state.OpenCard || state.OpenNotice {
		return true, nil
	}
	linked, err := linkComments(ctx, queries, workspace, issue, member, pgtype.UUID{}, state.AnsweredAt)
	return len(linked) > 0, err
}

// taskPingedMember reports whether the run that left the event already pinged
// the member on the issue, answered or not: it posted a comment that links them
// (not the comment the event is about), or, when cards is set, opened a decision
// request for them. A member the event names is judged by its own ask, so cards
// count only for an event that named nobody and went to the default recipient.
func taskPingedMember(ctx context.Context, queries *db.Queries, event db.AskGuardEvent, member pgtype.UUID, cards bool) (bool, error) {
	linked, err := linkComments(ctx, queries, event.WorkspaceID, event.IssueID, member, event.TaskID, pgtype.Timestamptz{})
	if err != nil {
		return false, err
	}
	for _, row := range linked {
		if row.ID != event.CommentID {
			return true, nil
		}
	}
	if !cards {
		return false, nil
	}
	return queries.TaskRequestedMember(ctx, db.TaskRequestedMemberParams{WorkspaceID: event.WorkspaceID, IssueID: event.IssueID, HumanUserID: member, TaskID: event.TaskID})
}

package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// loopBreakerReason is the blocked_reason of a loop-breaker block.
func loopBreakerReason(agent string, e service.LoopBreakerTripped) string {
	if e.Infra {
		return loopBreakerInfraReason(e)
	}
	return fmt.Sprintf("loop-breaker: %s started %d runs in %s", agent, e.Runs, loopBreakerWindowText(e.Window))
}

// loopBreakerInfraReason is the blocked_reason of an unchanged-head ping-pong
// hold (CHE-12369). The "infra:" prefix names the cause class: the loop is not
// a PR defect, because the PR head did not change between the cycles.
func loopBreakerInfraReason(e service.LoopBreakerTripped) string {
	return fmt.Sprintf("infra: loop-breaker: %d in_progress to blocked cycles in %s on an unchanged PR head", e.Cycles, loopBreakerWindowText(e.CycleWindow))
}

func loopBreakerWindowText(d time.Duration) string {
	if d%time.Minute == 0 {
		return fmt.Sprintf("%d min", int(d/time.Minute))
	}
	return d.String()
}

// onLoopBreakerTripped runs after the breaker refused a run (CHE-5135). It
// blocks the issue (unless it is finished, already blocked, or its workflow has
// no blocked status) and posts one system comment per issue and agent per hour
// that names the agent, lists the trigger types of its last runs and mentions
// the blocked step's agent handler.
func (h *Handler) onLoopBreakerTripped(ctx context.Context, e service.LoopBreakerTripped) {
	issue, err := h.Queries.GetIssue(ctx, e.IssueID)
	if err != nil {
		slog.Warn("loop breaker: load issue failed", "err", err, "issue_id", uuidToString(e.IssueID))
		return
	}
	agentName := uuidToString(e.AgentID)
	if agent, err := h.Queries.GetAgent(ctx, e.AgentID); err == nil {
		agentName = agent.Name
	}
	reason := loopBreakerReason(agentName, e)
	// A deferred review run waits in the stage queue and starts when the window
	// clears (CHE-9722): the issue stays where it is, and the notice is the log.
	if !e.Warn && !e.Deferred && !service.IsFinishedStatus(ctx, h.Queries, issue.WorkspaceID, issue.Status) {
		h.blockLoopBreakerIssue(ctx, issue, reason, e)
	}
	h.postLoopBreakerNotice(ctx, issue, agentName, reason, e)
}

func (h *Handler) blockLoopBreakerIssue(ctx context.Context, issue db.Issue, reason string, e service.LoopBreakerTripped) {
	if issue.Status == issuestatus.Blocked {
		// An unchanged-head ping-pong ends on a blocked issue: the hold is the
		// refusal of the run that would move it again, and its reason is what the
		// board shows (CHE-12369).
		if e.Infra {
			if _, err := setIssueMetadataValue(ctx, h.Queries, issue.WorkspaceID, issue.ID, "blocked_reason", reason); err != nil {
				slog.Warn("loop breaker: set blocked_reason failed", "err", err, "issue_id", uuidToString(issue.ID))
			}
		}
		return
	}
	def, _, err := issueworkflow.ForIssue(ctx, h.Queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil || def == nil || !def.Has(issuestatus.Blocked) {
		slog.Warn("loop breaker: cannot block issue", "err", err, "issue_id", uuidToString(issue.ID))
		return
	}
	details := map[string]any{"reason": reason, "runs": e.Runs, "agent_id": uuidToString(e.AgentID), "triggers": e.Triggers}
	if e.Infra {
		details["cycles"] = e.Cycles
	}
	moved, _, err := h.tryMoveIssueOnEdge(ctx, issue, issuestatus.Blocked, "loop_breaker", details, false)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("loop breaker: block failed", "err", err, "issue_id", uuidToString(issue.ID))
	}
	if !moved {
		return
	}
	if _, err := setIssueMetadataValue(ctx, h.Queries, issue.WorkspaceID, issue.ID, "blocked_reason", reason); err != nil {
		slog.Warn("loop breaker: set blocked_reason failed", "err", err, "issue_id", uuidToString(issue.ID))
	}
}

func (h *Handler) postLoopBreakerNotice(ctx context.Context, issue db.Issue, agentName, reason string, e service.LoopBreakerTripped) {
	agentKey := uuidToString(e.AgentID)
	var comment db.Comment
	var revision int64
	err := h.withPgxTx(ctx, func(tx pgx.Tx) error {
		qtx := h.Queries.WithTx(tx)
		noticeID, err := qtx.ClaimLoopBreakerNotice(ctx, db.ClaimLoopBreakerNoticeParams{
			ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
			Column4: agentKey + ":" + time.Now().UTC().Format(time.RFC3339Nano), Column5: agentKey + ":%",
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim notice: %w", err)
		}
		created, err := qtx.CreateComment(ctx, db.CreateCommentParams{
			ID: dbid.NewV7(), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
			AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Content: h.loopBreakerNoticeText(ctx, issue, agentName, reason, e), Type: "system",
		})
		if err != nil {
			return fmt.Errorf("create comment: %w", err)
		}
		comment, revision = created.Comment(), created.IssueRevision
		return qtx.SetRunBudgetNoticeComment(ctx, db.SetRunBudgetNoticeCommentParams{ID: noticeID, CommentID: comment.ID})
	})
	if err != nil {
		slog.Warn("loop breaker: write notice failed", "err", err, "issue_id", uuidToString(issue.ID))
		return
	}
	if !comment.ID.Valid {
		return
	}
	h.publish(protocol.EventCommentCreated, uuidToString(issue.WorkspaceID), "system", "", map[string]any{
		"comment":             commentToResponse(comment, nil, nil),
		"issue_title":         issue.Title,
		"issue_assignee_type": textToPtr(issue.AssigneeType),
		"issue_assignee_id":   uuidToPtr(issue.AssigneeID),
		"issue_status":        issue.Status,
		"issue_revision":      revision,
	})
}

func (h *Handler) loopBreakerNoticeText(ctx context.Context, issue db.Issue, agentName, reason string, e service.LoopBreakerTripped) string {
	var b strings.Builder
	if e.Infra {
		return loopBreakerInfraNoticeText(agentName, reason, e)
	}
	if e.Warn {
		fmt.Fprintf(&b, "**Loop breaker.** %s. The next run would have been refused (warn mode)", reason)
	} else {
		fmt.Fprintf(&b, "**Loop breaker.** %s. The next run was refused", reason)
		if e.Deferred {
			fmt.Fprintf(&b, " and is queued: it starts on its own once fewer than the limit of runs fall inside the window, and the issue stays in %s", issue.Status)
		} else if issue.Status != issuestatus.Blocked && !service.IsFinishedStatus(ctx, h.Queries, issue.WorkspaceID, issue.Status) {
			b.WriteString(" and the issue is blocked")
		}
	}
	fmt.Fprintf(&b, ".\n\n- Agent: %s\n- Trigger types of the last %d runs, newest first: %s\n", agentName, len(e.Triggers), strings.Join(e.Triggers, ", "))
	if e.Deferred || e.Warn {
		return b.String()
	}
	if id, ok := h.blockedAgentHandler(ctx, issue); ok {
		name := id
		if agent, err := h.Queries.GetAgent(ctx, parseUUID(id)); err == nil {
			name = agent.Name
		}
		fmt.Fprintf(&b, "\n[@%s](mention://agent/%s): find the cause of the loop, then move the issue out of blocked.", name, id)
	}
	return b.String()
}

// loopBreakerInfraNoticeText is the notice of an unchanged-head ping-pong hold:
// it names the cause class, the count and window, and what releases the hold.
// It mentions no agent: the hold refuses every agent run on the issue, so an
// automatic mention could not start one.
func loopBreakerInfraNoticeText(agentName, reason string, e service.LoopBreakerTripped) string {
	var b strings.Builder
	if e.Warn {
		fmt.Fprintf(&b, "**Loop breaker.** %s. The next run would have been refused (warn mode).", reason)
	} else {
		fmt.Fprintf(&b, "**Loop breaker.** %s. The next run was refused and the issue is held in blocked.", reason)
	}
	fmt.Fprintf(&b, "\n\n- Cause class: infra (the PR head did not change between the cycles)\n- Agent whose run was refused: %s\n", agentName)
	b.WriteString("- Release: a push that changes the PR head resets the count; a person can also name an agent on the issue, which runs it by hand.\n")
	return b.String()
}

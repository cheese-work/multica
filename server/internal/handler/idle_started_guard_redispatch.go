package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// idle_started_guard.action (CHE-12608):
//
//	"move" (default): the guard moves an idle issue to blocked or need_decision.
//	"redispatch":     the first idle hit in 24 h starts one system run of the
//	                  step's handler and leaves the status alone; a second hit
//	                  in 24 h stamps the issue stalled instead of running again.
//
// A person-wait (an open decision request, or a member the last comment
// waits on) keeps the existing move: redispatching a run cannot answer them.
const (
	idleGuardActionMove       = "move"
	idleGuardActionRedispatch = "redispatch"

	activityIdleRedispatch = "idle_redispatch"
	activityIdleStalled    = "idle_stalled"

	idleRedispatchStalledReason = "idle: redispatched once in 24 h and idle again"
)

// redispatchIdleFinding is actOnIdleFinding for action=redispatch. The count
// of earlier redispatches is the activity log, not an episode receipt: the
// main scan skips an issue that carries a receipt, which would hide the second hit.
func (handler *Handler) redispatchIdleFinding(ctx context.Context, settings idleGuardSettings, finding idleGuardFinding) error {
	issue, err := handler.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: finding.WorkspaceID, ID: finding.IssueID})
	if err != nil {
		return err
	}
	if yields, err := idleGuardYieldsToRecovery(ctx, handler.Queries, issue); err != nil || yields {
		return err
	}
	if _, kind, _, targetErr := handler.idleGuardTarget(ctx, issue); errors.Is(targetErr, errIdleGuardOpenRequest) {
		return nil // an open decision request is the legitimate wait
	} else if targetErr == nil && kind == idleGuardKindHumanWait {
		return handler.actOnIdleFinding(ctx, settings, finding)
	}
	var recent int
	if err := handler.DB.QueryRow(ctx, `
		SELECT count(*) FROM activity_log
		WHERE issue_id = $1 AND action = $2 AND created_at > now() - interval '24 hours'`, issue.ID, activityIdleRedispatch).Scan(&recent); err != nil {
		return fmt.Errorf("idle redispatch: count: %w", err)
	}
	if recent > 0 {
		return handler.stallIdleIssue(ctx, issue)
	}
	started := handler.dispatchIssueRun(ctx, issue, service.IssueRunTrigger{
		IssueID: issue.ID, AgentID: issue.AssigneeID, AssigneeType: issue.AssigneeType.String,
	}, "system", "", "")
	if !started {
		slog.Info("idle_started_guard redispatch: no run started", "issue_id", uuidToString(issue.ID))
		return nil // no record, so the next sweep tries again
	}
	handler.recordReviewActivity(ctx, issue.ID, "system", "", activityIdleRedispatch, map[string]string{"idle_since": finding.IdleSince.UTC().Format(time.RFC3339)})
	slog.Info("idle_started_guard redispatched", "issue_id", uuidToString(issue.ID))
	return nil
}

// stallIdleIssue stamps stalled once; a repeat sweep changes nothing.
func (handler *Handler) stallIdleIssue(ctx context.Context, issue db.Issue) error {
	var reason string
	if err := handler.DB.QueryRow(ctx, `SELECT COALESCE(metadata->>'stalled_reason', '') FROM issue WHERE id = $1`, issue.ID).Scan(&reason); err != nil {
		return err
	}
	if reason == idleRedispatchStalledReason {
		return nil
	}
	if err := handler.stampStalled(ctx, issue, idleRedispatchStalledReason); err != nil {
		return err
	}
	handler.recordReviewActivity(ctx, issue.ID, "system", "", activityIdleStalled, map[string]string{"reason": idleRedispatchStalledReason})
	return nil
}

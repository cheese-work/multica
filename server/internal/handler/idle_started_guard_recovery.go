package handler

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type correctedStepWatchdogFinding struct {
	WorkspaceID pgtype.UUID
	IssueID     pgtype.UUID
	Status      string
	IdleSince   time.Time
	CanMutate   bool
}

// stepWatchdogAgentStepScope reports whether issue sits in an active
// agent-handled workflow step without a description stop prefix, self/parent
// delivery stop, or unconfirmed stop gate.
func stepWatchdogAgentStepScope(ctx context.Context, q *db.Queries, issue db.Issue) (bool, error) {
	firstLine := strings.SplitN(issue.Description.String, "\n", 2)[0]
	if strings.HasPrefix(strings.TrimSpace(firstLine), cheeseStopPrefix) {
		return false, nil
	}
	held, err := reviewRoundsHeld(ctx, q, issue)
	if err != nil {
		return false, err
	}
	if held {
		return false, nil
	}
	var notConfirmed *service.StopNotConfirmedError
	if err := service.StopGate(ctx, q, issue.ID); errors.As(err, &notConfirmed) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	def, _, err := issueworkflow.ForIssue(ctx, q, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
	if err != nil {
		if errors.Is(err, issueworkflow.ErrOverrideMissing) {
			return false, nil
		}
		return false, err
	}
	if def == nil {
		return false, nil
	}
	step, ok := def.Step(issue.Status)
	if !ok || !step.HandsOff() {
		return false, nil
	}
	switch step.Handler.Type {
	case issueworkflow.HandlerMember, issueworkflow.HandlerProjectLead, issueworkflow.HandlerCreator, issueworkflow.HandlerHumanByRole, issueworkflow.HandlerHumanInCharge:
		return false, nil
	case issueworkflow.HandlerAuthor, issueworkflow.HandlerReviewer, issueworkflow.HandlerSameAs:
		return issue.AssigneeType.String == "agent" || issue.AssigneeType.String == "squad", nil
	}
	return true, nil
}

// checkCorrectedStepWatchdogIssues runs the distinct corrected candidate query
// under live idle-guard ownership gated by step_watchdog policy. Off returns
// nothing; shadow returns read-only findings (CanMutate=false); only explicit
// on permits mutation (CanMutate=true).
func (h *Handler) checkCorrectedStepWatchdogIssues(ctx context.Context, workspaceID pgtype.UUID, settings []byte) ([]correctedStepWatchdogFinding, stepWatchdogPolicy, error) {
	policy := stepWatchdogPolicyFromSettings(settings)
	if policy.Mode == stepWatchdogOff {
		return nil, policy, nil
	}
	rows, err := h.Queries.ListCorrectedIdleStartedGuardIssues(ctx, db.ListCorrectedIdleStartedGuardIssuesParams{
		WorkspaceID: workspaceID, Statuses: idleGuardDefaultStatuses, AfterSeconds: policy.Threshold().Seconds(),
		StopPrefix: cheeseStopPrefix + "%",
	})
	if err != nil {
		return nil, policy, err
	}
	var findings []correctedStepWatchdogFinding
	for _, row := range rows {
		issue, err := h.Queries.GetIssue(ctx, row.ID)
		if err != nil {
			return nil, policy, err
		}
		inScope, err := stepWatchdogAgentStepScope(ctx, h.Queries, issue)
		if err != nil {
			return nil, policy, err
		}
		if !inScope {
			continue
		}
		findings = append(findings, correctedStepWatchdogFinding{
			WorkspaceID: row.WorkspaceID,
			IssueID:     row.ID,
			Status:      row.Status,
			IdleSince:   row.IdleSince.Time,
			CanMutate:   policy.CanMutate(),
		})
	}
	return findings, policy, nil
}

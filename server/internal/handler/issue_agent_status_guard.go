package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type decisionRequestIDKey struct{}

func withDecisionRequestID(ctx context.Context, id pgtype.UUID) context.Context {
	if !id.Valid {
		return ctx
	}
	return context.WithValue(ctx, decisionRequestIDKey{}, id)
}

func decisionRequestIDFrom(ctx context.Context) pgtype.UUID {
	id, _ := ctx.Value(decisionRequestIDKey{}).(pgtype.UUID)
	return id
}

var errAgentIssueOpenPR = errors.New("agents cannot set a done-category status while a linked PR is open and unmerged")
var errAgentIssueOpenDecision = errors.New("agents cannot set a done-category status while a decision request is open or its answer awaits delivery")

func guardAgentIssueStatus(ctx context.Context, queries *db.Queries, params db.UpdateIssueParams) error {
	actor, _ := ctx.Value(wakeupActorKey{}).(wakeupActor)
	if actor.kind != "agent" || !params.Status.Valid {
		return nil
	}
	issue, err := queries.GetIssue(ctx, params.ID)
	if err != nil {
		return err
	}
	category, err := issuestatus.CategoryWithError(ctx, queries, issue.WorkspaceID, params.Status.String)
	if err != nil {
		return err
	}
	if category != issuestatus.CategoryDone && params.Status.String != "approved" && params.Status.String != "agent_accepted" {
		return nil
	}
	approvedByHumanDecision := false
	if params.Status.String == "approved" {
		if decisionRequestID := decisionRequestIDFrom(ctx); decisionRequestID.Valid {
			def, _, werr := issueworkflow.ForIssue(ctx, queries, issue.WorkspaceID, issue.WorkflowID, issue.ProjectID)
			if werr != nil && !errors.Is(werr, issueworkflow.ErrOverrideMissing) {
				return werr
			}
			if def != nil && def.Has("approved") {
				if step, ok := def.Step(issue.Status); ok && step.Handler.Type == issueworkflow.HandlerHumanByRole {
					if verr := verifyHumanDecisionAcceptMove(ctx, queries, issue, params.Status.String, decisionRequestID); verr != nil {
						return verr
					}
					if category != issuestatus.CategoryDone {
						return nil
					}
					approvedByHumanDecision = true
				}
			}
		}
	}
	denial := errAgentIssueOpenPR
	if params.Status.String == "approved" && !approvedByHumanDecision {
		denial = service.ErrAgentIssueApproval
	}
	pullRequests, err := queries.ListPullRequestsByIssue(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("check linked GitHub PRs: %w", err)
	}
	for _, pullRequest := range pullRequests {
		if pullRequest.WorkspaceID == issue.WorkspaceID && !pullRequest.MergedAt.Valid && (pullRequest.State == "open" || pullRequest.State == "draft") {
			return fmt.Errorf("%w: %s/%s#%d (%s)", denial, pullRequest.RepoOwner, pullRequest.RepoName, pullRequest.PrNumber, pullRequest.HtmlUrl)
		}
	}
	vcsPullRequests, err := queries.ListVCSPullRequestsByIssue(ctx, issue.ID)
	if err != nil {
		return fmt.Errorf("check linked VCS PRs: %w", err)
	}
	for _, pullRequest := range vcsPullRequests {
		if pullRequest.WorkspaceID == issue.WorkspaceID && !pullRequest.MergedAt.Valid && (pullRequest.State == "open" || pullRequest.State == "draft") {
			return fmt.Errorf("%w: %s/%s#%d (%s)", denial, pullRequest.RepoOwner, pullRequest.RepoName, pullRequest.PrNumber, pullRequest.HtmlUrl)
		}
	}
	if params.Status.String == "approved" && !approvedByHumanDecision {
		return service.ErrAgentIssueApproval
	}
	if category == issuestatus.CategoryDone {
		if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: issue.WorkspaceID, ID: issue.ID}); err != nil {
			return fmt.Errorf("lock issue for decision check: %w", err)
		}
		requests, err := queries.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID})
		if err != nil {
			return fmt.Errorf("check open decision requests: %w", err)
		}
		for _, request := range requests {
			if request.Status == "open" {
				// A top-up card left behind by a new window cannot be approved
				// (stale_window) and must not hold the close.
				if holds, isCard, err := runBudgetCardHolds(ctx, queries, request); err != nil {
					return fmt.Errorf("check run budget card: %w", err)
				} else if isCard && !holds {
					slog.Warn("done guard: ignoring stale run budget card", "request_id", uuidToString(request.ID))
					continue
				}
				return fmt.Errorf("%w: %s; answer or withdraw the request before closing the issue", errAgentIssueOpenDecision, uuidToString(request.ID))
			}
			if request.Status == "answered" {
				answer, err := queries.LockDecisionLiveAnswer(ctx, db.LockDecisionLiveAnswerParams{WorkspaceID: issue.WorkspaceID, ID: request.ID})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("check undelivered decision answer: %w", err)
				}
				if err == nil && !answer.WokenAt.Valid && !deliveryCannotBlockDone(request, answer) {
					return fmt.Errorf("%w: %s; wait for answer delivery or withdraw the request before closing the issue", errAgentIssueOpenDecision, uuidToString(request.ID))
				}
			}
		}
	}
	return nil
}

// staleAnswerAge is how long an answer may wait for delivery before it stops
// blocking done.
const staleAnswerAge = time.Hour

// deliveryCannotBlockDone reports an answered request whose delivery will not
// come, so it must not block the close (CHE-5303). A server:run_budget answer
// is delivered by a run the budget refuses, and any answer over staleAnswerAge
// old is stuck. The skip is logged; the answer stays undelivered.
func deliveryCannotBlockDone(request db.DecisionRequest, answer db.DecisionAnswer) bool {
	budget := strings.HasPrefix(request.RequestFingerprint, serverDecisionFingerprint+"run_budget")
	stale := answer.CreatedAt.Valid && time.Since(answer.CreatedAt.Time) > staleAnswerAge
	if budget || stale {
		slog.Warn("done guard: ignoring undelivered decision answer", "request_id", uuidToString(request.ID), "budget_request", budget, "stale", stale)
	}
	return budget || stale
}

func writeAgentIssueStatusError(writer http.ResponseWriter, err error) bool {
	var refused *decisionEpisodeRefusal
	switch {
	case errors.Is(err, service.ErrAgentIssueApproval):
		writeError(writer, http.StatusForbidden, err.Error())
	case errors.Is(err, errAgentIssueOpenPR), errors.Is(err, errAgentIssueOpenDecision):
		writeError(writer, http.StatusConflict, err.Error())
	case errors.As(err, &refused):
		writeError(writer, http.StatusConflict, err.Error())
	default:
		return false
	}
	return true
}

// verifyHumanDecisionAcceptMove verifies that requestID is an answered human
// decision request on issue with a live, effective member answer whose chosen
// option is a typed accept for approved (CHE-12434).
func verifyHumanDecisionAcceptMove(ctx context.Context, q *db.Queries, issue db.Issue, to string, requestID pgtype.UUID) error {
	if to != "approved" {
		return fmt.Errorf("%w: target status %q is not approved", service.ErrAgentIssueApproval, to)
	}
	req, err := q.LockDecisionRequest(ctx, db.LockDecisionRequestParams{
		WorkspaceID: issue.WorkspaceID,
		ID:          requestID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: human decision request not found", service.ErrAgentIssueApproval)
	}
	if err != nil {
		return err
	}
	if req.IssueID != issue.ID {
		return fmt.Errorf("%w: decision request belongs to another issue", service.ErrAgentIssueApproval)
	}
	if req.Status != "answered" {
		return fmt.Errorf("%w: decision request is %s, not answered", service.ErrAgentIssueApproval, req.Status)
	}
	answer, err := q.LockDecisionLiveAnswer(ctx, db.LockDecisionLiveAnswerParams{
		WorkspaceID: issue.WorkspaceID,
		ID:          requestID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: decision request has no live answer", service.ErrAgentIssueApproval)
	}
	if err != nil {
		return err
	}
	if !answer.AnsweredByUserID.Valid {
		return fmt.Errorf("%w: decision answer was not recorded by a person", service.ErrAgentIssueApproval)
	}
	if _, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      answer.AnsweredByUserID,
		WorkspaceID: issue.WorkspaceID,
	}); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: answering user is not a workspace member", service.ErrAgentIssueApproval)
	} else if err != nil {
		return err
	}
	if answer.EffectiveAt.Valid {
		now, err := q.DecisionDeliveryClock(ctx)
		if err != nil {
			return err
		}
		if answer.EffectiveAt.Time.After(now.Time) {
			return fmt.Errorf("%w: decision answer is not yet effective", service.ErrAgentIssueApproval)
		}
	}
	if !answer.ChosenOptionIndex.Valid {
		return fmt.Errorf("%w: decision answer did not choose an option", service.ErrAgentIssueApproval)
	}
	var options []decisiontx.AskOption
	if err := json.Unmarshal(req.Options, &options); err != nil {
		return fmt.Errorf("%w: invalid decision options", service.ErrAgentIssueApproval)
	}
	idx := int(answer.ChosenOptionIndex.Int32)
	if idx < 0 || idx >= len(options) {
		return fmt.Errorf("%w: chosen option index out of range", service.ErrAgentIssueApproval)
	}
	if !options[idx].ChoosesApproved() {
		return fmt.Errorf("%w: chosen option is not a typed accept for approved", service.ErrAgentIssueApproval)
	}
	return nil
}

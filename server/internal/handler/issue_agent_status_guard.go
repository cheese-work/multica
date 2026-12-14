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
	"github.com/multica-ai/multica/server/internal/util"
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
	return verifyHumanDecisionCandidateCurrent(ctx, q, issue, req)
}

// verifyHumanDecisionCandidateCurrent rejects a cited human approval once the
// review cycle advances or the issue candidate changes after the request was asked.
func verifyHumanDecisionCandidateCurrent(ctx context.Context, q *db.Queries, issue db.Issue, req db.DecisionRequest) error {
	if req.SupersededAt.Valid || req.SupersededByDecisionID.Valid || req.WithdrawnAt.Valid {
		return fmt.Errorf("%w: decision request has been superseded or withdrawn", service.ErrAgentIssueApproval)
	}
	if !req.CreatedAt.Valid {
		return fmt.Errorf("%w: decision request timestamp is missing", service.ErrAgentIssueApproval)
	}
	var cycleBroken, descriptionChanged, attachmentAdded, prChanged bool
	if err := q.Conn().QueryRow(ctx, `
		SELECT
			(
				EXISTS (
					SELECT 1 FROM activity_log al
					WHERE al.issue_id = $1 AND al.created_at > $2
						AND (
							al.action IN ('review_changes_requested', 'review_verdict_stale', 'review_superseded')
							OR (
								al.action = 'status_changed'
								AND al.details->>'to' IS DISTINCT FROM al.details->>'from'
								AND al.details->'trigger'->'cause'->>'kind' IS DISTINCT FROM 'workflow_remap'
								AND (
									al.details->>'from' = $3
									OR al.details->>'to' = 'in_progress'
								)
							)
						)
				)
				OR (
					SELECT count(*) FROM activity_log al
					WHERE al.issue_id = $1 AND al.created_at > $2
						AND al.action = 'status_changed'
						AND al.details->>'to' = $3
						AND al.details->>'from' IS DISTINCT FROM $3
						AND al.details->'trigger'->'cause'->>'kind' IS DISTINCT FROM 'workflow_remap'
				) > 1
			),
			EXISTS (
				SELECT 1 FROM issue_description_revision r
				WHERE r.issue_id = $1 AND r.created_at > $2
			),
			EXISTS (
				SELECT 1 FROM attachment a
				WHERE a.issue_id = $1 AND a.created_at > $2
			),
			(
				EXISTS (
					SELECT 1 FROM issue_pull_request ipr
					WHERE ipr.issue_id = $1 AND ipr.linked_at > $2
				)
				OR EXISTS (
					SELECT 1 FROM issue_vcs_pull_request ivpr
					WHERE ivpr.issue_id = $1 AND ivpr.linked_at > $2
				)
				OR EXISTS (
					SELECT 1 FROM issue_pr_event e
					WHERE e.issue_id = $1 AND e.kind IN ('head_changed', 'closed')
						AND (e.created_at > $2 OR e.observed_at > $2)
				)
			)
	`, issue.ID, req.CreatedAt, issue.Status).Scan(&cycleBroken, &descriptionChanged, &attachmentAdded, &prChanged); err != nil {
		return err
	}
	switch {
	case cycleBroken:
		return fmt.Errorf("%w: decision request predates the current review cycle", service.ErrAgentIssueApproval)
	case descriptionChanged:
		return fmt.Errorf("%w: issue description changed after decision request", service.ErrAgentIssueApproval)
	case attachmentAdded:
		return fmt.Errorf("%w: issue attachments changed after decision request", service.ErrAgentIssueApproval)
	case prChanged:
		return fmt.Errorf("%w: pull request candidate changed after decision request", service.ErrAgentIssueApproval)
	}
	if req.SourceCommentID.Valid {
		var content string
		var updatedAt, deletedAt pgtype.Timestamptz
		err := q.Conn().QueryRow(ctx, `
			SELECT content, updated_at, deleted_at
			FROM comment
			WHERE workspace_id = $1 AND id = $2
		`, issue.WorkspaceID, req.SourceCommentID).Scan(&content, &updatedAt, &deletedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: decision source comment no longer exists", service.ErrAgentIssueApproval)
		}
		if err != nil {
			return err
		}
		if deletedAt.Valid || (req.SourceContentSnapshot != "" && content != req.SourceContentSnapshot) || (updatedAt.Valid && updatedAt.Time.After(req.CreatedAt.Time)) {
			return fmt.Errorf("%w: decision source comment changed after decision request", service.ErrAgentIssueApproval)
		}
	}
	if len(req.AskJson) > 0 {
		var ask struct {
			Artifacts []decisiontx.Artifact `json:"artifacts"`
		}
		if err := json.Unmarshal(req.AskJson, &ask); err == nil {
			for _, art := range ask.Artifacts {
				artID, err := util.ParseUUID(art.AttachmentID)
				if err != nil {
					return fmt.Errorf("%w: invalid approved artifact attachment id", service.ErrAgentIssueApproval)
				}
				var attIssueID, revisionRoot pgtype.UUID
				var revision int32
				var sha256 string
				err = q.Conn().QueryRow(ctx, `
					SELECT issue_id, revision, revision_root, sha256
					FROM attachment
					WHERE workspace_id = $1 AND id = $2
				`, issue.WorkspaceID, artID).Scan(&attIssueID, &revision, &revisionRoot, &sha256)
				if errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("%w: approved artifact attachment no longer exists", service.ErrAgentIssueApproval)
				}
				if err != nil {
					return err
				}
				if attIssueID != issue.ID || sha256 != art.SHA256 {
					return fmt.Errorf("%w: approved artifact no longer matches the issue candidate", service.ErrAgentIssueApproval)
				}
				chainID := artID
				if revisionRoot.Valid {
					chainID = revisionRoot
				}
				var hasNewer bool
				if err := q.Conn().QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM attachment later
						WHERE later.workspace_id = $1
							AND later.id <> $2
							AND (later.revision_root = $3 OR later.revision_of = $2)
							AND (later.revision > $4 OR later.created_at > $5)
					)
				`, issue.WorkspaceID, artID, chainID, revision, req.CreatedAt).Scan(&hasNewer); err != nil {
					return err
				}
				if hasNewer {
					return fmt.Errorf("%w: approved artifact has a newer revision", service.ErrAgentIssueApproval)
				}
			}
		}
	}
	return nil
}

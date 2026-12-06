package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/commentguard"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const decisionReasonSupersededByPRMerge = "superseded_by_pr_merge"

func supersedeWithdrawReason(reason string) string {
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		return decisionReasonSupersededByPRMerge
	}
	if trimmed == decisionReasonSupersededByPRMerge || strings.HasPrefix(trimmed, decisionReasonSupersededByPRMerge+":") {
		return trimmed
	}
	out := decisionReasonSupersededByPRMerge + ": " + trimmed
	if len(out) <= 2000 {
		return out
	}
	out = out[:2000]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return strings.TrimRight(out, " ")
}

// mergedDefaultBranchPRs reports whether the issue has at least one linked
// delivery PR and every linked delivery PR is a GitHub PR merged into its
// repository's recorded default branch.
func mergedDefaultBranchPRs(ctx context.Context, queries *db.Queries, issue db.Issue) ([]db.GithubPullRequest, bool, error) {
	linked, err := queries.ListIssueLinkedPullRequestStates(ctx, issue.ID)
	if err != nil || len(linked) == 0 {
		return nil, false, err
	}
	mergedPRs := make([]db.GithubPullRequest, 0, len(linked))
	for _, row := range linked {
		if row.Provider != "github" || row.State != "merged" {
			return nil, false, nil
		}
		ghPR, err := queries.GetGitHubPullRequestByID(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if ghPR.WorkspaceID != issue.WorkspaceID || ghPR.State != "merged" || ghPR.BaseRef == "" || ghPR.DefaultBranch == "" || ghPR.BaseRef != ghPR.DefaultBranch {
			return nil, false, nil
		}
		mergedPRs = append(mergedPRs, ghPR)
	}
	return mergedPRs, true, nil
}

// latestActiveMergedEntryAt returns the timestamp when the issue most recently
// entered "merged" without moving out since, so post-merge asks opened after
// entering "merged" are never misclassified as moot pre-merge cards.
func latestActiveMergedEntryAt(ctx context.Context, queries *db.Queries, issueID pgtype.UUID) (time.Time, bool, error) {
	rows, err := queries.ListActivitiesForIssue(ctx, db.ListActivitiesForIssueParams{IssueID: issueID, Limit: 200})
	if err != nil {
		return time.Time{}, false, err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Action != "status_changed" {
			continue
		}
		var details struct {
			To string `json:"to"`
		}
		if json.Unmarshal(rows[i].Details, &details) != nil {
			return time.Time{}, false, nil
		}
		if details.To == statusMerged && rows[i].CreatedAt.Valid {
			return rows[i].CreatedAt.Time, true, nil
		}
		return time.Time{}, false, nil
	}
	return time.Time{}, false, nil
}

// isPreMergeReviewDecisionCard reports whether req is a moot pre-merge human
// review/merge ask superseded once the issue's delivery PRs merge into the
// repository's default branch.
func isPreMergeReviewDecisionCard(ctx context.Context, queries *db.Queries, req db.DecisionRequest, mergedPRs []db.GithubPullRequest, mergedEnteredAt time.Time, hasMergedEntry bool) (bool, error) {
	if req.Authority != "human" || req.Origin != "asked" || isServerDecision(req) {
		return false, nil
	}
	if req.Kind != "" && req.Kind != "decision" {
		return false, nil
	}
	if req.ProposalFingerprint.Valid || req.BatchID.Valid || len(req.CoversRequestIds) > 0 {
		return false, nil
	}
	if req.EscalationClass != "reversible" && req.EscalationClass != "product_direction" {
		return false, nil
	}
	if hasMergedEntry && req.CreatedAt.Valid && req.CreatedAt.Time.After(mergedEnteredAt) {
		return false, nil
	}
	if req.DecisionIntentID.Valid {
		intent, err := queries.GetDecisionIntent(ctx, db.GetDecisionIntentParams{WorkspaceID: req.WorkspaceID, ID: req.DecisionIntentID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if err == nil && intent.TaskID.Valid {
			task, err := queries.GetAgentTask(ctx, intent.TaskID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return false, err
			}
			if err == nil && task.WorkflowStep.Valid && task.WorkflowStep.String == statusMerged {
				return false, nil
			}
		}
	}
	if _, err := queries.GetDecisionActionByRequest(ctx, db.GetDecisionActionByRequestParams{DecisionRequestID: req.ID, WorkspaceID: req.WorkspaceID}); err == nil {
		return false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}

	question := req.Ask
	if len(req.AskJson) > 0 {
		var parsed decisiontx.Ask
		if err := json.Unmarshal(req.AskJson, &parsed); err != nil {
			return false, nil
		}
		if parsed.Topic != "" || parsed.Waiver != nil || len(parsed.SettingsNeeded) > 0 || len(parsed.Artifacts) > 0 || len(parsed.HumanSteps) > 0 || len(parsed.Steps) > 0 || parsed.WhyHuman != "" || len(parsed.CoversIssueIDs) > 0 {
			return false, nil
		}
		for _, opt := range parsed.Options {
			if opt.Action != nil || opt.Design != nil || opt.AfterChoice == "human_steps" || opt.OptionKey != "" {
				return false, nil
			}
		}
		if strings.TrimSpace(parsed.Decision) != "" {
			question = parsed.Decision
		}
	}
	return questionMatchesPreMergePRReview(question, mergedPRs), nil
}

func questionMatchesPreMergePRReview(question string, mergedPRs []db.GithubPullRequest) bool {
	lower := strings.ToLower(strings.TrimSpace(question))
	if lower == "" {
		return false
	}
	words := tokenizeDecisionWords(lower)
	for _, excluded := range []string{"deploy", "deployment", "rollout", "rollback", "waive", "waiver", "post-merge", "post_merge", "follow-up", "followup"} {
		if strings.Contains(excluded, "-") || strings.Contains(excluded, "_") {
			if strings.Contains(lower, excluded) {
				return false
			}
			continue
		}
		if slices.Contains(words, excluded) {
			return false
		}
	}
	hasReviewAction := false
	for _, action := range []string{"merge", "accept", "approve", "review", "ship", "land"} {
		if slices.Contains(words, action) {
			hasReviewAction = true
			break
		}
	}
	if !hasReviewAction {
		return false
	}
	for _, pr := range mergedPRs {
		num := fmt.Sprintf("%d", pr.PrNumber)
		if strings.Contains(lower, "#"+num) || strings.Contains(lower, "pull/"+num) || strings.Contains(lower, "pulls/"+num) {
			return true
		}
		if pr.HtmlUrl != "" && strings.Contains(lower, strings.ToLower(pr.HtmlUrl)) {
			return true
		}
		if len(pr.HeadSha) >= 7 && strings.Contains(lower, strings.ToLower(pr.HeadSha[:7])) {
			return true
		}
	}
	return slices.Contains(words, "pr") || strings.Contains(lower, "pull request") || strings.Contains(lower, "final review") || strings.Contains(lower, "in_review")
}

func tokenizeDecisionWords(lower string) []string {
	return strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// lockBoundDecisionWaitPreRequest acquires the episode locks that precede
// LockDecisionRequest in the decision lock hierarchy when an open decision_wait
// binds requestID.
func lockBoundDecisionWaitPreRequest(ctx context.Context, queries *db.Queries, workspaceID, requestID pgtype.UUID) (db.DecisionWait, bool, error) {
	wait, err := queries.GetBindingDecisionWait(ctx, db.GetBindingDecisionWaitParams{WorkspaceID: workspaceID, RequestID: requestID})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.DecisionWait{}, false, nil
	}
	if err != nil {
		return db.DecisionWait{}, false, err
	}
	intentIDs := append([]pgtype.UUID(nil), wait.IntentIds...)
	sortUUIDs(intentIDs)
	for _, intentID := range intentIDs {
		if _, err := queries.LockDecisionIntent(ctx, db.LockDecisionIntentParams{WorkspaceID: workspaceID, ID: intentID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return db.DecisionWait{}, false, err
		}
		if slices.Contains(wait.GroupAckIntentIds, intentID) {
			if _, err := queries.LockDecisionDeliveryTargets(ctx, db.LockDecisionDeliveryTargetsParams{WorkspaceID: workspaceID, ID: intentID}); err != nil {
				return db.DecisionWait{}, false, err
			}
		}
	}
	return wait, true, nil
}

// lockRequestsAndBoundWait locks requestID (and any sibling requests bound by
// wait in UUID order), then locks bound answers and wait itself.
func lockRequestsAndBoundWait(ctx context.Context, queries *db.Queries, workspaceID, requestID pgtype.UUID, wait db.DecisionWait, hasWait bool) (db.DecisionRequest, db.DecisionWait, bool, error) {
	if !hasWait {
		current, err := queries.LockDecisionRequest(ctx, db.LockDecisionRequestParams{WorkspaceID: workspaceID, ID: requestID})
		return current, db.DecisionWait{}, false, err
	}
	reqIDs := append([]pgtype.UUID(nil), wait.RequestIds...)
	if !slices.Contains(reqIDs, requestID) {
		reqIDs = append(reqIDs, requestID)
	}
	sortUUIDs(reqIDs)
	var current db.DecisionRequest
	foundCurrent := false
	for _, id := range reqIDs {
		locked, err := queries.LockDecisionRequest(ctx, db.LockDecisionRequestParams{WorkspaceID: workspaceID, ID: id})
		if err != nil {
			if id != requestID && errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return db.DecisionRequest{}, db.DecisionWait{}, false, err
		}
		if id == requestID {
			current = locked
			foundCurrent = true
		}
	}
	if !foundCurrent {
		return db.DecisionRequest{}, db.DecisionWait{}, false, pgx.ErrNoRows
	}
	answers, err := queries.ListDecisionWaitAnswers(ctx, db.ListDecisionWaitAnswersParams{WorkspaceID: workspaceID, RequestIds: wait.RequestIds})
	if err != nil {
		return db.DecisionRequest{}, db.DecisionWait{}, false, err
	}
	for _, answer := range answers {
		if _, err := queries.LockDecisionAnswer(ctx, db.LockDecisionAnswerParams{WorkspaceID: workspaceID, ID: answer.ID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return db.DecisionRequest{}, db.DecisionWait{}, false, err
		}
	}
	lockedWait, err := queries.LockDecisionWait(ctx, db.LockDecisionWaitParams{WorkspaceID: workspaceID, ID: wait.ID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && lockedWait.ClosedAt.Valid) {
		return current, db.DecisionWait{}, false, nil
	}
	if err != nil {
		return db.DecisionRequest{}, db.DecisionWait{}, false, err
	}
	return current, lockedWait, true, nil
}

// settleBoundDecisionWaitIfMoot closes lockedWait with superseded_by_pr_merge
// once every bound request is settled with no live answer, pending retraction,
// or pending re-ask, preventing a spurious continuation run for the pre-merge
// reviewer after the PR has merged.
func settleBoundDecisionWaitIfMoot(ctx context.Context, queries *db.Queries, lockedWait db.DecisionWait) error {
	workspaceID := lockedWait.WorkspaceID
	requests, err := queries.ListDecisionWaitRequests(ctx, db.ListDecisionWaitRequestsParams{WorkspaceID: workspaceID, RequestIds: lockedWait.RequestIds})
	if err != nil {
		return err
	}
	for _, req := range requests {
		if req.Status == "open" || req.Status == "answered" || episodePendingReask(req) {
			return nil
		}
	}
	answers, err := queries.ListDecisionWaitAnswers(ctx, db.ListDecisionWaitAnswersParams{WorkspaceID: workspaceID, RequestIds: lockedWait.RequestIds})
	if err != nil {
		return err
	}
	for _, ans := range answers {
		if episodeLiveAnswer(ans) || episodePendingRetraction(ans) {
			return nil
		}
	}
	intents, err := queries.ListDecisionWaitIntents(ctx, db.ListDecisionWaitIntentsParams{WorkspaceID: workspaceID, IntentIds: lockedWait.IntentIds})
	if err != nil {
		return err
	}
	rows, err := queries.ClaimDecisionWait(ctx, db.ClaimDecisionWaitParams{
		WorkspaceID: workspaceID,
		ID:          lockedWait.ID,
		CloseReason: pgtype.Text{String: decisionReasonSupersededByPRMerge, Valid: true},
	})
	if err != nil || rows == 0 {
		return err
	}
	for _, intent := range intents {
		if slices.Contains(lockedWait.GroupAckIntentIds, intent.ID) && !intent.GroupWokenAt.Valid {
			if _, err := queries.AcknowledgeDecisionGroupWake(ctx, db.AcknowledgeDecisionGroupWakeParams{WorkspaceID: workspaceID, ID: intent.ID}); err != nil {
				return err
			}
		}
	}
	return nil
}

// settlePreMergeDecisionsOnPRMerge withdraws open pre-merge review/merge asks
// on issueID when all delivery PRs linked to issueID have merged into their
// repository's default branch. The caller notifies DecisionWorker after its
// status transition completes so an asynchronous unpark sweep cannot race the
// PR-merge status move.
func (h *Handler) settlePreMergeDecisionsOnPRMerge(ctx context.Context, workspaceID, issueID pgtype.UUID) (bool, error) {
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: issueID, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if issue.Status == issuestatus.Done || issue.Status == issuestatus.Cancelled || issue.TriageState.Valid {
		return false, nil
	}
	mergedPRs, allMergedDefault, err := mergedDefaultBranchPRs(ctx, h.Queries, issue)
	if err != nil || !allMergedDefault {
		return false, err
	}
	requests, err := h.Queries.ListDecisionRequestsByIssue(ctx, db.ListDecisionRequestsByIssueParams{WorkspaceID: workspaceID, IssueID: issueID})
	if err != nil {
		return false, err
	}
	mergedEnteredAt, hasMergedEntry, err := latestActiveMergedEntryAt(ctx, h.Queries, issueID)
	if err != nil {
		return false, err
	}
	var candidates []db.DecisionRequest
	for _, req := range requests {
		if req.Status != "open" {
			continue
		}
		match, err := isPreMergeReviewDecisionCard(ctx, h.Queries, req, mergedPRs, mergedEnteredAt, hasMergedEntry)
		if err != nil {
			return false, err
		}
		if match {
			candidates = append(candidates, req)
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	wsStr := uuidToString(workspaceID)
	anySettled := false
	for _, candidate := range candidates {
		result, settled, err := h.withdrawSupersededPreMergeDecisionTx(ctx, candidate)
		if err != nil {
			return anySettled, err
		}
		if settled {
			anySettled = true
			h.publishDecisionWithdrawal(wsStr, result)
		}
	}
	return anySettled, nil
}

func (h *Handler) withdrawSupersededPreMergeDecisionTx(ctx context.Context, located db.DecisionRequest) (decisionRequestResult, bool, error) {
	empty := decisionRequestResult{}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return empty, false, err
	}
	defer tx.Rollback(ctx)
	queries := h.Queries.WithTx(tx)

	if _, err := queries.LockWorkspaceForChatSessionCreate(ctx, located.WorkspaceID); err != nil {
		return empty, false, err
	}
	if _, err := queries.LockDecisionSession(ctx, db.LockDecisionSessionParams{WorkspaceID: located.WorkspaceID, ID: located.ChatSessionID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, false, nil
	} else if err != nil {
		return empty, false, err
	}
	if _, err := queries.LockDecisionAskingAgent(ctx, db.LockDecisionAskingAgentParams{WorkspaceID: located.WorkspaceID, ID: located.AskingAgentID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return empty, false, err
	}
	root, err := commentguard.LockThreadForReplyAndLoadRoot(ctx, queries, located.WorkspaceID, located.IssueCommentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return empty, false, err
	}
	if _, err := queries.LockDecisionIssue(ctx, db.LockDecisionIssueParams{WorkspaceID: located.WorkspaceID, ID: located.IssueID}); err != nil {
		return empty, false, err
	}
	if _, err := queries.LockDecisionMember(ctx, db.LockDecisionMemberParams{WorkspaceID: located.WorkspaceID, UserID: located.HumanUserID}); errors.Is(err, pgx.ErrNoRows) {
		return empty, false, nil
	} else if err != nil {
		return empty, false, err
	}
	wait, hasWait, err := lockBoundDecisionWaitPreRequest(ctx, queries, located.WorkspaceID, located.ID)
	if err != nil {
		return empty, false, err
	}
	current, lockedWait, hasLockedWait, err := lockRequestsAndBoundWait(ctx, queries, located.WorkspaceID, located.ID, wait, hasWait)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, false, nil
	}
	if err != nil {
		return empty, false, err
	}
	if current.Status != "open" || current.Origin != "asked" {
		return empty, false, nil
	}
	issue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: current.IssueID, WorkspaceID: current.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, false, nil
	}
	if err != nil {
		return empty, false, err
	}
	if issue.Status == issuestatus.Done || issue.Status == issuestatus.Cancelled || issue.TriageState.Valid {
		return empty, false, nil
	}
	mergedPRs, allMergedDefault, err := mergedDefaultBranchPRs(ctx, queries, issue)
	if err != nil || !allMergedDefault {
		return empty, false, err
	}
	mergedEnteredAt, hasMergedEntry, err := latestActiveMergedEntryAt(ctx, queries, issue.ID)
	if err != nil {
		return empty, false, err
	}
	match, err := isPreMergeReviewDecisionCard(ctx, queries, current, mergedPRs, mergedEnteredAt, hasMergedEntry)
	if err != nil || !match {
		return empty, false, err
	}

	result, err := withdrawOpenDecision(ctx, queries, current, root, decisionReasonSupersededByPRMerge, "agent", current.AskingAgentID, pgtype.UUID{}, pgtype.UUID{})
	if err != nil {
		return empty, false, err
	}
	if hasLockedWait {
		if err := settleBoundDecisionWaitIfMoot(ctx, queries, lockedWait); err != nil {
			return empty, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return empty, false, err
	}
	return result, true, nil
}

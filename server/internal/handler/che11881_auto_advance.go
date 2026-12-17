package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	statusInReview                   = "in_review"
	settingAutoAdvanceInReview       = "auto_advance_in_review"
	settingMergedAutoClose           = "merged_auto_close"
	activityAutoAdvanceInReviewWould = "auto_advance_in_review_would_advance"
)

func validateAutoAdvanceAndMergedAutoCloseSettings(value any) error {
	settings, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{settingAutoAdvanceInReview, settingMergedAutoClose} {
		rawVal, exists := settings[key]
		if !exists || rawVal == nil {
			continue
		}
		encoded, err := json.Marshal(rawVal)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if err := decisionaction.ValidateModeSetting(key, encoded); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) workspaceAutomationMode(ctx context.Context, workspaceID pgtype.UUID, key string) string {
	ws, err := h.Queries.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return "off"
	}
	if len(ws.Settings) == 0 {
		return "block"
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal(ws.Settings, &settings) != nil {
		return "off"
	}
	raw, set := settings[key]
	if !set || len(raw) == 0 || string(raw) == "null" {
		return "block"
	}
	var setting struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(raw, &setting) != nil || (setting.Mode != "off" && setting.Mode != "warn" && setting.Mode != "block") {
		return "off"
	}
	return setting.Mode
}

// ── Part A: Server Auto-Advance to in_review ────────────────────────────────

// autoAdvanceIssueToInReviewUnlessHalted runs Part A under the GitHub dispatch
// halt shared lock when CI checks settle green on a linked PR. Returns true if
// it moved the issue to in_review (so CI-advance and green wakeups stand down).
func (h *Handler) autoAdvanceIssueToInReviewUnlessHalted(ctx context.Context, pr db.GithubPullRequest, issueID pgtype.UUID) bool {
	if pr.SnapshotHeadSha == "" || pr.SnapshotHeadSha != pr.HeadSha || !pr.HeadRepoSame {
		return false
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		slog.Warn("auto-advance in_review: lock failed", "err", err, "issue_id", uuidToString(issueID))
		return false
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := h.Queries.WithTx(tx)
	if err := q.LockGitHubDispatchHaltShared(ctx, pr.WorkspaceID); err != nil {
		slog.Warn("auto-advance in_review: lock failed", "err", err, "issue_id", uuidToString(issueID))
		return false
	}
	if halted, err := q.GitHubDispatchHalted(ctx, db.GitHubDispatchHaltedParams{
		WorkspaceID: pr.WorkspaceID, RepoOwner: pr.RepoOwner, RepoName: pr.RepoName,
	}); err != nil || halted {
		return false
	}
	return h.autoAdvanceIssueToInReview(ctx, issueID, pr.SnapshotHeadSha)
}

// autoAdvanceIssueToInReviewOnPassComment runs Part A immediately when an agent
// posts a PASS verdict comment on an issue whose PR checks are already green.
func (h *Handler) autoAdvanceIssueToInReviewOnPassComment(ctx context.Context, issue db.Issue, headSHA string) bool {
	if headSHA == "" {
		return false
	}
	prs, err := h.Queries.ListPullRequestsByIssue(ctx, issue.ID)
	if err != nil {
		return false
	}
	opened := openPRsAfterSuperseded(prs, headSHA)
	if len(opened) != 1 {
		return false
	}
	openPR := &opened[0]
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := h.Queries.WithTx(tx)
	if err := q.LockGitHubDispatchHaltShared(ctx, issue.WorkspaceID); err != nil {
		return false
	}
	if halted, err := q.GitHubDispatchHalted(ctx, db.GitHubDispatchHaltedParams{
		WorkspaceID: issue.WorkspaceID, RepoOwner: openPR.RepoOwner, RepoName: openPR.RepoName,
	}); err != nil || halted {
		return false
	}
	return h.autoAdvanceIssueToInReview(ctx, issue.ID, headSHA)
}

func (h *Handler) autoAdvanceIssueToInReview(ctx context.Context, issueID pgtype.UUID, headSHA string) bool {
	if headSHA == "" {
		return false
	}
	issue, err := h.Queries.GetIssue(ctx, issueID)
	if err != nil || issue.TriageState.Valid || (!issue.ProjectID.Valid && !issue.WorkflowID.Valid) {
		return false
	}
	mode := h.workspaceAutomationMode(ctx, issue.WorkspaceID, settingAutoAdvanceInReview)
	if mode == "off" {
		return false
	}
	if issue.ProjectID.Valid {
		projStatus, err := h.Queries.GetIssueProjectStatus(ctx, issue.ID)
		if err != nil || service.ProjectInactive(projStatus) {
			return false
		}
	}
	def, err := h.issueWorkflowDef(ctx, issue)
	if err != nil || def == nil {
		return false
	}
	inReviewStep, ok := def.Step(statusInReview)
	if !ok {
		return false
	}
	if err := assertIssueStatusStillActive(ctx, h.Queries, issue.WorkspaceID, statusInReview); err != nil {
		return false
	}

	switch issue.Status {
	case "in_progress", statusAgentReview:
	case issuestatus.Blocked:
		if !h.isCIBlockedOnly(ctx, issue) {
			return false
		}
	default:
		return false
	}

	if openChildren, err := h.hasOpenChildren(ctx, issue); err != nil || openChildren {
		return false
	}
	if openDecision, err := h.Queries.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
	}); err != nil || openDecision {
		return false
	}
	if hasCheeseStopLine(issue.Description.String) {
		return false
	}
	if hasBlockers, err := h.issueHasOpenBlockers(ctx, issue.WorkspaceID, issue.ID); err != nil || hasBlockers {
		return false
	}

	pr, ok := h.singleGreenOpenPR(ctx, issue.ID, headSHA)
	if !ok {
		return false
	}

	verdictCommentID, ok := h.verifiedCrossLabPassOnHead(ctx, issue, pr, headSHA)
	if !ok {
		return false
	}
	if mode == "warn" {
		h.recordActivityJSON(ctx, issue.ID, "system", "", activityAutoAdvanceInReviewWould, map[string]any{
			"head_sha":   headSHA,
			"verdict_id": verdictCommentID,
			"pr_number":  pr.PrNumber,
		})
		return false
	}

	// Check conflict-watch arming eligibility BEFORE hitting GitHub, prepare GitHub PR
	// (undraft + CODEOWNERS), then persist the conflict watch and status change together
	// atomically so a refused transition leaves zero orphan wakeups.
	hasConflictWatch, watchAgentID, watchMemberID, err := h.planPRConflictsWakeup(ctx, issue, pr)
	if err != nil {
		slog.Warn("auto-advance in_review: cannot resolve conflicts wakeup actors", "err", err, "issue_id", uuidToString(issue.ID))
		return false
	}
	if err := h.prepareGitHubPRForInReview(ctx, pr, inReviewStep); err != nil {
		slog.Warn("auto-advance in_review: github pr preparation failed", "err", err, "issue_id", uuidToString(issue.ID), "pr_number", pr.PrNumber)
		return false
	}

	receiptText := fmt.Sprintf(
		"Auto-advanced to `in_review`: CI green and verified cross-lab PASS (%s) on head `%s`; PR #%d ready and conflict watch armed.",
		verdictCommentID, headSHA, pr.PrNumber,
	)
	var createdComment *db.Comment
	recovery := &edgeRecoveryHook{
		afterWrite: func(ctx context.Context, q *db.Queries, updated db.Issue, _ *db.ActivityLog, _ pgtype.UUID) error {
			if !hasConflictWatch {
				if _, err := q.CreateIssueWakeup(ctx, db.CreateIssueWakeupParams{
					ID:          dbid.NewV7(),
					WorkspaceID: updated.WorkspaceID,
					IssueID:     updated.ID,
					AgentID:     watchAgentID,
					CreatedBy:   watchMemberID,
					Instruction: "Resolve merge conflicts on linked pull request (mergeable CONFLICTING/DIRTY).",
					Kind:        "event",
					Mode:        "continuous",
					EventTypes:  []string{},
					Timezone:    "UTC",
					Condition:   []byte(`{"type":"pull_request","event":"conflicts"}`),
					WatchInputs: []string{"pr"},
				}); err != nil {
					return err
				}
			}
			row, err := q.CreateComment(ctx, db.CreateCommentParams{
				ID:          dbid.NewV7(),
				IssueID:     updated.ID,
				WorkspaceID: updated.WorkspaceID,
				AuthorType:  "system",
				AuthorID:    pgtype.UUID{Valid: true},
				Content:     receiptText,
				Type:        "system",
			})
			if err != nil {
				return err
			}
			c := row.Comment()
			createdComment = &c
			return nil
		},
	}

	extra := map[string]any{
		"head_sha":     headSHA,
		"verdict_id":   verdictCommentID,
		"auto_advance": true,
	}
	guard := func(ctx context.Context, q *db.Queries) (bool, error) {
		current, err := q.GetIssue(ctx, issue.ID)
		if err != nil || current.Status != issue.Status {
			return false, nil
		}
		th := h.onQueries(q)
		if openChildren, err := th.hasOpenChildren(ctx, current); err != nil || openChildren {
			return false, err
		}
		return true, nil
	}

	moved, _, _, err := h.tryMoveIssueOnEdgeWithRecovery(
		ctx, issue, statusInReview, "ci_green_advance", extra, inReviewStep.HandsOff(),
		workflowCaller{}, guard, recovery,
	)
	if err != nil || !moved {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("auto-advance in_review: status transition failed", "err", err, "issue_id", uuidToString(issue.ID))
		}
		return false
	}
	if createdComment != nil {
		h.publishSystemCommentCreated(issue, *createdComment)
	}
	return true
}

func (h *Handler) issueHasOpenBlockers(ctx context.Context, workspaceID, issueID pgtype.UUID) (bool, error) {
	if h.DB == nil {
		return false, nil
	}
	var blocked bool
	err := h.DB.QueryRow(ctx, `SELECT issue_has_open_blockers($1, $2)`, workspaceID, issueID).Scan(&blocked)
	return blocked, err
}

func (h *Handler) isCIBlockedOnly(ctx context.Context, issue db.Issue) bool {
	blockedOn := metadataString(issue.Metadata, blockedOnMetadataKey)
	if blockedOn != "" {
		return blockedOn == "pr:checks"
	}
	if h.DB == nil {
		return false
	}
	// Accept unset blocked_on only when the issue holds a live pr:checks wakeup or
	// the move into blocked explicitly named CI checks.
	var hasCIWatch bool
	err := h.DB.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM issue_wakeup w
			WHERE w.issue_id = $1 AND w.enabled AND w.disabled_at IS NULL
			  AND (w.expires_at IS NULL OR w.expires_at > now())
			  AND (w.max_fires IS NULL OR w.fire_count < w.max_fires)
			  AND w.kind = 'event'
			  AND w.condition->>'type' = 'pull_request'
			  AND w.condition->>'event' = 'checks_finished'
		)`, issue.ID).Scan(&hasCIWatch)
	if err == nil && hasCIWatch {
		return true
	}
	var details json.RawMessage
	err = h.DB.QueryRow(ctx, `
		SELECT details FROM activity_log
		WHERE issue_id = $1 AND action = 'status_changed' AND details->>'to' = 'blocked'
		ORDER BY created_at DESC, id DESC LIMIT 1`, issue.ID).Scan(&details)
	if err != nil {
		return false
	}
	var parsed struct {
		BlockedOn string `json:"blocked_on"`
		Trigger   struct {
			Cause struct {
				Ref map[string]string `json:"ref"`
			} `json:"cause"`
		} `json:"trigger"`
	}
	if json.Unmarshal(details, &parsed) != nil {
		return false
	}
	if parsed.BlockedOn == "pr:checks" {
		return true
	}
	guard := parsed.Trigger.Cause.Ref["guard"]
	return strings.HasPrefix(guard, "pr.checks_")
}

// openPRsAfterSuperseded returns the open or draft PRs that still count when an
// issue advances on headSHA. When exactly one open PR carries the head the
// verdict signed, the drafts it supersedes (same rule as the cleanup: agent
// drafts in the same repository with closing links, created earlier) are left
// out, so a leftover duplicate cannot stop a passed issue. Any other open PR,
// including a draft in another repository, still counts.
func openPRsAfterSuperseded(rows []db.ListPullRequestsByIssueRow, headSHA string) []db.ListPullRequestsByIssueRow {
	var opened, signed []db.ListPullRequestsByIssueRow
	for _, row := range rows {
		if row.State != "open" && row.State != "draft" {
			continue
		}
		opened = append(opened, row)
		if headSHA != "" && row.HeadSha == headSHA {
			signed = append(signed, row)
		}
	}
	if len(signed) != 1 {
		return opened
	}
	candidates := make([]supersedeCandidate, 0, len(opened))
	for _, row := range opened {
		candidates = append(candidates, supersedeCandidateFromRow(row))
	}
	dropped := map[pgtype.UUID]bool{}
	for _, c := range supersededDrafts(supersedeCandidateFromRow(signed[0]), candidates) {
		dropped[c.ID] = true
	}
	kept := make([]db.ListPullRequestsByIssueRow, 0, len(opened))
	for _, row := range opened {
		if !dropped[row.ID] {
			kept = append(kept, row)
		}
	}
	return kept
}

func (h *Handler) singleGreenOpenPR(ctx context.Context, issueID pgtype.UUID, headSHA string) (db.ListPullRequestsByIssueRow, bool) {
	vcsRows, err := h.Queries.ListVCSPullRequestsByIssue(ctx, issueID)
	if err != nil {
		return db.ListPullRequestsByIssueRow{}, false
	}
	for _, r := range vcsRows {
		if r.State != "merged" && r.State != "closed" {
			return db.ListPullRequestsByIssueRow{}, false
		}
	}
	rows, err := h.Queries.ListPullRequestsByIssue(ctx, issueID)
	if err != nil {
		return db.ListPullRequestsByIssueRow{}, false
	}
	opened := openPRsAfterSuperseded(rows, headSHA)
	if len(opened) != 1 {
		return db.ListPullRequestsByIssueRow{}, false
	}
	pr := opened[0]
	fullPR, err := h.Queries.GetGitHubPullRequestByID(ctx, pr.ID)
	if err != nil || !fullPR.HeadRepoSame || pr.HeadSha == "" || pr.HeadSha != headSHA || pr.SnapshotHeadSha != headSHA {
		return db.ListPullRequestsByIssueRow{}, false
	}
	if pr.ChecksRollupState.String != "SUCCESS" {
		return db.ListPullRequestsByIssueRow{}, false
	}
	if pr.ApiMergeable.String == "CONFLICTING" || pr.ApiMergeStateStatus.String == "DIRTY" {
		return db.ListPullRequestsByIssueRow{}, false
	}
	if h.DB == nil {
		return db.ListPullRequestsByIssueRow{}, false
	}
	checkRows, err := h.DB.Query(ctx, `
		SELECT status, COALESCE(conclusion, ''), is_status_context
		FROM github_pull_request_check_run
		WHERE pr_id = $1 AND head_sha = $2`, pr.ID, headSHA)
	if err != nil {
		return db.ListPullRequestsByIssueRow{}, false
	}
	defer checkRows.Close()
	hasSuccessCheckRun := false
	for checkRows.Next() {
		var status, conclusion string
		var isStatus bool
		if err := checkRows.Scan(&status, &conclusion, &isStatus); err != nil {
			return db.ListPullRequestsByIssueRow{}, false
		}
		if status != "completed" {
			return db.ListPullRequestsByIssueRow{}, false
		}
		if isStatus {
			if conclusion != "success" {
				return db.ListPullRequestsByIssueRow{}, false
			}
			continue
		}
		switch conclusion {
		case "success":
			hasSuccessCheckRun = true
		case "neutral", "skipped":
		default:
			return db.ListPullRequestsByIssueRow{}, false
		}
	}
	if err := checkRows.Err(); err != nil || !hasSuccessCheckRun {
		return db.ListPullRequestsByIssueRow{}, false
	}
	return pr, true
}

func (h *Handler) verifiedCrossLabPassOnHead(ctx context.Context, issue db.Issue, pr db.ListPullRequestsByIssueRow, headSHA string) (string, bool) {
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return "", false
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	qtx := h.Queries.WithTx(tx)

	cand := service.MergeCandidate{
		WorkspaceID: issue.WorkspaceID,
		IssueID:     issue.ID,
		Owner:       pr.RepoOwner,
		Repo:        pr.RepoName,
		Number:      pr.PrNumber,
		HeadSHA:     headSHA,
	}
	commentID, verdictAt, ok, err := service.CrossLabPassVerdict(ctx, tx, qtx, cand)
	if err != nil || !ok || commentID == "" {
		return "", false
	}
	breaks, err := qtx.CountIssueVerdictBreaksSince(ctx, db.CountIssueVerdictBreaksSinceParams{
		IssueID: issue.ID,
		Since:   pgtype.Timestamptz{Time: verdictAt, Valid: true},
	})
	if err != nil || breaks > 0 {
		return "", false
	}
	// If a newer verdict activity row was written at or after verdictAt and is not a
	// clean PASS (e.g. carries P0/P1 or is CHANGES), fail closed. Ignore verdict rows
	// older than verdictAt (round-1 CHANGES rows before round-2 PASS comment).
	verdict, err := qtx.GetLatestIssueVerdict(ctx, issue.ID)
	if err == nil && verdict.CreatedAt.Valid && !verdict.CreatedAt.Time.Before(verdictAt) {
		if verdict.Action != activityPassed {
			return "", false
		}
		var details struct {
			Findings string `json:"findings"`
		}
		if json.Unmarshal(verdict.Details, &details) == nil && details.Findings != "" {
			var findings []ReviewFinding
			if json.Unmarshal([]byte(details.Findings), &findings) != nil {
				return "", false
			}
			for _, f := range findings {
				if f.Severity == "P0" || f.Severity == "P1" {
					return "", false
				}
			}
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false
	}
	return commentID, true
}

func (h *Handler) planPRConflictsWakeup(ctx context.Context, issue db.Issue, pr db.ListPullRequestsByIssueRow) (exists bool, agentID, memberID pgtype.UUID, err error) {
	if err := h.DB.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM issue_wakeup w
			WHERE w.issue_id = $1 AND w.enabled AND w.disabled_at IS NULL
			  AND (w.expires_at IS NULL OR w.expires_at > now())
			  AND (w.max_fires IS NULL OR w.fire_count < w.max_fires)
			  AND w.kind = 'event'
			  AND w.condition = '{"type":"pull_request","event":"conflicts"}'::jsonb
		)`, issue.ID).Scan(&exists); err != nil {
		return false, pgtype.UUID{}, pgtype.UUID{}, err
	}
	if exists {
		return true, pgtype.UUID{}, pgtype.UUID{}, nil
	}
	targetAgentID, creatorMemberID, ok := h.resolveConflictWatchActors(ctx, issue, pr)
	if !ok {
		return false, pgtype.UUID{}, pgtype.UUID{}, errors.New("cannot resolve target agent or member creator for PR conflicts wakeup")
	}
	return false, targetAgentID, creatorMemberID, nil
}

func (h *Handler) resolveConflictWatchActors(ctx context.Context, issue db.Issue, pr db.ListPullRequestsByIssueRow) (agentID, memberID pgtype.UUID, ok bool) {
	pullRow, err := h.Queries.GetGitHubPullRequestByID(ctx, pr.ID)
	if err == nil {
		if author, aerr := service.GitHubPullRequestAuthor(ctx, h.Queries, pullRow); aerr == nil && !author.ArchivedAt.Valid {
			agentID = author.ID
		}
	}
	if !agentID.Valid && issue.AssigneeType.String == "agent" && issue.AssigneeID.Valid {
		if ag, err := h.Queries.GetAgent(ctx, issue.AssigneeID); err == nil && !ag.ArchivedAt.Valid {
			agentID = ag.ID
		}
	}
	if !agentID.Valid && h.DB != nil {
		var foundAgent pgtype.UUID
		if err := h.DB.QueryRow(ctx, `
			SELECT t.agent_id FROM agent_task_queue t
			JOIN agent a ON a.id = t.agent_id AND a.archived_at IS NULL
			WHERE t.issue_id = $1 AND t.workflow_step IN ('in_progress', 'todo')
			ORDER BY t.created_at DESC LIMIT 1`, issue.ID).Scan(&foundAgent); err == nil {
			agentID = foundAgent
		}
	}
	if issue.RequestedByID.Valid {
		memberID = issue.RequestedByID
	} else if issue.CreatorType == "member" && issue.CreatorID.Valid {
		memberID = issue.CreatorID
	} else if h.DB != nil {
		var orig pgtype.UUID
		if err := h.DB.QueryRow(ctx, `
			SELECT originator_user_id FROM agent_task_queue
			WHERE issue_id = $1 AND originator_user_id IS NOT NULL
			ORDER BY created_at DESC LIMIT 1`, issue.ID).Scan(&orig); err == nil {
			memberID = orig
		}
	}
	return agentID, memberID, agentID.Valid && memberID.Valid
}

type ghPullDetails struct {
	NodeID         string `json:"node_id"`
	State          string `json:"state"`
	Draft          bool   `json:"draft"`
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
	Head           struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	RequestedReviewers []struct {
		Login string `json:"login"`
	} `json:"requested_reviewers"`
	RequestedTeams []struct {
		Slug string `json:"slug"`
	} `json:"requested_teams"`
}

func (h *Handler) prepareGitHubPRForInReview(ctx context.Context, pr db.ListPullRequestsByIssueRow, inReviewStep issueworkflow.Step) error {
	appJWT, err := signGitHubAppJWT(time.Now())
	if err != nil {
		return fmt.Errorf("sign github app jwt: %w", err)
	}
	if appJWT == "" {
		return errors.New("github app credentials not configured")
	}
	token, err := createRepositoryInstallationToken(ctx, appJWT, pr.InstallationID, pr.RepoOwner, pr.RepoName, nil)
	if err != nil {
		return fmt.Errorf("create repo installation token: %w", err)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	defer revokeGitHubInstallationToken(client, token)

	base := strings.TrimRight(githubAPIBase, "/")
	repoPath := fmt.Sprintf("/repos/%s/%s", url.PathEscape(pr.RepoOwner), url.PathEscape(pr.RepoName))
	prPath := fmt.Sprintf("%s/pulls/%d", repoPath, pr.PrNumber)

	var details ghPullDetails
	if err := ghDoJSON(ctx, client, token, http.MethodGet, base+prPath, nil, &details); err != nil {
		return fmt.Errorf("get pr: %w", err)
	}
	if details.State != "open" || details.Head.SHA != pr.HeadSha {
		return fmt.Errorf("live pr state=%s head=%s mismatch expected open/%s", details.State, details.Head.SHA, pr.HeadSha)
	}
	if strings.EqualFold(details.MergeableState, "dirty") || (details.Mergeable != nil && !*details.Mergeable) {
		return fmt.Errorf("live pr has conflicts (mergeable_state=%s)", details.MergeableState)
	}

	if details.Draft || pr.State == "draft" {
		if details.NodeID == "" {
			return errors.New("live pr missing node_id for undraft")
		}
		var gqlOut struct {
			Data struct {
				Mark *struct {
					PullRequest *struct {
						ID      string `json:"id"`
						IsDraft bool   `json:"isDraft"`
					} `json:"pullRequest"`
				} `json:"markPullRequestReadyForReview"`
			} `json:"data"`
			Errors []struct{ Message string } `json:"errors"`
		}
		err := ghDoJSON(ctx, client, token, http.MethodPost, base+"/graphql", map[string]any{
			"query":     "mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { id isDraft } } }",
			"variables": map[string]string{"id": details.NodeID},
		}, &gqlOut)
		if err != nil {
			return fmt.Errorf("undraft pr failed: %w", err)
		}
		if len(gqlOut.Errors) > 0 || gqlOut.Data.Mark == nil || gqlOut.Data.Mark.PullRequest == nil || gqlOut.Data.Mark.PullRequest.IsDraft {
			return fmt.Errorf("undraft pr failed (errors=%v)", gqlOut.Errors)
		}
		if h.DB != nil {
			_, _ = h.DB.Exec(ctx, `UPDATE github_pull_request SET state = 'open', updated_at = now() WHERE id = $1 AND state = 'draft'`, pr.ID)
		}
	}

	files, err := ghFetchPRFiles(ctx, client, token, base+prPath+"/files")
	if err != nil {
		return fmt.Errorf("list pr files: %w", err)
	}
	labels := make([]string, 0, len(details.Labels))
	for _, l := range details.Labels {
		labels = append(labels, l.Name)
	}
	if inReviewStep.Handler.Type == issueworkflow.HandlerAgent && len(files) > 0 && !isEscalationClassPR(files, labels) {
		return nil
	}

	// Resolve CODEOWNERS from base branch; 404 on all standard paths means skip cleanly.
	owners, hasCodeowners, err := ghResolvePRCodeOwners(ctx, client, token, base+repoPath, details.Base.Ref, files)
	if err != nil {
		return err
	}
	if !hasCodeowners || len(owners) == 0 {
		return nil
	}

	already := map[string]bool{}
	for _, r := range details.RequestedReviewers {
		already[strings.ToLower(r.Login)] = true
	}
	for _, t := range details.RequestedTeams {
		already[strings.ToLower(pr.RepoOwner+"/"+t.Slug)] = true
	}
	var reviews []struct {
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := ghDoJSON(ctx, client, token, http.MethodGet, base+prPath+"/reviews?per_page=100", nil, &reviews); err != nil {
		return fmt.Errorf("list pr reviews: %w", err)
	}
	for _, rev := range reviews {
		if rev.User.Login != "" {
			already[strings.ToLower(rev.User.Login)] = true
		}
	}

	var userReviewers, teamReviewers []string
	for _, owner := range owners {
		if strings.EqualFold(owner, details.User.Login) || already[strings.ToLower(owner)] {
			continue
		}
		if org, slug, isTeam := strings.Cut(owner, "/"); isTeam {
			if !strings.EqualFold(org, pr.RepoOwner) {
				return fmt.Errorf("code owner team %s is outside repo org %s", owner, pr.RepoOwner)
			}
			teamReviewers = append(teamReviewers, slug)
		} else {
			userReviewers = append(userReviewers, owner)
		}
	}
	if len(userReviewers) == 0 && len(teamReviewers) == 0 {
		return nil
	}
	body := map[string]any{}
	if len(userReviewers) > 0 {
		body["reviewers"] = userReviewers
	}
	if len(teamReviewers) > 0 {
		body["team_reviewers"] = teamReviewers
	}
	if err := ghDoJSON(ctx, client, token, http.MethodPost, base+prPath+"/requested_reviewers", body, nil); err != nil {
		return fmt.Errorf("request codeowner reviewers: %w", err)
	}
	return nil
}

func ghDoJSON(ctx context.Context, client *http.Client, token, method, endpoint string, body, out any) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	setGitHubAPIHeaders(req, token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("github %s %s status %d: %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, githubAPIResponseLimit)).Decode(out)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func ghFetchPRFiles(ctx context.Context, client *http.Client, token, endpoint string) ([]string, error) {
	var files []string
	for page := 1; page <= 20; page++ {
		var batch []struct {
			Filename string `json:"filename"`
		}
		sep := "?"
		if strings.Contains(endpoint, "?") {
			sep = "&"
		}
		urlPage := fmt.Sprintf("%s%sper_page=100&page=%d", endpoint, sep, page)
		if err := ghDoJSON(ctx, client, token, http.MethodGet, urlPage, nil, &batch); err != nil {
			return nil, err
		}
		for _, f := range batch {
			if f.Filename != "" {
				files = append(files, f.Filename)
			}
		}
		if len(batch) < 100 {
			return files, nil
		}
	}
	return nil, errors.New("pr file count exceeded 2000-file limit")
}

var (
	escalationClassPathREs = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:^|/)(?:db/)?migrat(?:e|ions?)/`),
		regexp.MustCompile(`(?i)(?:^|/)V\d+__[^/]*\.sql$`),
		regexp.MustCompile(`(?i)(?:^|/)design/`),
		regexp.MustCompile(`(?i)(?:^|/)DESIGN\.md$`),
	}
	securityPathNameRE = regexp.MustCompile(`(?i)secur|secret|credential|passw|token|crypt|sandbox|permission|auth(?:$|[^o]|o[^r])|(?:^|[/_.-])gate(?:[/_.-]|$)`)
	testOrDocPathRE    = regexp.MustCompile(`(?:^|/)tests?/|\.md$|(?:^|/)(?:test_[^/]*|[^/]*(?:_test|\.test|\.spec|Tests?)\.[^/]+)$`)
	escalationLabels   = map[string]bool{
		"migration": true, "db-migration": true, "deploy-config": true,
		"secrets": true, "publication": true, "spend": true, "design": true,
	}
)

func isEscalationClassPR(files, labels []string) bool {
	for _, l := range labels {
		norm := strings.ToLower(strings.TrimSpace(l))
		if escalationLabels[norm] || strings.HasSuffix(norm, "-config") {
			return true
		}
	}
	for _, f := range files {
		for _, r := range escalationClassPathREs {
			if r.MatchString(f) {
				return true
			}
		}
		if securityPathNameRE.MatchString(f) && !testOrDocPathRE.MatchString(f) {
			return true
		}
	}
	return false
}

var codeownersPaths = []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}
var ownerTokenRE = regexp.MustCompile(`^@[A-Za-z0-9-]+(?:/[A-Za-z0-9-]+)?$`)

func ghResolvePRCodeOwners(ctx context.Context, client *http.Client, token, repoBaseURL, baseRef string, files []string) (owners []string, found bool, err error) {
	if baseRef == "" {
		baseRef = "main"
	}
	for _, p := range codeownersPaths {
		endpoint := fmt.Sprintf("%s/contents/%s?ref=%s", repoBaseURL, p, url.QueryEscape(baseRef))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, false, err
		}
		setGitHubAPIHeaders(req, token)
		req.Header.Set("Accept", "application/vnd.github.raw+json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, false, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || rerr != nil {
			return nil, false, fmt.Errorf("read %s status %d", p, resp.StatusCode)
		}
		matched := matchCodeownersFiles(string(raw), files)
		var valid []string
		for _, m := range matched {
			if !ownerTokenRE.MatchString("@" + m) {
				return nil, false, fmt.Errorf("unsupported CODEOWNERS owner token %q", m)
			}
			valid = append(valid, m)
		}
		return valid, true, nil
	}
	return nil, false, nil
}

func matchCodeownersFiles(text string, files []string) []string {
	type rule struct {
		re     *regexp.Regexp
		owners []string
	}
	var rules []rule
	for _, line := range strings.Split(text, "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		re, err := codeownersPatternToRegexp(fields[0])
		if err != nil {
			continue
		}
		var names []string
		for _, tok := range fields[1:] {
			names = append(names, strings.TrimPrefix(tok, "@"))
		}
		rules = append(rules, rule{re: re, owners: names})
	}
	var out []string
	seen := map[string]bool{}
	for _, f := range files {
		var last []string
		for _, r := range rules {
			if r.re.MatchString(f) {
				last = r.owners
			}
		}
		for _, o := range last {
			if !seen[o] {
				seen[o] = true
				out = append(out, o)
			}
		}
	}
	return out
}

func codeownersPatternToRegexp(pattern string) (*regexp.Regexp, error) {
	anchored := strings.HasPrefix(pattern, "/") || strings.Contains(strings.TrimRight(pattern, "/"), "/")
	trimmed := strings.Trim(pattern, "/")
	var b strings.Builder
	b.WriteByte('^')
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(trimmed); i++ {
		switch {
		case strings.HasPrefix(trimmed[i:], "**"):
			b.WriteString(".*")
			i++
		case trimmed[i] == '*':
			b.WriteString("[^/]*")
		case trimmed[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(trimmed[i : i+1]))
		}
	}
	if strings.HasSuffix(pattern, "/") {
		b.WriteString("/.*")
	} else {
		b.WriteString("(?:/.*)?")
	}
	b.WriteByte('$')
	return regexp.Compile(b.String())
}

func (h *Handler) publishSystemCommentCreated(issue db.Issue, comment db.Comment) {
	h.publish(protocol.EventCommentCreated, uuidToString(issue.WorkspaceID), "system", "", map[string]any{
		"comment":             commentToResponse(comment, nil, nil),
		"issue_title":         issue.Title,
		"issue_assignee_type": textToPtr(issue.AssigneeType),
		"issue_assignee_id":   uuidToPtr(issue.AssigneeID),
		"issue_status":        issue.Status,
		"issue_revision":      issue.Revision,
	})
}

// ── Part B: Fail-Closed Auto-Close merged -> done ───────────────────────────

type mergedPRPostMergeMarkerKey struct{}

func withMergedPRPostMergeMarker(ctx context.Context, has bool) context.Context {
	return context.WithValue(ctx, mergedPRPostMergeMarkerKey{}, has)
}

func mergedPRPostMergeMarkerFromCtx(ctx context.Context) bool {
	v, _ := ctx.Value(mergedPRPostMergeMarkerKey{}).(bool)
	return v
}

var postMergeOrStackTextRE = regexp.MustCompile(`(?im)(?:^|\n)\s*(?:#{1,6}\s+post[- ]merge\b|(?:\*\*)?post[- ]merge(?:\*\*)?:|(?:\*\*)?supersedes(?:\*\*)?:|\bsupersedes\s+(?:[a-z0-9]+-\d+|#\d+)|(?:\*\*)?stacked[- ](?:pr|on)(?:\*\*)?:|\bstacked\s+on\s+#\d+)`)

func hasPostMergeOrStackMarker(text string) bool {
	return text != "" && postMergeOrStackTextRE.MatchString(text)
}

func hasPostMergeMetadataFlag(metadata []byte) bool {
	if len(metadata) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(metadata, &m) != nil {
		return false
	}
	switch v := m["post_merge_required"].(type) {
	case bool:
		if v {
			return true
		}
	case string:
		if strings.EqualFold(strings.TrimSpace(v), "true") {
			return true
		}
	}
	if s, ok := m[postCloseWorkKey].(string); ok {
		s = strings.TrimSpace(s)
		if s != "" && !strings.EqualFold(s, "none") {
			return true
		}
	}
	for _, key := range []string{"supersedes", "stacked_pr", "stacked", "stacked_on", "stack_parent"} {
		switch v := m[key].(type) {
		case bool:
			if v {
				return true
			}
		case string:
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// tryAutoCloseMergedIssue attempts Part B fail-closed auto-close to done on
// PR merge when target is merged, avoiding the merged LLM run for ordinary PRs.
// Returns (true, err) when handled (either moved to done or lost a concurrent
// status write); (false, nil) falls back cleanly to the merged agent handler.
func (h *Handler) tryAutoCloseMergedIssue(ctx context.Context, issue db.Issue, d prAutoCompleteDecision) (bool, error) {
	if h.autoCloseMode(ctx, issue.WorkspaceID) == "off" {
		return false, nil
	}
	mode := h.workspaceAutomationMode(ctx, issue.WorkspaceID, settingMergedAutoClose)
	if mode == "off" {
		return false, nil
	}
	def, err := h.issueWorkflowDef(ctx, issue)
	if err != nil || def == nil || !def.Has(issuestatus.Done) {
		return false, err
	}
	mergedStep, hasMerged := def.Step(statusMerged)
	if !hasMerged || !slices.ContainsFunc(mergedStep.Edges, func(e issueworkflow.Edge) bool { return e.To == issuestatus.Done }) {
		return false, nil
	}
	ok, err := h.canAutoCloseMergedIssue(ctx, h.DB, h.Queries, issue)
	if err != nil || !ok {
		return false, err
	}
	if mode == "warn" {
		h.recordReviewActivity(ctx, issue.ID, "system", "", activityAutoCloseWould, map[string]string{
			"predicates": "prs_merged_into_default,no_open_child,no_post_merge_work",
			"source":     settingMergedAutoClose,
		})
		return false, nil
	}

	receiptText := h.formatMergedAutoCloseReceipt(ctx, h.DB, issue.ID, d.PRs)
	var createdComment *db.Comment
	recovery := &edgeRecoveryHook{
		afterWrite: func(ctx context.Context, q *db.Queries, updated db.Issue, _ *db.ActivityLog, _ pgtype.UUID) error {
			row, err := q.CreateComment(ctx, db.CreateCommentParams{
				ID:          dbid.NewV7(),
				IssueID:     updated.ID,
				WorkspaceID: updated.WorkspaceID,
				AuthorType:  "system",
				AuthorID:    pgtype.UUID{Valid: true},
				Content:     receiptText,
				Type:        "system",
			})
			if err != nil {
				return err
			}
			c := row.Comment()
			createdComment = &c
			return nil
		},
	}

	guard := func(ctx context.Context, q *db.Queries) (bool, error) {
		if d.IncludeChildPRs {
			ready, err := prMergeStillReady(ctx, q, issue.ID, true)
			if err != nil || !ready {
				return false, err
			}
		} else {
			ready, err := q.IssuePullRequestsAllMerged(ctx, issue.ID)
			if err != nil || !ready {
				return false, err
			}
		}
		return h.canAutoCloseMergedIssue(ctx, h.DB, q, issue)
	}

	extra := map[string]any{
		"pull_requests":      prNumberList(d.PRs),
		"pr_refs":            prStatusRefs(d.PRs),
		"auto_closed_merged": true,
	}
	moved, _, _, err := h.tryMoveIssueOnEdgeWithRecovery(
		ctx, issue, issuestatus.Done, "pr_automation", extra, false, workflowCaller{}, guard, recovery,
	)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errWorkflowChanged) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("auto-close merged->done: %w", err)
	}
	if !moved {
		return false, nil
	}
	h.recordReviewActivity(ctx, issue.ID, "system", "", activityAutoClosed, map[string]string{
		"predicates": "prs_merged_into_default,no_open_child,no_post_merge_work",
	})
	if createdComment != nil {
		h.publishSystemCommentCreated(issue, *createdComment)
	}
	return true, nil
}

func (h *Handler) canAutoCloseMergedIssue(ctx context.Context, dbExec dbExecutor, q *db.Queries, issue db.Issue) (bool, error) {
	if mergedPRPostMergeMarkerFromCtx(ctx) {
		return false, nil
	}
	if hasCheeseStopLine(issue.Description.String) || hasPostMergeMetadataFlag(issue.Metadata) || hasPostMergeOrStackMarker(issue.Description.String) {
		return false, nil
	}
	if issue.ParentIssueID.Valid {
		parent, err := q.GetIssue(ctx, issue.ParentIssueID)
		if err != nil {
			return false, err
		}
		if metadataString(parent.Metadata, deliveryStopKey) == "stopped" {
			return false, nil
		}
	}
	openChildren, err := h.onQueries(q).hasOpenChildren(ctx, issue)
	if err != nil || openChildren {
		return false, err
	}
	openDecision, err := q.HasOpenDecisionRequestForIssue(ctx, db.HasOpenDecisionRequestForIssueParams{
		WorkspaceID: issue.WorkspaceID, IssueID: issue.ID,
	})
	if err != nil || openDecision {
		return false, err
	}
	if dbExec != nil {
		var hasBlockers bool
		if err := dbExec.QueryRow(ctx, `SELECT issue_has_open_blockers($1, $2)`, issue.WorkspaceID, issue.ID).Scan(&hasBlockers); err != nil || hasBlockers {
			return false, err
		}
	}
	heads, err := q.ListIssuePullRequestHeads(ctx, issue.ID)
	if err != nil || len(heads) == 0 {
		return false, err
	}
	for _, pr := range heads {
		if pr.State != "merged" || pr.BaseRef == "" || pr.DefaultBranch == "" || pr.BaseRef != pr.DefaultBranch || pr.HeadSha == "" {
			return false, nil
		}
	}
	return true, nil
}

func (h *Handler) formatMergedAutoCloseReceipt(ctx context.Context, dbExec dbExecutor, issueID pgtype.UUID, prs []db.ListIssueLinkedPullRequestStatesRow) string {
	defaultBranch := "default branch"
	if dbExec != nil {
		var b string
		if err := dbExec.QueryRow(ctx, `
			SELECT COALESCE(pr.default_branch, '') FROM github_pull_request pr
			JOIN issue_pull_request ipr ON ipr.pull_request_id = pr.id
			WHERE ipr.issue_id = $1 AND pr.state = 'merged'
			ORDER BY pr.merged_at DESC NULLS LAST LIMIT 1`, issueID).Scan(&b); err == nil && b != "" {
			defaultBranch = b
		}
	}
	if len(prs) == 0 {
		return "0 open children; auto-closed done"
	}
	first := prs[0]
	sha := first.MergeCommitSha
	if sha == "" {
		sha = "unknown"
	}
	if len(prs) == 1 {
		return fmt.Sprintf("PR #%d merged into %s at %s; 0 open children; auto-closed done", first.PrNumber, defaultBranch, sha)
	}
	return fmt.Sprintf("PR %s merged into %s at %s; 0 open children; auto-closed done", prNumberList(prs), defaultBranch, sha)
}

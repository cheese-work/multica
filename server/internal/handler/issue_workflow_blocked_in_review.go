package handler

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var (
	reviewTaskFirstLineRE = regexp.MustCompile(`^(?:\*\*)?Verdict:\s*([A-Za-z][A-Za-z ]*?)\b`)
	reviewTaskHeadSHA1RE  = regexp.MustCompile("\\bhead\\s+`([^`\\s]+)`")
	reviewTaskHeadFieldRE = regexp.MustCompile("^\\*{0,2}(?:Head SHA|Reviewed head):\\*{0,2}\\s*`?([^`\\s]+)`?\\s*$")
)

func blockedToInReviewRefusal(def issueworkflow.Definition, reason string) error {
	return &issueworkflow.MoveNotAllowedError{
		From:    issuestatus.Blocked,
		To:      issuestatus.InReview,
		Allowed: def.AgentMoves(issuestatus.Blocked),
		Missing: []string{reason},
	}
}

// checkVerifiedBlockedToInReview permits an agent's direct blocked -> in_review
// transition in a single write when all PR, CI, delivery-stop and cross-lab PASS
// gates hold on every open PR's current head (CHE-11882).
//
// An issue with no open or draft PR (a non-PR ops issue, or one whose PRs are
// all merged or closed) has no head to gate on. It passes when no decision
// request is open and a standing cross-lab PASS verdict, signed by an active
// independent reviewer, is not voided by a later break. A PR closed without
// merging also requires the PASS to post-date the close (CHE-12129).
func (h *Handler) checkVerifiedBlockedToInReview(ctx context.Context, q *db.Queries, issue db.Issue, def issueworkflow.Definition) error {
	if hasCheeseStopLine(issue.Description.String) {
		return blockedToInReviewRefusal(def, "held by delivery stop")
	}
	if issue.ParentIssueID.Valid {
		parent, err := q.GetIssue(ctx, issue.ParentIssueID)
		if err != nil {
			return err
		}
		if metadataString(parent.Metadata, deliveryStopKey) == "stopped" {
			return blockedToInReviewRefusal(def, "parent delivery_stop is stopped")
		}
	}

	prs, err := q.ListEdgePullRequests(ctx, []pgtype.UUID{issue.ID})
	if err != nil {
		return err
	}
	var openHeads []string
	var passFloor *time.Time // a PASS must post-date this
	for _, p := range prs {
		if p.State == "closed" && p.PrUpdatedAt.Valid && (passFloor == nil || p.PrUpdatedAt.Time.After(*passFloor)) {
			t := p.PrUpdatedAt.Time
			passFloor = &t
		}
		if p.State != "open" && p.State != "draft" {
			continue
		}
		if p.State == "draft" {
			return blockedToInReviewRefusal(def, "every open pull request must be marked ready for review (not draft)")
		}
		headFresh := p.HeadFresh && !h.staleRedPRSnapshot(p)
		if !headFresh || p.ChecksRollupState != "SUCCESS" || p.HeadSha == "" {
			return blockedToInReviewRefusal(def, "every open pull request must have green checks on its current head")
		}
		if !slices.Contains(openHeads, p.HeadSha) {
			openHeads = append(openHeads, p.HeadSha)
		}
	}
	if len(openHeads) == 0 {
		var openDecisions int64
		if err := q.Conn().QueryRow(ctx, `SELECT count(*) FROM decision_request WHERE workspace_id = $1 AND issue_id = $2 AND status = 'open'`,
			issue.WorkspaceID, issue.ID).Scan(&openDecisions); err != nil {
			return err
		}
		if openDecisions > 0 {
			return blockedToInReviewRefusal(def, "an open decision request must be answered first")
		}
	} else {
		passFloor = nil // the head match already ties a PASS to the open PRs
	}

	guard, err := h.loadReviewerGuard(ctx, q, issue.ID)
	if err != nil {
		return err
	}
	ghPRs, err := q.ListPullRequestsByIssue(ctx, issue.ID)
	if err != nil {
		return err
	}

	var latestChangesAt *time.Time
	verdict, verr := q.GetLatestIssueVerdict(ctx, issue.ID)
	if verr != nil && !errors.Is(verr, pgx.ErrNoRows) {
		return verr
	}
	if verr == nil && verdict.Action == activityChangesRequested {
		t := verdict.CreatedAt.Time
		latestChangesAt = &t
	}
	if passFloor != nil && (latestChangesAt == nil || passFloor.After(*latestChangesAt)) {
		latestChangesAt = passFloor
	}
	if verr == nil && verdict.Action == activityPassed && verdict.ActorID.Valid && (passFloor == nil || verdict.CreatedAt.Time.After(*passFloor)) {
		ok, err := h.standingPassActivityMatchesHeads(ctx, q, issue, verdict, openHeads, guard, ghPRs)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}

	comments, err := loadAgentVerdictComments(ctx, q, issue)
	if err != nil {
		return err
	}
	if len(openHeads) == 0 {
		passed, err := h.hasVerifiedPassCommentOnHead(ctx, q, issue, "", comments, latestChangesAt, guard, ghPRs)
		if err != nil {
			return err
		}
		if !passed {
			return blockedToInReviewRefusal(def, "a standing verified cross-lab PASS verdict is required")
		}
		return nil
	}
	for _, head := range openHeads {
		passed, err := h.hasVerifiedPassCommentOnHead(ctx, q, issue, head, comments, latestChangesAt, guard, ghPRs)
		if err != nil {
			return err
		}
		if !passed {
			return blockedToInReviewRefusal(def, "a verified cross-lab PASS verdict on the current PR head is required")
		}
	}
	return nil
}

func (h *Handler) standingPassActivityMatchesHeads(ctx context.Context, q *db.Queries, issue db.Issue, verdict db.GetLatestIssueVerdictRow, openHeads []string, guard *reviewerGuard, ghPRs []db.ListPullRequestsByIssueRow) (bool, error) {
	var details struct {
		Findings string `json:"findings"`
		HeadSHA  string `json:"head_sha"`
	}
	var findings []ReviewFinding
	if json.Unmarshal(verdict.Details, &details) != nil || json.Unmarshal([]byte(details.Findings), &findings) != nil {
		return false, nil
	}
	if slices.ContainsFunc(findings, func(f ReviewFinding) bool { return f.Severity == "P0" || f.Severity == "P1" }) {
		return false, nil
	}
	if len(openHeads) > 1 || (len(openHeads) == 1 && details.HeadSHA != openHeads[0]) {
		return false, nil
	}
	voided, err := q.CountIssueVerdictBreaksSince(ctx, db.CountIssueVerdictBreaksSinceParams{IssueID: issue.ID, Since: verdict.CreatedAt})
	if err != nil || voided > 0 {
		return false, err
	}
	return h.isIndependentActiveReviewer(ctx, q, issue.WorkspaceID, verdict.ActorID, guard, ghPRs)
}

type agentVerdictComment struct {
	authorID     pgtype.UUID
	content      string
	createdAt    time.Time
	effectiveAt  time.Time
	edited       bool
	ownTask      bool
	isReviewTask bool
	signerName   string
}

func loadAgentVerdictComments(ctx context.Context, q *db.Queries, issue db.Issue) ([]agentVerdictComment, error) {
	rows, err := q.Conn().Query(ctx, `
		SELECT c.author_id, c.content, c.created_at, COALESCE(e.edited_at, c.created_at) AS effective_at,
		       e.comment_id IS NOT NULL AS edited,
		       c.source_task_id IS NOT NULL AND EXISTS (
		           SELECT 1 FROM agent_task_queue t WHERE t.id = c.source_task_id AND t.agent_id = c.author_id
		       ) AS own_task,
		       COALESCE((
		           SELECT t.workflow_step IN ('agent_review', 'in_review')
		               OR EXISTS (
		                   SELECT 1 FROM activity_log al
		                   WHERE al.issue_id = c.issue_id AND al.action = 'workflow_role'
		                     AND al.details->>'task_id' = c.source_task_id::text
		                     AND al.details->>'role' = 'reviewer'
		               )
		           FROM agent_task_queue t WHERE t.id = c.source_task_id
		       ), false) AS is_review_task,
		       COALESCE(a.name, '') AS signer_name
		FROM comment c
		LEFT JOIN comment_content_edit e ON e.comment_id = c.id
		LEFT JOIN agent a ON a.id = c.author_id AND a.workspace_id = c.workspace_id
		WHERE c.workspace_id = $1 AND c.issue_id = $2
		  AND c.author_type = 'agent' AND c.type = 'comment' AND c.deleted_at IS NULL
		ORDER BY COALESCE(e.edited_at, c.created_at), c.id
	`, issue.WorkspaceID, issue.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentVerdictComment
	for rows.Next() {
		var r agentVerdictComment
		if err := rows.Scan(&r.authorID, &r.content, &r.createdAt, &r.effectiveAt, &r.edited, &r.ownTask, &r.isReviewTask, &r.signerName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// hasVerifiedPassCommentOnHead reports whether a verified cross-lab PASS stands
// on head. An empty head is the no-open-PR case: a verdict on any head, or a
// reviewer-task verdict naming none, counts, and a CHANGES from any signer after
// a PASS voids it.
func (h *Handler) hasVerifiedPassCommentOnHead(ctx context.Context, q *db.Queries, issue db.Issue, head string, comments []agentVerdictComment, latestChangesAt *time.Time, guard *reviewerGuard, ghPRs []db.ListPullRequestsByIssueRow) (bool, error) {
	type latest struct {
		pass bool
		at   time.Time
	}
	headless := head == ""
	bySigner := map[pgtype.UUID]latest{}
	for _, c := range comments {
		word, commentHead, reviewer, ok := service.ParseVerdictAttestation(c.content)
		if !ok && word == "" && c.isReviewTask {
			if headless {
				word = parseHeadlessReviewVerdict(c.content)
				ok = word == "PASS"
			} else {
				word, commentHead, ok = parseReviewStepPassComment(c.content)
			}
			reviewer = ""
		}
		if headless && word != "" && word != "PASS" && (latestChangesAt == nil || c.createdAt.After(*latestChangesAt)) {
			t := c.createdAt
			latestChangesAt = &t
		}
		if (headless || commentHead == head) && (word != "" && word != "PASS" || ok) {
			bySigner[c.authorID] = latest{
				pass: word == "PASS" && (reviewer == "" || reviewer == c.signerName) && c.ownTask && !c.edited,
				at:   c.createdAt,
			}
		} else if prev, seen := bySigner[c.authorID]; c.edited && seen && prev.pass && c.effectiveAt.After(prev.at) {
			bySigner[c.authorID] = latest{pass: false, at: c.effectiveAt}
		}
	}

	for signerID, v := range bySigner {
		if !v.pass {
			continue
		}
		if latestChangesAt != nil && !v.at.After(*latestChangesAt) {
			continue
		}
		voided, err := q.CountIssueVerdictBreaksSince(ctx, db.CountIssueVerdictBreaksSinceParams{
			IssueID: issue.ID,
			Since:   pgtype.Timestamptz{Time: v.at, Valid: true},
		})
		if err != nil || voided > 0 {
			if err != nil {
				return false, err
			}
			continue
		}
		ok, err := h.isIndependentActiveReviewer(ctx, q, issue.WorkspaceID, signerID, guard, ghPRs)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// parseHeadlessReviewVerdict returns the verdict word of a reviewer-task comment
// whose first line is "Verdict: <WORD>" and names no head (non-PR ops issues).
func parseHeadlessReviewVerdict(content string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(content), "\n")
	if strings.Contains(strings.ToLower(first), "signed by") {
		return ""
	}
	m := reviewTaskFirstLineRE.FindStringSubmatch(first)
	if m == nil {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(m[1]))
}

// parseReviewStepPassComment parses reviewer-task comments whose first line uses
// bold Verdict framing without inline head (e.g. "**Verdict: PASS (logic). Moved to blocked...**")
// and whose unquoted/unfenced body records "**Head SHA:** `<sha>`".
func parseReviewStepPassComment(content string) (word, head string, ok bool) {
	first, _, _ := strings.Cut(strings.TrimSpace(content), "\n")
	if strings.Contains(strings.ToLower(first), "signed by") {
		return "", "", false
	}
	m := reviewTaskFirstLineRE.FindStringSubmatch(first)
	if m == nil {
		return "", "", false
	}
	word = strings.ToUpper(strings.TrimSpace(m[1]))
	if hm := reviewTaskHeadSHA1RE.FindStringSubmatch(first); hm != nil {
		head = hm[1]
	}
	fenced := false
	for _, row := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(row)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(trimmed, ">") {
			continue
		}
		if fm := reviewTaskHeadFieldRE.FindStringSubmatch(trimmed); fm != nil {
			if head != "" && head != fm[1] {
				return word, "", false
			}
			head = fm[1]
		}
	}
	if head == "" {
		return word, "", false
	}
	return word, head, word == "PASS"
}

func (h *Handler) isIndependentActiveReviewer(ctx context.Context, q *db.Queries, workspaceID, signerID pgtype.UUID, guard *reviewerGuard, ghPRs []db.ListPullRequestsByIssueRow) (bool, error) {
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: signerID, WorkspaceID: workspaceID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.ArchivedAt.Valid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if guard.check(ctx, q, agent) != nil {
		return false, nil
	}
	signerLab := ""
	if agent.RuntimeID.Valid {
		if rt, err := q.GetAgentRuntime(ctx, agent.RuntimeID); err == nil {
			signerLab = guard.values.AgentValue(rt.Provider, agent.Model.String)
		}
	}
	knownAuthor := len(guard.authorValues) > 0
	for _, row := range ghPRs {
		pr, err := q.GetGitHubPullRequestByID(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		author, aerr := service.GitHubPullRequestAuthor(ctx, q, pr)
		switch {
		case errors.Is(aerr, pgx.ErrNoRows):
			continue
		case aerr != nil:
			return false, aerr
		}
		knownAuthor = true
		if author.ID == agent.ID {
			return false, nil
		}
		authorLab := ""
		if author.RuntimeID.Valid {
			if rt, err := q.GetAgentRuntime(ctx, author.RuntimeID); err == nil {
				authorLab = guard.values.AgentValue(rt.Provider, author.Model.String)
			}
		}
		if signerLab == "" || authorLab == "" || signerLab == authorLab {
			return false, nil
		}
	}
	return knownAuthor, nil
}

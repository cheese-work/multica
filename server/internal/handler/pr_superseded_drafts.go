package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A draft PR is superseded when its issue has a newer linked PR, or any linked
// PR that merged. The server closes it so it stops holding the issue open and
// stops showing up as a dirty duplicate. The close needs `Pull requests: write`
// on the GitHub App; without it the draft stays open and one warning is logged.

// supersedeCandidate is the part of a linked PR the supersede rule reads.
type supersedeCandidate struct {
	ID        pgtype.UUID
	State     string
	LinkKind  string
	Branch    string
	CreatedAt time.Time
	RepoOwner string
	RepoName  string
	Number    int32
}

func (c supersedeCandidate) sameRepo(o supersedeCandidate) bool {
	return strings.EqualFold(c.RepoOwner, o.RepoOwner) && strings.EqualFold(c.RepoName, o.RepoName)
}

// agentBranchPrefix starts every branch the platform creates for an agent task
// checkout. A draft on another branch is a person's work and is never closed.
const agentBranchPrefix = "agent/"

// supersededDrafts returns the agent draft PRs in others that winner supersedes.
// Only closing links count on both sides: a PR that merely references the
// issue is not its delivery. Both PRs must be in one repository. A merged winner
// supersedes every such draft; an open or draft winner supersedes the drafts
// created before it.
func supersededDrafts(winner supersedeCandidate, others []supersedeCandidate) []supersedeCandidate {
	switch winner.State {
	case "open", "draft", "merged":
	default:
		return nil
	}
	if winner.LinkKind != "closing" {
		return nil
	}
	var out []supersedeCandidate
	for _, c := range others {
		if c.ID == winner.ID || c.State != "draft" || c.LinkKind != "closing" || !strings.HasPrefix(c.Branch, agentBranchPrefix) || !c.sameRepo(winner) {
			continue
		}
		if winner.State != "merged" && !c.CreatedAt.Before(winner.CreatedAt) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func supersedeCandidateFromRow(r db.ListPullRequestsByIssueRow) supersedeCandidate {
	return supersedeCandidate{
		ID: r.ID, State: r.State, LinkKind: r.LinkKind, Branch: r.Branch.String, CreatedAt: r.PrCreatedAt.Time,
		RepoOwner: r.RepoOwner, RepoName: r.RepoName, Number: r.PrNumber,
	}
}

// isGitHubWritePermissionDenied reports a refusal that a missing App permission
// or an uncovered repository explains.
func isGitHubWritePermissionDenied(err error) bool {
	if errors.Is(err, errGitHubAppPermissionsNotGranted) || errors.Is(err, errGitHubRepositoryNotCovered) {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "status 403")
}

// closeSupersededDraftPR closes one draft PR on GitHub and leaves a comment that
// names the PR that replaced it. It re-reads the live PR first and does nothing
// when the PR is no longer an open draft (it may have been marked ready since).
// closed is false when it left the PR alone.
func (h *Handler) closeSupersededDraftPR(ctx context.Context, installationID int64, draft supersedeCandidate, winnerNumber int32, winnerMerged bool) (closed bool, err error) {
	appJWT, err := signGitHubAppJWT(time.Now())
	if err != nil {
		return false, fmt.Errorf("sign github app jwt: %w", err)
	}
	if appJWT == "" {
		return false, errors.New("github app credentials not configured")
	}
	token, err := createRepositoryInstallationToken(ctx, appJWT, installationID, draft.RepoOwner, draft.RepoName)
	if err != nil {
		return false, fmt.Errorf("create repo installation token: %w", err)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	defer revokeGitHubInstallationToken(client, token)

	base := strings.TrimRight(githubAPIBase, "/")
	repoPath := fmt.Sprintf("/repos/%s/%s", url.PathEscape(draft.RepoOwner), url.PathEscape(draft.RepoName))
	var live ghPullDetails
	if err := ghDoJSON(ctx, client, token, http.MethodGet, fmt.Sprintf("%s%s/pulls/%d", base, repoPath, draft.Number), nil, &live); err != nil {
		return false, fmt.Errorf("get pr: %w", err)
	}
	if live.State != "open" || !live.Draft {
		return false, nil
	}
	if err := ghDoJSON(ctx, client, token, http.MethodPatch, fmt.Sprintf("%s%s/pulls/%d", base, repoPath, draft.Number),
		map[string]string{"state": "closed"}, nil); err != nil {
		return false, fmt.Errorf("close pr: %w", err)
	}
	verb := "a newer linked pull request"
	if winnerMerged {
		verb = "a merged pull request"
	}
	body := fmt.Sprintf("Closed automatically: this draft was superseded by %s, #%d, for the same issue.", verb, winnerNumber)
	if err := ghDoJSON(ctx, client, token, http.MethodPost, fmt.Sprintf("%s%s/issues/%d/comments", base, repoPath, draft.Number),
		map[string]string{"body": body}, nil); err != nil {
		slog.Warn("superseded draft pr closed but comment failed", "err", err, "pr_number", draft.Number)
	}
	return true, nil
}

// closeSupersededDraftPRs runs after a PR event committed or a PR was linked by
// hand. It is idempotent, so every later PR event on the issue retries a close
// that failed. For each issue the PR closes, it closes the older drafts and unlinks them (with an exclusion, so a
// later webhook does not link them back), which leaves only the delivery PRs
// the merge rule counts. It is best effort: a failure is logged and the next PR
// event tries again. A permission refusal stops the pass with one warning.
func (h *Handler) closeSupersededDraftPRs(ctx context.Context, pr db.GithubPullRequest, issueIDs []pgtype.UUID) {
	if !pr.HeadRepoSame {
		return
	}
	// The master switch silences every automatic GitHub action, including the
	// manual-link path, which reaches here without the webhook's own check.
	if !h.githubEnabledForWorkspace(ctx, pr.WorkspaceID) {
		return
	}
	winner := supersedeCandidate{
		ID: pr.ID, State: pr.State, LinkKind: "closing", Branch: pr.Branch.String, CreatedAt: pr.PrCreatedAt.Time,
		RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, Number: pr.PrNumber,
	}
	if winner.State != "open" && winner.State != "draft" && winner.State != "merged" {
		return
	}
	var unlinkedFor []pgtype.UUID
	for _, issueID := range issueIDs {
		rows, err := h.Queries.ListPullRequestsByIssue(ctx, issueID)
		if err != nil {
			slog.Warn("superseded drafts: list linked prs failed", "err", err, "issue_id", uuidToString(issueID))
			continue
		}
		others := make([]supersedeCandidate, 0, len(rows))
		for _, r := range rows {
			others = append(others, supersedeCandidateFromRow(r))
		}
		for _, draft := range supersededDrafts(winner, others) {
			full, err := h.Queries.GetGitHubPullRequestByID(ctx, draft.ID)
			if err != nil || !full.HeadRepoSame {
				continue
			}
			closed, err := h.closeSupersededDraftPR(ctx, pr.InstallationID, draft, winner.Number, winner.State == "merged")
			if err != nil {
				if isGitHubWritePermissionDenied(err) {
					slog.Warn("superseded draft pr not closed: the GitHub App lacks Pull requests: write on the repository",
						"repo", pr.RepoOwner+"/"+pr.RepoName, "superseded_by", winner.Number, "err", err)
					return
				}
				slog.Warn("superseded draft pr close failed", "err", err, "pr_number", draft.Number)
				continue
			}
			if !closed {
				continue
			}
			if err := h.unlinkSupersededDraft(ctx, issueID, draft); err != nil {
				slog.Warn("superseded draft pr unlink failed", "err", err, "pr_number", draft.Number)
				continue
			}
			unlinkedFor = append(unlinkedFor, issueID)
		}
	}
	if len(unlinkedFor) == 0 {
		return
	}
	// Removing the last unmerged PR can leave only merged ones behind.
	owed, err := h.owePRMerge(ctx, h.Queries, pr.WorkspaceID, unlinkedFor)
	if err != nil {
		slog.Warn("superseded drafts: record pr_merge_owed failed", "err", err)
		return
	}
	h.attemptOwedAfterLink(ctx, pr.WorkspaceID, owed)
	for _, issueID := range unlinkedFor {
		h.publishIssuePullRequestsChanged(uuidToString(pr.WorkspaceID), issueID)
	}
}

// unlinkSupersededDraft removes the draft's link and records the exclusion, as a
// manual unlink does, with the system as the actor.
func (h *Handler) unlinkSupersededDraft(ctx context.Context, issueID pgtype.UUID, draft supersedeCandidate) error {
	issue, err := h.Queries.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	qtx := h.Queries.WithTx(tx)
	if _, err := qtx.UnlinkIssueFromPullRequest(ctx, db.UnlinkIssueFromPullRequestParams{IssueID: issueID, PullRequestID: draft.ID}); err != nil {
		return err
	}
	if err := qtx.ExcludePullRequestFromIssue(ctx, db.ExcludePullRequestFromIssueParams{
		IssueID: issueID, PullRequestID: draft.ID, WorkspaceID: issue.WorkspaceID,
		ExcludedByType: strToText("system"),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

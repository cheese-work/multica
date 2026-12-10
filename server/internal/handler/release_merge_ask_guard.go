package handler

import (
	"context"
	"net/http"

	"github.com/multica-ai/multica/server/internal/decisiontx"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const releaseIntegrationMergeAskFix = "a feature or fix PR that merged into a long-lived release/* branch has landed: its issue does not wait on the release/* to default-branch PR. Close the issue on that merge and leave the release cut to the release issue; ask a person to merge release/* to the default branch only on the release issue, as a deploy or publish decision"

// refuseReleaseIntegrationMergeAsk refuses a card that asks a person to merge a
// release/* integration branch into the default branch while the issue has a
// linked PR already merged into that same release/* branch. That PR's work has
// landed; the release cut is a separate decision on the release issue. Cards
// of a release issue (no PR merged into the branch) and every other ask pass.
// Action, proposal and batch cards are written by the server or carry no such
// question, so they are not read.
func (handler *Handler) refuseReleaseIntegrationMergeAsk(ctx context.Context, issue db.Issue, input decisionRequestInput) error {
	if input.Proposal != nil || input.Batch != nil {
		return nil
	}
	branch := decisiontx.ReleaseIntegrationMergeBranch(input.Ask)
	if branch == "" && input.Parsed != nil {
		branch = input.Parsed.ReleaseIntegrationMergeBranch()
	}
	if branch == "" {
		return nil
	}
	var merged bool
	err := handler.DB.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM issue_pull_request link
		JOIN github_pull_request pr ON pr.id = link.pull_request_id
		WHERE link.issue_id = $1 AND pr.workspace_id = $2 AND pr.state = 'merged'
		  AND lower(COALESCE(NULLIF(pr.base_ref, ''), pr.snapshot_base_ref, '')) = lower($3))`,
		issue.ID, issue.WorkspaceID, branch).Scan(&merged)
	if err != nil || !merged {
		return err
	}
	return decisionIntentRefusal{http.StatusBadRequest, "release_integration_merge_ask: this asks a person to merge " + branch + " into the default branch, " + releaseIntegrationMergeAskFix}
}

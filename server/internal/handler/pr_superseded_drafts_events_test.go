package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// supersededDraftFixture links an agent draft PR (#81) to a new issue. The
// replacement is PR #82, opened after it.
type supersededDraftFixture struct {
	secret         string
	installationID int64
	issue          IssueResponse
	stub           *githubCloseStub
}

func newSupersededDraftFixture(t *testing.T, secret string, installationID int64) *supersededDraftFixture {
	t.Helper()
	if testHandler == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)
	issue := prAutoCompleteTestIssue(t, "superseded draft", installationID)
	firePRWebhook(t, secret, installationID, 81, issue.Identifier+": first attempt", "Closes "+issue.Identifier, "agent/old", "opened")
	// The webhook helper opens PRs as non-drafts; age the first one into a draft.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE github_pull_request SET state = 'draft', pr_created_at = '2026-04-27T00:00:00Z', pr_updated_at = '2026-04-28T00:00:00Z'
		 WHERE workspace_id = $1 AND pr_number = 81`, testWorkspaceID); err != nil {
		t.Fatalf("age draft PR: %v", err)
	}
	stub := &githubCloseStub{draft: true, state: "open", installation: installationID, number: 81, lenient: true}
	newGitHubCloseStub(t, stub)
	return &supersededDraftFixture{secret: secret, installationID: installationID, issue: issue, stub: stub}
}

func (f *supersededDraftFixture) state() (closed bool, comments int) {
	f.stub.mu.Lock()
	defer f.stub.mu.Unlock()
	return f.stub.closed, len(f.stub.commentBodies)
}

func (f *supersededDraftFixture) linkByHand(t *testing.T, prNumber string) {
	t.Helper()
	url := "https://github.com/acme/widget/pull/" + prNumber
	req := withURLParam(newRequest("POST", "/api/issues/"+f.issue.ID+"/pull-requests", map[string]any{"url": url}), "id", f.issue.ID)
	if rec := testutil.Call(t, testHandler.LinkIssuePullRequest, req); rec.Code != http.StatusOK {
		t.Fatalf("link %s: expected 200, got %d (%s)", url, rec.Code, rec.Body.String())
	}
}

// A failed close is retried by the next event for the replacement PR, even when
// that event changes nothing about the PR.
func TestSupersededDrafts_FailedCloseRetriedByUnchangedStateEvent(t *testing.T) {
	f := newSupersededDraftFixture(t, "superseded-retry-secret", 30264101)

	f.stub.mu.Lock()
	f.stub.patchStatus = http.StatusInternalServerError
	f.stub.mu.Unlock()
	firePRWebhook(t, f.secret, f.installationID, 82, f.issue.Identifier+": second attempt", "Closes "+f.issue.Identifier, "agent/new", "opened")
	if closed, _ := f.state(); closed {
		t.Fatalf("the draft was closed although GitHub refused the PATCH")
	}
	if n := linkedPRCountForTest(t, f.issue.ID); n != 2 {
		t.Fatalf("linked PRs after a failed close = %d, want 2 (the draft stays linked)", n)
	}

	f.stub.mu.Lock()
	f.stub.patchStatus = 0
	f.stub.mu.Unlock()
	firePRWebhook(t, f.secret, f.installationID, 82, f.issue.Identifier+": second attempt", "Closes "+f.issue.Identifier, "agent/new", "edited")
	closed, comments := f.state()
	if !closed || comments != 1 {
		t.Fatalf("after the next event: closed=%v comments=%d, want the draft closed with one pointer comment", closed, comments)
	}
	if n := linkedPRCountForTest(t, f.issue.ID); n != 1 {
		t.Fatalf("linked PRs after the retry = %d, want 1", n)
	}
}

// Linking the replacement by hand closes the older draft the same way.
func TestSupersededDrafts_ManualLinkClosesOlderDraft(t *testing.T) {
	f := newSupersededDraftFixture(t, "superseded-manual-secret", 30264102)

	firePRWebhook(t, f.secret, f.installationID, 82, "Second attempt", "", "agent/new", "opened")
	if n := linkedPRCountForTest(t, f.issue.ID); n != 1 {
		t.Fatalf("linked PRs before the manual link = %d, want 1", n)
	}
	f.linkByHand(t, "82")
	closed, comments := f.state()
	if !closed || comments != 1 {
		t.Fatalf("closed=%v comments=%d, want the draft closed with one pointer comment", closed, comments)
	}
	if n := linkedPRCountForTest(t, f.issue.ID); n != 1 {
		t.Fatalf("linked PRs after the manual link = %d, want only the replacement", n)
	}
}

// With the workspace GitHub switch off, a manual link makes no GitHub call and
// leaves the draft linked.
func TestSupersededDrafts_ManualLinkWithGitHubOffTouchesNothing(t *testing.T) {
	f := newSupersededDraftFixture(t, "superseded-off-secret", 30264103)

	firePRWebhook(t, f.secret, f.installationID, 82, "Second attempt", "", "agent/new", "opened")
	setWorkspacePRWakeSetting(t, "github_enabled", false)
	f.linkByHand(t, "82")
	closed, comments := f.state()
	if closed || comments != 0 {
		t.Fatalf("closed=%v comments=%d, want no GitHub side effects while the switch is off", closed, comments)
	}
	if n := linkedPRCountForTest(t, f.issue.ID); n != 2 {
		t.Fatalf("linked PRs = %d, want 2 (the draft stays linked)", n)
	}
}

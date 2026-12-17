package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-1417 (CHE-982 G6): owners hear about a linked PR that can no longer
// merge as is, a merge into any branch, and a PR sent back to draft after its
// issue was accepted — without a person reporting it.

// prAttentionNote returns the newest wakeup prompt of one system rule.
func prAttentionNote(t *testing.T, issueID, agentID, rule string) string {
	t.Helper()
	var note string
	if err := testPool.QueryRow(context.Background(), `SELECT handoff_note FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND context->>'wakeup_system'=$3 ORDER BY created_at DESC LIMIT 1`, issueID, agentID, rule).Scan(&note); err != nil {
		t.Fatalf("read %s wakeup instruction: %v", rule, err)
	}
	return note
}

func prRuleWakeups(t *testing.T, issueID, agentID, rule string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND context->>'wakeup_system'=$3`, issueID, agentID, rule)
}

// startSnapshotRefresh swaps in a refresh manager whose fetcher returns
// whatever *snap holds, and returns a function that refreshes the PR once and
// waits for the applied callback.
func startSnapshotRefresh(t *testing.T, installationID int64, number int32, snap func() ghsnapshot.PRSnapshot) func() {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	client, err := ghsnapshot.NewClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	applied := make(chan struct{}, 1)
	refresh := ghsnapshot.NewManagerWithFetcher(client, testHandler.Queries, testPool,
		func(_ context.Context, _ *ghsnapshot.Client, _ int64, _, _ string, _ int32) (*ghsnapshot.PRSnapshot, error) {
			s := snap()
			return &s, nil
		},
		func(ctx context.Context, prID pgtype.UUID) {
			testHandler.broadcastPRSnapshotApplied(ctx, prID)
			applied <- struct{}{}
		},
	)
	previous := testHandler.PRRefresh
	testHandler.PRRefresh = refresh
	ctx, cancel := context.WithCancel(context.Background())
	refresh.Start(ctx)
	t.Cleanup(func() {
		cancel()
		testHandler.PRRefresh = previous
	})
	return func() {
		t.Helper()
		refresh.Enqueue(installationID, "acme", "widget", number)
		select {
		case <-applied:
		case <-time.After(5 * time.Second):
			t.Fatal("snapshot refresh did not apply")
		}
	}
}

// Trigger 1: DIRTY or BEHIND wakes once per head and base pair; a new base
// (retarget) or a new head is a new pair.
func TestPRMergeabilityWakesOwnerOncePerHeadAndBase(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417001
	const prNumber int32 = 141701
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 mergeability", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-head-a")
	setWorkspacePRWakeSetting(t, "github_enabled", true)

	var mu sync.Mutex
	current := ghsnapshot.PRSnapshot{HeadSHA: "che1417-head-a", BaseRef: "main", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", RollupState: "SUCCESS", HasChecks: true}
	set := func(merge, base string) {
		mu.Lock()
		defer mu.Unlock()
		current.MergeStateStatus, current.BaseRef = merge, base
		if merge == "DIRTY" {
			current.Mergeable = "CONFLICTING"
		} else {
			current.Mergeable = "MERGEABLE"
		}
	}
	refresh := startSnapshotRefresh(t, installationID, prNumber, func() ghsnapshot.PRSnapshot {
		mu.Lock()
		defer mu.Unlock()
		return current
	})
	count := func() int { return prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention") }
	finish := func() {
		testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, fx.child.ID)
	}

	refresh()
	if got := count(); got != 0 {
		t.Fatalf("CLEAN snapshot queued %d attention wakeups, want 0", got)
	}

	set("DIRTY", "main")
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("DIRTY snapshot queued %d attention wakeups, want 1", got)
	}
	note := prAttentionNote(t, fx.child.ID, agentID, "pr_needs_attention")
	for _, want := range []string{"#141701", "DIRTY", "che1417-head-a", "main"} {
		if !strings.Contains(note, want) {
			t.Errorf("mergeability instruction %q does not contain %q", note, want)
		}
	}
	finish()

	refresh()
	set("BEHIND", "main")
	refresh()
	if got := count(); got != 1 {
		t.Fatalf("same head and base woke again: %d attention wakeups, want 1", got)
	}

	set("BEHIND", "stack/layer-1")
	refresh()
	if got := count(); got != 2 {
		t.Fatalf("base change queued %d attention wakeups in total, want 2", got)
	}
	if note := prAttentionNote(t, fx.child.ID, agentID, "pr_needs_attention"); !strings.Contains(note, "BEHIND") || !strings.Contains(note, "stack/layer-1") {
		t.Errorf("retargeted mergeability instruction %q does not name BEHIND on stack/layer-1", note)
	}
}

func TestPRMergeabilityRespectsWorkspaceOptOut(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417002
	const prNumber int32 = 141702
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 mergeability opt-out", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-head-optout")
	setWorkspacePRWakeSetting(t, "github_enabled", true)
	setWorkspacePRWakeSetting(t, "github_wake_on_pr_attention", false)
	refresh := startSnapshotRefresh(t, installationID, prNumber, func() ghsnapshot.PRSnapshot {
		return ghsnapshot.PRSnapshot{HeadSHA: "che1417-head-optout", BaseRef: "main", Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"}
	})
	refresh()
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 0 {
		t.Fatalf("opted-out workspace queued %d attention wakeups, want 0", got)
	}
}

// A merge elsewhere moves the base: the open PRs on that base are refreshed so
// a conflict it caused is seen without anyone opening the page.
func TestPRMergeRefreshesOpenPRsOnTheSameBase(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417003
	fx := newPRMergeWebhookFixture(t, installationID)
	sibling := linkedPRForWakeup(t, fx, installationID, 141731, "che1417-sibling-head")
	testPool.Exec(context.Background(), `UPDATE github_pull_request SET snapshot_base_ref='main' WHERE id=$1`, sibling.ID)

	var mu sync.Mutex
	fetched := map[int32]int{}
	refreshed := make(chan int32, 4)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	client, err := ghsnapshot.NewClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	refresh := ghsnapshot.NewManagerWithFetcher(client, testHandler.Queries, testPool,
		func(_ context.Context, _ *ghsnapshot.Client, _ int64, _, _ string, number int32) (*ghsnapshot.PRSnapshot, error) {
			mu.Lock()
			fetched[number]++
			mu.Unlock()
			refreshed <- number
			return nil, fmt.Errorf("test fetch for #%d", number)
		}, nil)
	previous := testHandler.PRRefresh
	testHandler.PRRefresh = refresh
	ctx, cancel := context.WithCancel(context.Background())
	refresh.Start(ctx)
	t.Cleanup(func() {
		cancel()
		testHandler.PRRefresh = previous
	})

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 141730, "acme", "widget", installationID)
	payload["pull_request"].(map[string]any)["base"] = map[string]any{"ref": "main"}
	postSignedGitHubWebhook(t, fx.secret, payload, "che1417-sibling-merge")

	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		done := fetched[141731] > 0
		mu.Unlock()
		if done {
			return
		}
		select {
		case <-refreshed:
		case <-deadline:
			t.Fatalf("merging #141730 into main did not refresh open sibling #141731 on main (fetched %v)", fetched)
		}
	}
}

// Trigger 2: a merge into any branch names that branch; a merge into a
// non-default branch is a delivered stack layer, which GitHub's closing
// keywords never act on.
func TestPRMergeIntoStackBranchNamesBranchAsLayerDelivered(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417004
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 stack merge", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 141740, "acme", "widget", installationID)
	payload["pull_request"].(map[string]any)["base"] = map[string]any{"ref": "stack/layer-1"}
	payload["repository"].(map[string]any)["default_branch"] = "main"
	postSignedGitHubWebhook(t, fx.secret, payload, "che1417-stack-merge")

	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_merged"); got != 1 {
		t.Fatalf("stack-branch merge queued %d merge wakeups, want 1", got)
	}
	note := prAttentionNote(t, fx.child.ID, agentID, "pr_merged")
	for _, want := range []string{"#141740", "stack/layer-1", "layer delivered"} {
		if !strings.Contains(note, want) {
			t.Errorf("stack merge instruction %q does not contain %q", note, want)
		}
	}
}

func TestPRMergeIntoDefaultBranchNamesBranch(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417005
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 default merge", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 141750, "acme", "widget", installationID)
	payload["pull_request"].(map[string]any)["base"] = map[string]any{"ref": "main"}
	payload["repository"].(map[string]any)["default_branch"] = "main"
	postSignedGitHubWebhook(t, fx.secret, payload, "che1417-default-merge")

	note := prAttentionNote(t, fx.child.ID, agentID, "pr_merged")
	if !strings.Contains(note, "into main") {
		t.Errorf("default-branch merge instruction %q does not name main", note)
	}
	if strings.Contains(note, "layer delivered") {
		t.Errorf("default-branch merge instruction %q calls it a stack layer", note)
	}
}

func buildDraftedPRWebhookBody(issueIdentifier string, prNumber int, installationID int64, headSHA string) map[string]any {
	body := buildMergedPRWebhookBody(issueIdentifier, prNumber, "acme", "widget", installationID)
	body["action"] = "converted_to_draft"
	pr := body["pull_request"].(map[string]any)
	pr["state"], pr["draft"], pr["merged"], pr["merged_at"], pr["closed_at"], pr["merge_commit_sha"] = "open", true, false, "", "", ""
	// Newer than the mirrored row, or the upsert treats it as a stale event.
	pr["updated_at"] = time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	pr["head"] = map[string]any{"ref": "fix/ship-it", "sha": headSHA, "repo": githubRepositoryForTest("acme", "widget")}
	pr["base"] = map[string]any{"ref": "main"}
	return body
}

// Trigger 3: a PR sent back to draft after its issue was accepted (the issue
// sits in a done-category status) wakes the owner to re-ready or explain.
func TestPRReturnedToDraftAfterAcceptanceWakesOwner(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417006
	const prNumber int32 = 141760
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 draft after accept", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-draft-head")
	testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, fx.child.ID)

	postSignedGitHubWebhook(t, fx.secret, buildDraftedPRWebhookBody(fx.child.Identifier, int(prNumber), installationID, "che1417-draft-head"), "che1417-draft-1")
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 1 {
		t.Fatalf("draft after acceptance queued %d attention wakeups, want 1", got)
	}
	note := prAttentionNote(t, fx.child.ID, agentID, "pr_needs_attention")
	for _, want := range []string{"#141760", "draft", "re-ready or explain"} {
		if !strings.Contains(note, want) {
			t.Errorf("draft instruction %q does not contain %q", note, want)
		}
	}
	postSignedGitHubWebhook(t, fx.secret, buildDraftedPRWebhookBody(fx.child.Identifier, int(prNumber), installationID, "che1417-draft-head"), "che1417-draft-2")
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 1 {
		t.Fatalf("redelivered draft event queued %d attention wakeups in total, want 1", got)
	}
}

func TestPRReturnedToDraftBeforeAcceptanceDoesNotWake(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417007
	const prNumber int32 = 141770
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 draft in progress", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-wip-head")

	postSignedGitHubWebhook(t, fx.secret, buildDraftedPRWebhookBody(fx.child.Identifier, int(prNumber), installationID, "che1417-wip-head"), "che1417-wip-1")
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 0 {
		t.Fatalf("draft on an in-progress issue queued %d attention wakeups, want 0", got)
	}
}

// CHE-1417 review round 1 (Sol's FAIL on 6d658081a): regressions for each
// finding.

// ensureDoneStatus makes key a done-category status of the test workspace for
// the test's duration, unless the workspace already has it.
func ensureDoneStatus(t *testing.T, key string) {
	t.Helper()
	tag, err := testPool.Exec(context.Background(), `INSERT INTO issue_status (workspace_id, key, name, description, category, color, position)
		VALUES ($1, $2, $2, '', 'done', '#00aa00', 90) ON CONFLICT DO NOTHING`, testWorkspaceID, key)
	if err != nil {
		t.Fatalf("create status %s: %v", key, err)
	}
	if tag.RowsAffected() == 1 {
		t.Cleanup(func() {
			testPool.Exec(context.Background(), `DELETE FROM issue_status WHERE workspace_id=$1 AND key=$2`, testWorkspaceID, key)
		})
	}
}

func draftConversionAt(identifier string, prNumber int, installationID int64, headSHA, action string, at time.Time) map[string]any {
	body := buildDraftedPRWebhookBody(identifier, prNumber, installationID, headSHA)
	body["action"] = action
	pr := body["pull_request"].(map[string]any)
	pr["draft"] = action == "converted_to_draft"
	pr["updated_at"] = at.UTC().Format(time.RFC3339)
	return body
}

// Finding 1: a rejected verdict is a done-category status in this workspace,
// but it is not acceptance.
func TestPRDraftAfterRejectedVerdictDoesNotWake(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for i, status := range []string{"changes_requested", "blockings_found"} {
		t.Run(status, func(t *testing.T) {
			installationID := int64(1417101 + i)
			prNumber := int32(141710 + i)
			fx := newPRMergeWebhookFixture(t, installationID)
			agentID := createHandlerTestAgent(t, "CHE-1417 rejected "+status, nil)
			setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
			linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-rejected-head")
			ensureDoneStatus(t, status)
			testPool.Exec(context.Background(), `UPDATE issue SET status=$2 WHERE id=$1`, fx.child.ID, status)

			postSignedGitHubWebhook(t, fx.secret, buildDraftedPRWebhookBody(fx.child.Identifier, int(prNumber), installationID, "che1417-rejected-head"), "che1417-rejected-"+status)
			if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 0 {
				t.Fatalf("draft after %s queued %d attention wakeups, want 0", status, got)
			}
		})
	}
}

func TestPRDraftAfterAgentAcceptedWakes(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417103
	const prNumber int32 = 141713
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 agent accepted", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-accepted-head")
	ensureDoneStatus(t, "agent_accepted")
	testPool.Exec(context.Background(), `UPDATE issue SET status='agent_accepted' WHERE id=$1`, fx.child.ID)

	postSignedGitHubWebhook(t, fx.secret, buildDraftedPRWebhookBody(fx.child.Identifier, int(prNumber), installationID, "che1417-accepted-head"), "che1417-agent-accepted")
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 1 {
		t.Fatalf("draft after agent_accepted queued %d attention wakeups, want 1", got)
	}
}

// Finding 2: the mirror commits the draft state before the wakeup is captured.
// A capture failure must stay recoverable by GitHub's redelivery.
func TestPRDraftWakeupSurvivesCaptureFailureAndRedelivery(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417104
	const prNumber int32 = 141714
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 draft redelivery", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, "che1417-redeliver-head")
	testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, fx.child.ID)

	// Fail receipt capture for this PR only: the ledger insert raises inside
	// the wakeup transaction, which rolls back.
	for _, stmt := range []string{
		`CREATE OR REPLACE FUNCTION che1417_fail_capture() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN IF NEW.event_key LIKE '%#141714:%' THEN RAISE EXCEPTION 'che1417 injected capture failure'; END IF; RETURN NEW; END $$`,
		`CREATE TRIGGER che1417_fail_capture BEFORE INSERT ON issue_wakeup_pr_event FOR EACH ROW EXECUTE FUNCTION che1417_fail_capture()`,
	} {
		if _, err := testPool.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("install failure trigger: %v", err)
		}
	}
	dropTrigger := func() {
		testPool.Exec(context.Background(), `DROP TRIGGER IF EXISTS che1417_fail_capture ON issue_wakeup_pr_event`)
		testPool.Exec(context.Background(), `DROP FUNCTION IF EXISTS che1417_fail_capture()`)
	}
	t.Cleanup(dropTrigger)

	body := draftConversionAt(fx.child.Identifier, int(prNumber), installationID, "che1417-redeliver-head", "converted_to_draft", time.Now().Add(time.Minute))
	if w := postSignedGitHubCIEvent(t, fx.secret, "pull_request", body); w.Code != http.StatusInternalServerError {
		t.Fatalf("failed capture returned %d, want 500 so GitHub redelivers: %s", w.Code, w.Body.String())
	}
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 0 {
		t.Fatalf("failed capture queued %d attention wakeups, want 0", got)
	}
	dropTrigger()

	postSignedGitHubWebhook(t, fx.secret, body, "che1417-redeliver-2")
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 1 {
		t.Fatalf("redelivery after a failed capture queued %d attention wakeups, want 1", got)
	}
	postSignedGitHubWebhook(t, fx.secret, body, "che1417-redeliver-3")
	if got := prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention"); got != 1 {
		t.Fatalf("second redelivery queued %d attention wakeups in total, want 1", got)
	}
}

// Finding 3: draft, ready, then draft again at the same head is a second
// conversion, not a redelivery.
func TestPRRepeatDraftConversionAtSameHeadWakesAgain(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417105
	const prNumber int32 = 141715
	const head = "che1417-repeat-head"
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1417 repeat draft", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	linkedPRForWakeup(t, fx, installationID, prNumber, head)
	testPool.Exec(context.Background(), `UPDATE issue SET status='done' WHERE id=$1`, fx.child.ID)
	count := func() int { return prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention") }
	finish := func() {
		testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, fx.child.ID)
	}
	base := time.Now().Add(time.Minute)

	first := draftConversionAt(fx.child.Identifier, int(prNumber), installationID, head, "converted_to_draft", base)
	postSignedGitHubWebhook(t, fx.secret, first, "che1417-repeat-1")
	if got := count(); got != 1 {
		t.Fatalf("first draft conversion queued %d attention wakeups, want 1", got)
	}
	finish()
	postSignedGitHubWebhook(t, fx.secret, draftConversionAt(fx.child.Identifier, int(prNumber), installationID, head, "ready_for_review", base.Add(time.Minute)), "che1417-repeat-2")
	second := draftConversionAt(fx.child.Identifier, int(prNumber), installationID, head, "converted_to_draft", base.Add(2*time.Minute))
	postSignedGitHubWebhook(t, fx.secret, second, "che1417-repeat-3")
	if got := count(); got != 2 {
		t.Fatalf("second draft conversion at the same head queued %d attention wakeups in total, want 2", got)
	}
	finish()
	postSignedGitHubWebhook(t, fx.secret, second, "che1417-repeat-4")
	if got := count(); got != 2 {
		t.Fatalf("redelivered second conversion queued %d attention wakeups in total, want 2", got)
	}
}

// Finding 4: every open PR on a moved base is refreshed, not only the newest
// 100. A PR whose last snapshot was CLEAN must not keep that verdict.
func TestPRMergeRefreshesEveryOpenPROnTheBase(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417106
	const eligible = 101
	const firstNumber = 1417200
	fx := newPRMergeWebhookFixture(t, installationID)
	now := time.Now().UTC()
	for i := 0; i < eligible; i++ {
		number := int32(firstNumber + i)
		pr, err := testHandler.Queries.UpsertGitHubPullRequest(context.Background(), db.UpsertGitHubPullRequestParams{
			WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installationID,
			RepoOwner: "acme", RepoName: "widget", PrNumber: number, Title: "unrelated " + strconv.Itoa(int(number)), State: "open",
			HtmlUrl:     fmt.Sprintf("https://github.com/acme/widget/pull/%d", number),
			PrCreatedAt: pgtype.Timestamptz{Time: now, Valid: true}, PrUpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
			HeadSha: fmt.Sprintf("che1417-cap-%d", number), ClearMergeableState: pgtype.Bool{Bool: true, Valid: true},
		})
		if err != nil {
			t.Fatalf("UpsertGitHubPullRequest #%d: %v", number, err)
		}
		testPool.Exec(context.Background(), `UPDATE github_pull_request SET snapshot_base_ref='main', snapshot_head_sha=head_sha, snapshot_fetched_at=now(),
			api_mergeable='MERGEABLE', api_merge_state_status='CLEAN', checks_rollup_state='SUCCESS' WHERE id=$1`, pr.ID)
	}

	var mu sync.Mutex
	fetched := map[int32]bool{}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	client, err := ghsnapshot.NewClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	refresh := ghsnapshot.NewManagerWithFetcher(client, testHandler.Queries, testPool,
		func(_ context.Context, _ *ghsnapshot.Client, _ int64, _, _ string, number int32) (*ghsnapshot.PRSnapshot, error) {
			mu.Lock()
			fetched[number] = true
			mu.Unlock()
			return nil, fmt.Errorf("test fetch for #%d", number)
		}, nil)
	previous := testHandler.PRRefresh
	testHandler.PRRefresh = refresh
	ctx, cancel := context.WithCancel(context.Background())
	refresh.Start(ctx)
	t.Cleanup(func() {
		cancel()
		testHandler.PRRefresh = previous
	})

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 1417199, "acme", "widget", installationID)
	payload["pull_request"].(map[string]any)["base"] = map[string]any{"ref": "main"}
	postSignedGitHubWebhook(t, fx.secret, payload, "che1417-cap-merge")

	// The oldest PR is the 101st by number. Either it is refreshed now, or its
	// stale CLEAN verdict is cleared so the snapshot sweep refreshes it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		done := fetched[firstNumber]
		mu.Unlock()
		var state pgtype.Text
		testPool.QueryRow(context.Background(), `SELECT api_merge_state_status FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, firstNumber).Scan(&state)
		if done || !state.Valid {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("merge left the 101st open PR #%d on main unrefreshed with stale merge state %q", firstNumber, state.String)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// CHE-1417 review round 2 (Sol's FAIL on 8a04f1036): a failed base
// invalidation must not be acknowledged. GitHub redelivers a failed delivery,
// and the redelivery must clear the sibling's stale CLEAN verdict.
func TestPRMergeBaseInvalidationFailureIsRedelivered(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const installationID int64 = 1417201
	const sibling int32 = 1417301
	fx := newPRMergeWebhookFixture(t, installationID)
	now := time.Now().UTC()
	pr, err := testHandler.Queries.UpsertGitHubPullRequest(context.Background(), db.UpsertGitHubPullRequestParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installationID,
		RepoOwner: "acme", RepoName: "widget", PrNumber: sibling, Title: "unrelated sibling", State: "open",
		HtmlUrl:     fmt.Sprintf("https://github.com/acme/widget/pull/%d", sibling),
		PrCreatedAt: pgtype.Timestamptz{Time: now, Valid: true}, PrUpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
		HeadSha: "che1417-r2-sibling", ClearMergeableState: pgtype.Bool{Bool: true, Valid: true},
	})
	if err != nil {
		t.Fatalf("UpsertGitHubPullRequest: %v", err)
	}
	testPool.Exec(context.Background(), `UPDATE github_pull_request SET snapshot_base_ref='main', snapshot_head_sha=head_sha, snapshot_fetched_at=now(),
		api_mergeable='MERGEABLE', api_merge_state_status='CLEAN', checks_rollup_state='SUCCESS' WHERE id=$1`, pr.ID)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_ID", "123")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	client, err := ghsnapshot.NewClientFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	refresh := ghsnapshot.NewManagerWithFetcher(client, testHandler.Queries, testPool,
		func(_ context.Context, _ *ghsnapshot.Client, _ int64, _, _ string, number int32) (*ghsnapshot.PRSnapshot, error) {
			return nil, fmt.Errorf("test fetch for #%d", number)
		}, nil)
	previous := testHandler.PRRefresh
	testHandler.PRRefresh = refresh
	ctx, cancel := context.WithCancel(context.Background())
	refresh.Start(ctx)
	t.Cleanup(func() {
		cancel()
		testHandler.PRRefresh = previous
	})

	// Sol's fault: the sibling's invalidation UPDATE raises.
	for _, stmt := range []string{
		`CREATE OR REPLACE FUNCTION che1417_fail_invalidation() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN IF OLD.pr_number = 1417301 AND OLD.api_mergeable = 'MERGEABLE' AND NEW.api_mergeable IS NULL
		 THEN RAISE EXCEPTION 'che1417 injected invalidation failure'; END IF; RETURN NEW; END $$`,
		`CREATE TRIGGER che1417_fail_invalidation BEFORE UPDATE ON github_pull_request FOR EACH ROW EXECUTE FUNCTION che1417_fail_invalidation()`,
	} {
		if _, err := testPool.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("install failure trigger: %v", err)
		}
	}
	dropTrigger := func() {
		testPool.Exec(context.Background(), `DROP TRIGGER IF EXISTS che1417_fail_invalidation ON github_pull_request`)
		testPool.Exec(context.Background(), `DROP FUNCTION IF EXISTS che1417_fail_invalidation()`)
	}
	t.Cleanup(dropTrigger)

	payload := buildMergedPRWebhookBody(fx.child.Identifier, 1417300, "acme", "widget", installationID)
	payload["pull_request"].(map[string]any)["base"] = map[string]any{"ref": "main"}
	if w := postSignedGitHubCIEvent(t, fx.secret, "pull_request", payload); w.Code != http.StatusInternalServerError {
		t.Fatalf("failed base invalidation returned %d, want 500 so GitHub redelivers: %s", w.Code, w.Body.String())
	}
	staleState := func() pgtype.Text {
		var state pgtype.Text
		testPool.QueryRow(context.Background(), `SELECT api_merge_state_status FROM github_pull_request WHERE id=$1`, pr.ID).Scan(&state)
		return state
	}
	if state := staleState(); !state.Valid || state.String != "CLEAN" {
		t.Fatalf("failed invalidation changed the sibling's merge state to %+v", state)
	}

	dropTrigger()
	postSignedGitHubWebhook(t, fx.secret, payload, "che1417-r2-redelivery")
	if state := staleState(); state.Valid {
		t.Fatalf("redelivery left the sibling's stale merge state %q", state.String)
	}
}

// CHE-1665: a conflict always wakes the owner, a draft that is only behind
// does not, and a BEHIND wake never hides a later conflict on the same pair.

type mergeabilityFixture struct {
	set     func(head, mergeable, merge string)
	refresh func()
	count   func() int
	finish  func()
	draft   func(bool)
	// legacy seeds a ledger entry and processed receipt the way the build
	// before CHE-1665 wrote them: one key for DIRTY and BEHIND alike.
	legacy func(head, merge string)
}

func newMergeabilityFixture(t *testing.T, installationID int64, prNumber int32, head string) mergeabilityFixture {
	t.Helper()
	fx := newPRMergeWebhookFixture(t, installationID)
	agentID := createHandlerTestAgent(t, "CHE-1665 mergeability", nil)
	setIssueAssigneeDirect(t, fx.child.ID, "agent", agentID)
	pr := linkedPRForWakeup(t, fx, installationID, prNumber, head)
	setWorkspacePRWakeSetting(t, "github_enabled", true)

	var mu sync.Mutex
	current := ghsnapshot.PRSnapshot{HeadSHA: head, BaseRef: "main", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"}
	refresh := startSnapshotRefresh(t, installationID, prNumber, func() ghsnapshot.PRSnapshot {
		mu.Lock()
		defer mu.Unlock()
		return current
	})
	return mergeabilityFixture{
		set: func(h, mergeable, merge string) {
			mu.Lock()
			defer mu.Unlock()
			if h != head {
				if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET head_sha=$2 WHERE id=$1`, pr.ID, h); err != nil {
					t.Fatal(err)
				}
				head = h
			}
			current.HeadSHA, current.Mergeable, current.MergeStateStatus = h, mergeable, merge
		},
		refresh: refresh,
		count:   func() int { return prRuleWakeups(t, fx.child.ID, agentID, "pr_needs_attention") },
		finish: func() {
			testPool.Exec(context.Background(), `UPDATE agent_task_queue SET status='completed',completed_at=clock_timestamp() WHERE issue_id=$1 AND status IN ('queued','dispatched','running')`, fx.child.ID)
		},
		legacy: func(h, merge string) {
			ctx := context.Background()
			var wakeupID string
			var revision int64
			if err := testPool.QueryRow(ctx, `SELECT id, revision FROM issue_wakeup WHERE issue_id=$1 AND system_rule='pr_needs_attention'`, fx.child.ID).Scan(&wakeupID, &revision); err != nil {
				t.Fatalf("read attention wakeup: %v", err)
			}
			key := fmt.Sprintf("github:acme/widget#%d:mergeability:%s:main", prNumber, h)
			if _, err := testPool.Exec(ctx, `INSERT INTO issue_wakeup_pr_event(wakeup_id,event_key) VALUES($1,$2)`, wakeupID, key); err != nil {
				t.Fatalf("seed legacy ledger entry: %v", err)
			}
			if _, err := testPool.Exec(ctx, `INSERT INTO issue_wakeup_receipt(id,wakeup_id,revision,event_key,event_type,payload,processed_at)
				VALUES(gen_random_uuid(),$1,$2,$3,'pr.mergeability',jsonb_build_object('reason','mergeability','merge_state',$4::text,'head_sha',$5::text,'base_branch','main'),now())`,
				wakeupID, revision, key, merge, h); err != nil {
				t.Fatalf("seed legacy receipt: %v", err)
			}
		},
		draft: func(on bool) {
			state := "open"
			if on {
				state = "draft"
			}
			if _, err := testPool.Exec(context.Background(), `UPDATE github_pull_request SET state=$2 WHERE id=$1`, pr.ID, state); err != nil {
				t.Fatal(err)
			}
		},
	}
}

func TestPRMergeabilityDraftWakesOnConflictOnly(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newMergeabilityFixture(t, 1665101, 166501, "che1665-draft-a")
	fx.draft(true)

	fx.set("che1665-draft-a", "MERGEABLE", "BEHIND")
	fx.refresh()
	if got := fx.count(); got != 0 {
		t.Fatalf("BEHIND on a draft PR queued %d attention wakeups, want 0", got)
	}

	fx.set("che1665-draft-a", "CONFLICTING", "DIRTY")
	fx.refresh()
	if got := fx.count(); got != 1 {
		t.Fatalf("DIRTY on a draft PR queued %d attention wakeups, want 1", got)
	}
	fx.finish()

	// GitHub may report a conflicting draft as DRAFT; mergeable still says
	// CONFLICTING, which is the conflict.
	fx.set("che1665-draft-b", "CONFLICTING", "DRAFT")
	fx.refresh()
	if got := fx.count(); got != 2 {
		t.Fatalf("conflicting draft reported as DRAFT queued %d attention wakeups in total, want 2", got)
	}
	fx.finish()

	fx.draft(false)
	fx.set("che1665-draft-c", "MERGEABLE", "BEHIND")
	fx.refresh()
	if got := fx.count(); got != 3 {
		t.Fatalf("BEHIND on a ready PR queued %d attention wakeups in total, want 3", got)
	}
}

func TestPRMergeabilityBehindDoesNotSuppressLaterDirty(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newMergeabilityFixture(t, 1665102, 166502, "che1665-pair")

	fx.set("che1665-pair", "MERGEABLE", "BEHIND")
	fx.refresh()
	if got := fx.count(); got != 1 {
		t.Fatalf("BEHIND on a ready PR queued %d attention wakeups, want 1", got)
	}
	fx.finish()

	fx.set("che1665-pair", "CONFLICTING", "DIRTY")
	fx.refresh()
	if got := fx.count(); got != 2 {
		t.Fatalf("DIRTY after BEHIND on the same head and base queued %d attention wakeups in total, want 2", got)
	}
}

// A ledger entry written before this deploy used one key for both states. A
// legacy BEHIND entry must not hide a later DIRTY on its pair; a legacy DIRTY
// entry still deduplicates DIRTY.
func TestPRMergeabilityLegacyBehindEntryDoesNotSuppressDirty(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	fx := newMergeabilityFixture(t, 1665103, 166503, "che1665-legacy-seed")

	// The first wake creates the issue's attention wakeup the legacy rows hang off.
	fx.set("che1665-legacy-seed", "CONFLICTING", "DIRTY")
	fx.refresh()
	if got := fx.count(); got != 1 {
		t.Fatalf("seed DIRTY queued %d attention wakeups, want 1", got)
	}
	fx.finish()
	fx.legacy("che1665-legacy-behind", "BEHIND")
	fx.legacy("che1665-legacy-dirty", "DIRTY")

	fx.set("che1665-legacy-behind", "CONFLICTING", "DIRTY")
	fx.refresh()
	if got := fx.count(); got != 2 {
		t.Fatalf("DIRTY after a legacy BEHIND entry queued %d attention wakeups in total, want 2", got)
	}
	fx.finish()
	fx.refresh()
	if got := fx.count(); got != 2 {
		t.Fatalf("repeated DIRTY on the same pair woke again: %d attention wakeups in total, want 2", got)
	}

	fx.set("che1665-legacy-dirty", "CONFLICTING", "DIRTY")
	fx.refresh()
	if got := fx.count(); got != 2 {
		t.Fatalf("DIRTY after a legacy DIRTY entry woke again: %d attention wakeups in total, want 2", got)
	}
	fx.set("che1665-legacy-dirty", "MERGEABLE", "BEHIND")
	fx.refresh()
	if got := fx.count(); got != 2 {
		t.Fatalf("BEHIND after a legacy DIRTY entry woke: %d attention wakeups in total, want 2", got)
	}
}

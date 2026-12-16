package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-13086: issue.protected_path.allow_once is the card an agent proposes when
// the push broker refuses a protected path. The owner approves it with a
// passkey; the approval mints the one-time exception of CHE-13084 for the exact
// issue, branch and commit and wakes the blocked run. The policy never changes.

type allowOnceFixture struct {
	pendingAction
}

func allowOnceParams(issueID string) map[string]any {
	return map[string]any{
		"issue_id": issueID, "repo_id": "129714106", "branch": exceptionBranch, "head_sha": sha40,
		"paths": []string{"AGENTS.md"}, "ttl_seconds": 1800, "reason": "CHE-12848 upstream AGENTS.md line, reviewed",
	}
}

func proposeAllowOnce(test *testing.T, status int, tweak func(params map[string]any)) (singleCallFixture, string) {
	test.Helper()
	fixture := newActionFixture(test)
	params := allowOnceParams(fixture.issueID)
	if tweak != nil {
		tweak(params)
	}
	body := fixture.withAction(map[string]any{"type": protectedPathAllowOnceType, "version": 1, "params": params})
	return fixture, fixture.respond(test, body, status, nil)
}

func newPendingAllowOnce(test *testing.T) allowOnceFixture {
	test.Helper()
	return newPendingAllowOnceFor(test, nil)
}

func newPendingAllowOnceFor(test *testing.T, tweak func(params map[string]any)) allowOnceFixture {
	test.Helper()
	fixture := newActionFixture(test)
	params := allowOnceParams(fixture.issueID)
	if tweak != nil {
		tweak(params)
	}
	body := fixture.withAction(map[string]any{"type": protectedPathAllowOnceType, "version": 1, "params": params})
	var created actionResponse
	fixture.respond(test, body, http.StatusCreated, &created)
	dbfx.Cleanup(test, `DELETE FROM decision_answer WHERE decision_request_id = $1`, created.ID)
	dbfx.Cleanup(test, `DELETE FROM run_capability_grant WHERE issue_id = $1`, fixture.issueID)
	return allowOnceFixture{pendingAction{fixture, created.ID, created.Action.ID}}
}

func (action allowOnceFixture) grants(test *testing.T) int {
	test.Helper()
	return exceptionRows(test, action.issueID)
}

// policyRows snapshots the workspace's protected_path_policy rows.
func policyRows(test *testing.T) string {
	test.Helper()
	var snapshot string
	dbfx.QueryRow(test, `SELECT COALESCE(string_agg(name || ':' || patterns::text || ':' || updated_at::text, '|' ORDER BY name), '') FROM protected_path_policy WHERE workspace_id = $1`, testWorkspaceID).Scan(&snapshot)
	return snapshot
}

func TestAllowOnceIsRegisteredOwnerOnlyWithAPasskeyAndAnExecutor(test *testing.T) {
	definition, ok := decisionaction.Lookup(protectedPathAllowOnceType, 1)
	if !ok {
		test.Fatal("issue.protected_path.allow_once is not on the allow table")
	}
	if definition.Passkey != decisionaction.PasskeyRequired || !definition.OwnerOnly || definition.Target != decisionaction.TargetIssue {
		test.Fatalf("definition = passkey %v, owner-only %v, target %q; want required, true, issue", definition.Passkey, definition.OwnerOnly, definition.Target)
	}
	if _, ok := decisionActionExecutors[protectedPathAllowOnceType]; !ok {
		test.Fatal("issue.protected_path.allow_once has no executor")
	}
}

func TestAllowOnceProposalMintsNothingUntilApproval(test *testing.T) {
	pending := newPendingAllowOnce(test)
	if n := pending.grants(test); n != 0 {
		test.Fatalf("exceptions = %d before approval, want 0", n)
	}
	if got := pending.state(test); got != "pending" {
		test.Fatalf("action state = %s, want pending", got)
	}
}

func TestAllowOnceApprovalMintsOneBoundExceptionAndLeavesThePolicy(test *testing.T) {
	pending := newPendingAllowOnce(test)
	seedPolicy(test, "default", "**/AGENTS.md", ".github/**")
	policyBefore := policyRows(test)
	if !strings.Contains(policyBefore, "**/AGENTS.md") {
		test.Fatalf("the seeded policy is not in the snapshot: %q", policyBefore)
	}
	out := pending.approveAccepted(test)
	if out.State != "executed" {
		test.Fatalf("outcome = %+v, want executed", out)
	}
	if n := pending.grants(test); n != 1 {
		test.Fatalf("exceptions = %d after approval, want 1", n)
	}
	var branch, sha, repo, scope string
	var paths []string
	var ttl float64
	var grantedBy string
	dbfx.QueryRow(test, `SELECT pinned_branch, pinned_head_sha, pinned_repo_id, scopes[1], pinned_paths, extract(epoch FROM expires_at - created_at), granted_by_member_id::text
		FROM run_capability_grant WHERE issue_id = $1 AND pinned_branch IS NOT NULL`, pending.issueID).Scan(&branch, &sha, &repo, &scope, &paths, &ttl, &grantedBy)
	if branch != exceptionBranch || sha != sha40 || repo != "129714106" || scope != "protected_paths:default" || len(paths) != 1 || paths[0] != "AGENTS.md" || ttl != 1800 {
		test.Fatalf("grant = %s %s %s %s %v ttl %v", branch, sha, repo, scope, paths, ttl)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM member WHERE id = $1 AND user_id = $2`, grantedBy, pending.humanID); n != 1 {
		test.Fatalf("grant is not attributed to the approving member %s", pending.humanID)
	}
	if after := policyRows(test); after != policyBefore {
		test.Fatalf("protected_path_policy changed:\nbefore %q\nafter  %q", policyBefore, after)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM workspace_audit_event WHERE kind = 'issue.protected_path_exception.create' AND target_id = $1`, pending.issueID); n != 1 {
		test.Fatalf("audit rows = %d, want 1", n)
	}
	// The daemon read is what the push broker enforces.
	exceptions := daemonExceptions(test, pending.taskID)
	if len(exceptions) != 1 || exceptions[0].Branch != exceptionBranch || exceptions[0].HeadSHA != sha40 || !exceptions[0].Active {
		test.Fatalf("daemon exceptions = %+v, want the one approved exception", exceptions)
	}
}

func TestAllowOnceReplayAndRejectMintNothingMore(test *testing.T) {
	rejected := newPendingAllowOnce(test)
	rejected.reject(test, withVerifier(acceptingVerifier), http.StatusOK)
	if n := rejected.grants(test); n != 0 {
		test.Fatalf("exceptions = %d after reject, want 0", n)
	}
	approved := newPendingAllowOnce(test)
	approved.approveAccepted(test)
	approved.approve(test, withVerifier(acceptingVerifier), approved.claim(test, map[string]string{}), http.StatusConflict)
	if n := approved.grants(test); n != 1 {
		test.Fatalf("exceptions = %d after a replayed approval, want 1", n)
	}
}

// The agent proposes through the real route, ends its run, and the owner's
// approval wakes it once: no fingerprint or answer row is written by hand.
func TestAllowOnceApprovalWakesTheBlockedRunOnce(test *testing.T) {
	resetDecisionLease(test)
	useProposalGuard(test)
	fixture := newProposalFixture(test)
	dbfx.Cleanup(test, `DELETE FROM run_capability_grant WHERE issue_id = $1`, fixture.issueID)
	view := fixture.propose(test, map[string]any{
		"issue_id": fixture.issueID, "action_type": protectedPathAllowOnceType, "version": 1, "for": fixture.humanID,
		"params": allowOnceParams(fixture.issueID),
	}, http.StatusCreated)
	dbfx.Cleanup(test, `DELETE FROM decision_answer WHERE decision_request_id = $1`, view.ID)
	var actionID string
	dbfx.QueryRow(test, `SELECT id::text FROM decision_action WHERE decision_request_id = $1`, view.ID).Scan(&actionID)
	// The blocked run ends; nothing else is queued for the issue.
	dbfx.Exec(test, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE issue_id = $1`, fixture.issueID)
	pending := pendingAction{fixture, view.ID, actionID}

	pending.approveAccepted(test)
	_, runner := newDecisionRunnerFixture(test)
	decisionPass(test, runner)
	decisionPass(test, runner)
	if n := dbfx.Count(test, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status IN ('queued', 'dispatched', 'running')`, fixture.issueID); n != 1 {
		test.Fatalf("runs enqueued after approval = %d, want 1", n)
	}
	if n := dbfx.Count(test, `SELECT count(*) FROM decision_answer WHERE decision_request_id = $1 AND woken_at IS NOT NULL AND wake_outcome = 'run_enqueued'`, view.ID); n != 1 {
		test.Fatalf("woken card answers = %d, want 1", n)
	}
	if n := exceptionRows(test, fixture.issueID); n != 1 {
		test.Fatalf("exceptions after approval = %d, want 1", n)
	}
}

func TestAllowOnceRefusesANonOwnerApprover(test *testing.T) {
	for _, role := range []string{"admin", "member"} {
		test.Run(role, func(test *testing.T) {
			pending := newPendingAllowOnce(test)
			makeApproverOwner(test, pending.pendingAction, role)
			body := pending.approve(test, withVerifier(acceptingVerifier), pending.claim(test, map[string]string{}), http.StatusForbidden)
			if !strings.Contains(body, "class_needs_owner") {
				test.Fatalf("body %q; want class_needs_owner", body)
			}
			pending.assertUntouched(test)
			if n := pending.grants(test); n != 0 {
				test.Fatalf("exceptions = %d for a %s approver, want 0", n, role)
			}
		})
	}
}

func TestAllowOnceRefusesAgentCallers(test *testing.T) {
	pending := newPendingAllowOnce(test)
	for _, source := range []string{"task_token", "agent_pat"} {
		request := pending.decide("approve", pending.humanID, source)
		testutil.Call(test, withVerifier(acceptingVerifier).ApproveDecisionAction, request).Want(http.StatusForbidden)
	}
	pending.assertUntouched(test)
	if n := pending.grants(test); n != 0 {
		test.Fatalf("exceptions = %d after agent attempts, want 0", n)
	}
}

func TestAllowOnceProposalRefusesWhatTheEndpointRefuses(test *testing.T) {
	other := dbfx.Issue(test, "another issue")
	for name, tc := range map[string]struct {
		tweak func(map[string]any)
		want  string
	}{
		"another issue":      {func(p map[string]any) { p["issue_id"] = other }, "target_issue_mismatch"},
		"refs prefix":        {func(p map[string]any) { p["branch"] = "refs/heads/main" }, "branch"},
		"dot dot branch":     {func(p map[string]any) { p["branch"] = "agent/../main" }, "branch"},
		"short sha":          {func(p map[string]any) { p["head_sha"] = "abc123" }, "head_sha"},
		"upper case sha":     {func(p map[string]any) { p["head_sha"] = strings.ToUpper(sha40) }, "head_sha"},
		"repo name":          {func(p map[string]any) { p["repo_id"] = "cheese-work/multica" }, "repo_id"},
		"no paths":           {func(p map[string]any) { p["paths"] = []string{} }, "paths"},
		"escaping path":      {func(p map[string]any) { p["paths"] = []string{"../etc/passwd"} }, "paths"},
		"absolute path":      {func(p map[string]any) { p["paths"] = []string{"/AGENTS.md"} }, "paths"},
		"ttl over one hour":  {func(p map[string]any) { p["ttl_seconds"] = 3601 }, "ttl_seconds"},
		"ttl zero":           {func(p map[string]any) { p["ttl_seconds"] = 0 }, "ttl_seconds"},
		"no reason":          {func(p map[string]any) { p["reason"] = "  " }, "reason"},
		"unknown field":      {func(p map[string]any) { p["policy"] = "default" }, "policy"},
		"policy name widens": {func(p map[string]any) { p["patterns"] = []string{"**"} }, "patterns"},
	} {
		test.Run(name, func(test *testing.T) {
			fixture, text := proposeAllowOnce(test, http.StatusBadRequest, tc.tweak)
			if !strings.Contains(text, tc.want) {
				test.Fatalf("body %q; want it to name %q", text, tc.want)
			}
			if n := exceptionRows(test, fixture.issueID); n != 0 {
				test.Fatalf("exceptions = %d after a refused proposal", n)
			}
		})
	}
}

func TestAllowOnceNormalizeIsCanonical(test *testing.T) {
	first, _, err := normalizeProtectedPathAllowOnce(rawJSON(test, map[string]any{
		"issue_id": "01A27936-DC61-74B2-9253-2CFC6DB5FD89", "repo_id": "1", "branch": "a/b", "head_sha": sha40,
		"paths": []string{"b.md", "a.md", "b.md"}, "reason": " why ",
	}), nil)
	if err != nil {
		test.Fatal(err)
	}
	second, _, err := normalizeProtectedPathAllowOnce(rawJSON(test, map[string]any{
		"issue_id": "01a27936-dc61-74b2-9253-2cfc6db5fd89", "repo_id": "1", "branch": "a/b", "head_sha": sha40,
		"paths": []string{"a.md", "b.md"}, "ttl_seconds": 3600, "reason": "why",
	}), nil)
	if err != nil {
		test.Fatal(err)
	}
	if string(first) != string(second) {
		test.Fatalf("same intent, different bytes:\n%s\n%s", first, second)
	}
	if !strings.Contains(string(first), `"ttl_seconds":3600`) {
		test.Fatalf("default lifetime is not explicit: %s", first)
	}
}

func TestAllowOnceCardShowsWhatIsAllowedAndThatThePolicyIsUnchanged(test *testing.T) {
	pending := newPendingAllowOnce(test)
	card := pending.cardAction(test)
	fields := previewFields(test, card)
	assertPreviewDigest(test, card.Preview)
	if got := fields["Paths"]; got[1] != "AGENTS.md" {
		test.Fatalf("Paths = %v, want AGENTS.md", got)
	}
	if got := fields["Push"]; !strings.Contains(got[1], sha40[:12]) || !strings.Contains(got[1], exceptionBranch) {
		test.Fatalf("Push = %v, want the commit and the branch", got)
	}
	if got := fields["Expires"]; got[1] != "30 min after approval" {
		test.Fatalf("Expires = %v, want 30 min after approval", got)
	}
	if got := fields["Workspace policy"]; got[0] != "unchanged" || got[1] != "unchanged" {
		test.Fatalf("Workspace policy = %v, want unchanged", got)
	}
}

func rawJSON(test *testing.T, value any) json.RawMessage {
	test.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		test.Fatal(err)
	}
	return raw
}

// The registry fixture lives here, not in actionFixtures' literal, so adding it
// does not realign that table.
func init() {
	actionFixtures[protectedPathAllowOnceType] = `{"issue_id":"` + fixtureID + `","repo_id":"1","branch":"agent/x/task","head_sha":"` + sha40 + `","paths":["AGENTS.md"],"reason":"reviewed"}`
}

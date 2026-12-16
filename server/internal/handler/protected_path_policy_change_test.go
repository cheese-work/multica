package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// A protected-path policy change that waits for a person (CHE-13172). The CLI,
// holding a personal token, opens a pending change and polls it. Only the
// owner's browser session, with a passkey assertion over the exact change,
// applies it. A cancel, a rejection or a timeout leaves the policy as it was.

type pendingChange struct {
	policyEdit
}

func newPendingChange(test *testing.T) pendingChange {
	return pendingChange{newPolicyEdit(test, 1)}
}

type changeView struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Delete     bool     `json:"delete"`
	Patterns   []string `json:"patterns"`
	BaseSHA256 string   `json:"base_sha256"`
	AfterSHA   string   `json:"after_sha256"`
	ExpiresAt  string   `json:"expires_at"`
	SignPath   string   `json:"sign_path"`
}

func (p pendingChange) changeRequest(method, name, id, suffix, user, source string, body any) *http.Request {
	path := "/api/workspaces/" + p.workspace + "/protected-path-policy-changes/" + id + suffix
	request := enrollRequest(path, user, source, body)
	request.Method = method
	return withURLParams(request, "id", p.workspace, "name", name, "changeId", id)
}

func (p pendingChange) callChange(handler http.HandlerFunc, method, id, suffix, user, source string, body any, status int) string {
	p.test.Helper()
	return testutil.Call(p.test, handler, p.changeRequest(method, "default", id, suffix, user, source, body)).Want(status).Text()
}

// open asks, as the CLI does with a personal token, to replace name with patterns,
// or to delete it when patterns is nil.
func (p pendingChange) open(name string, patterns []string, base, source string, status int) (changeView, string) {
	p.test.Helper()
	body := map[string]any{"base_sha256": base}
	if patterns == nil {
		body["delete"] = true
	} else {
		body["patterns"] = patterns
	}
	text := p.call(p.handler.OpenProtectedPathPolicyChange, http.MethodPost, name, "/changes", p.owner, source, body, status)
	var view changeView
	if status == http.StatusCreated {
		decodeJSON(p.test, text, &view)
	}
	return view, text
}

func (p pendingChange) poll(id, source string) changeView {
	p.test.Helper()
	var view changeView
	decodeJSON(p.test, p.callChange(p.handler.GetProtectedPathPolicyChange, http.MethodGet, id, "", p.owner, source, nil, http.StatusOK), &view)
	return view
}

func (p pendingChange) challengeChange(id string, status int) issuedChallenge {
	p.test.Helper()
	text := p.callChange(p.handler.ChallengeProtectedPathPolicyChange, http.MethodPost, id, "/challenge", p.owner, "interactive_jwt", nil, status)
	var issued issuedChallenge
	if status == http.StatusOK {
		decodeJSON(p.test, text, &issued)
	}
	return issued
}

func (p pendingChange) approve(id string, assertion any, status int) string {
	p.test.Helper()
	return p.callChange(p.handler.ApproveProtectedPathPolicyChange, http.MethodPost, id, "/approve", p.owner, "interactive_jwt", map[string]any{"assertion": assertion}, status)
}

func (p pendingChange) signAndApprove(id string, status int) string {
	p.test.Helper()
	return p.approve(id, p.sign(0, p.challengeChange(id, http.StatusOK)), status)
}

func (p pendingChange) expire(id string) {
	p.test.Helper()
	dbfx.Exec(p.test, `UPDATE protected_path_policy_change SET expires_at = now() - interval '1 second' WHERE id = $1`, id)
}

func TestPendingChangeOpensWithoutWritingAndWaitsForTheBrowser(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	view, _ := p.open("default", policyA, base, "pat", http.StatusCreated)
	if view.ID == "" || view.Status != "pending" || view.Name != "default" || view.BaseSHA256 != base || view.ExpiresAt == "" || view.SignPath == "" {
		test.Fatalf("opened change = %+v, want a pending change that names where to sign", view)
	}
	mustContain(test, view.SignPath, view.ID)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want an open change to write nothing", got)
	}
	if polled := p.poll(view.ID, "pat"); polled.Status != "pending" {
		test.Fatalf("polled status = %q, want pending", polled.Status)
	}
	// The unsigned write routes stay shut to the token the CLI holds.
	p.put("default", policyA, base, nil, http.StatusForbidden)
}

func TestPendingChangeAppliesOnceTheOwnerSignsInTheBrowser(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	view, _ := p.open("default", policyA, base, "pat", http.StatusCreated)
	p.signAndApprove(view.ID, http.StatusOK)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want the signed patterns", got)
	}
	if polled := p.poll(view.ID, "pat"); polled.Status != "applied" {
		test.Fatalf("polled status = %q, want applied", polled.Status)
	}
	rows := auditRowsFor(test, "workspace.protected_path_policy.update", p.workspace)
	if len(rows) != 1 || rows[0].ActorID != p.owner {
		test.Fatalf("audit rows = %+v, want one write by the signing owner", rows)
	}
	// A signed change is spent: it cannot be signed or applied again.
	p.callChange(p.handler.ChallengeProtectedPathPolicyChange, http.MethodPost, view.ID, "/challenge", p.owner, "interactive_jwt", nil, http.StatusConflict)
}

func TestPendingDeleteAppliesOnceSigned(test *testing.T) {
	p := newPendingChange(test)
	p.putSigned("default", policyA, p.read("default").SHA256, http.StatusOK)
	view, _ := p.open("default", nil, p.read("default").SHA256, "pat", http.StatusCreated)
	if !view.Delete {
		test.Fatalf("opened change = %+v, want a delete", view)
	}
	p.signAndApprove(view.ID, http.StatusOK)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want the policy deleted", got)
	}
	if polled := p.poll(view.ID, "pat"); polled.Status != "applied" {
		test.Fatalf("polled status = %q, want applied", polled.Status)
	}
}

func TestPendingChangeCancelLeavesThePolicy(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	p.callChange(p.handler.CancelProtectedPathPolicyChange, http.MethodPost, view.ID, "/cancel", p.owner, "pat", nil, http.StatusOK)
	if polled := p.poll(view.ID, "pat"); polled.Status != "cancelled" {
		test.Fatalf("polled status = %q, want cancelled", polled.Status)
	}
	// A cancelled change cannot be signed, even with a challenge issued before the cancel.
	p.challengeChange(view.ID, http.StatusConflict)
	p.approve(view.ID, map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}, http.StatusConflict)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestPendingChangeSignedBeforeCancelCannotBeSpentAfter(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	assertion := p.sign(0, p.challengeChange(view.ID, http.StatusOK))
	p.callChange(p.handler.CancelProtectedPathPolicyChange, http.MethodPost, view.ID, "/cancel", p.owner, "pat", nil, http.StatusOK)
	p.approve(view.ID, assertion, http.StatusConflict)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want the cancelled change not to apply", got)
	}
}

func TestPendingChangeRejectLeavesThePolicy(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	// Only the browser session rejects; the CLI token cancels instead.
	p.callChange(p.handler.RejectProtectedPathPolicyChange, http.MethodPost, view.ID, "/reject", p.owner, "pat", nil, http.StatusForbidden)
	p.callChange(p.handler.RejectProtectedPathPolicyChange, http.MethodPost, view.ID, "/reject", p.owner, "interactive_jwt", nil, http.StatusOK)
	if polled := p.poll(view.ID, "pat"); polled.Status != "rejected" {
		test.Fatalf("polled status = %q, want rejected", polled.Status)
	}
	p.challengeChange(view.ID, http.StatusConflict)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestPendingChangeExpiryLeavesThePolicy(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	assertion := p.sign(0, p.challengeChange(view.ID, http.StatusOK))
	p.expire(view.ID)
	if polled := p.poll(view.ID, "pat"); polled.Status != "expired" {
		test.Fatalf("polled status = %q, want expired", polled.Status)
	}
	p.approve(view.ID, assertion, http.StatusConflict)
	p.challengeChange(view.ID, http.StatusConflict)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want an expired change not to apply", got)
	}
}

func TestPendingChangeGoesStaleWhenThePolicyMovesFirst(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	view, _ := p.open("default", policyA, base, "pat", http.StatusCreated)
	p.putSigned("default", policyB, base, http.StatusOK)
	// The challenge refuses a stale base and the change ends as stale.
	p.challengeChange(view.ID, http.StatusConflict)
	if polled := p.poll(view.ID, "pat"); polled.Status != "stale" {
		test.Fatalf("polled status = %q, want stale", polled.Status)
	}
	if got := p.stored("default"); got != "deploy/**" {
		test.Fatalf("stored = %q, want the newer policy untouched", got)
	}
}

func TestPendingChangeGoesStaleWhenThePolicyMovesAfterTheChallenge(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	view, _ := p.open("default", policyA, base, "pat", http.StatusCreated)
	assertion := p.sign(0, p.challengeChange(view.ID, http.StatusOK))
	p.putSigned("default", policyB, base, http.StatusOK)
	p.approve(view.ID, assertion, http.StatusConflict)
	if polled := p.poll(view.ID, "pat"); polled.Status != "stale" {
		test.Fatalf("polled status = %q, want stale", polled.Status)
	}
	if got := p.stored("default"); got != "deploy/**" {
		test.Fatalf("stored = %q, want the newer policy untouched", got)
	}
}

func TestPendingChangeAgentsCannotOpenOrCompleteOne(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	for _, source := range []string{"task_token", "cloud_pat", "mcp"} {
		p.open("default", policyA, base, source, http.StatusForbidden)
	}
	view, _ := p.open("default", policyA, base, "pat", http.StatusCreated)
	assertion := p.sign(0, p.challengeChange(view.ID, http.StatusOK))
	for _, source := range []string{"task_token", "cloud_pat", "mcp"} {
		p.callChange(p.handler.GetProtectedPathPolicyChange, http.MethodGet, view.ID, "", p.owner, source, nil, http.StatusForbidden)
		p.callChange(p.handler.CancelProtectedPathPolicyChange, http.MethodPost, view.ID, "/cancel", p.owner, source, nil, http.StatusForbidden)
	}
	// The owner's own token reads and cancels, but only a browser session signs.
	for _, source := range []string{"task_token", "cloud_pat", "mcp", "pat", "daemon_token"} {
		p.callChange(p.handler.ChallengeProtectedPathPolicyChange, http.MethodPost, view.ID, "/challenge", p.owner, source, nil, http.StatusForbidden)
		p.callChange(p.handler.ApproveProtectedPathPolicyChange, http.MethodPost, view.ID, "/approve", p.owner, source, map[string]any{"assertion": assertion}, http.StatusForbidden)
		p.callChange(p.handler.RejectProtectedPathPolicyChange, http.MethodPost, view.ID, "/reject", p.owner, source, nil, http.StatusForbidden)
	}
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want an agent not to complete a change", got)
	}
}

func TestPendingChangeApproveNeedsAValidAssertion(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	p.approve(view.ID, nil, http.StatusForbidden)
	p.approve(view.ID, map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}, http.StatusForbidden)
	// A signature over another change is no signature over this one.
	other, _ := p.open("default", policyB, p.read("default").SHA256, "pat", http.StatusCreated)
	p.approve(view.ID, p.sign(0, p.challengeChange(other.ID, http.StatusOK)), http.StatusForbidden)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
	if polled := p.poll(view.ID, "pat"); polled.Status != "pending" {
		test.Fatalf("polled status = %q, want a refused signature to leave the change pending", polled.Status)
	}
}

func TestPendingChangeOnlyTheOwnerOpensAndSigns(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	for _, role := range []string{"member", "admin"} {
		user := enrollUser(test)
		dbfx.Member(test, p.workspace, user, role)
		body := map[string]any{"patterns": policyA, "base_sha256": base}
		p.call(p.handler.OpenProtectedPathPolicyChange, http.MethodPost, "default", "/changes", user, "pat", body, http.StatusForbidden)
	}
	view, _ := p.open("default", policyA, base, "pat", http.StatusCreated)
	member := enrollUser(test)
	dbfx.Member(test, p.workspace, member, "member")
	p.callChange(p.handler.GetProtectedPathPolicyChange, http.MethodGet, view.ID, "", member, "pat", nil, http.StatusForbidden)
	p.callChange(p.handler.ChallengeProtectedPathPolicyChange, http.MethodPost, view.ID, "/challenge", member, "interactive_jwt", nil, http.StatusForbidden)
	p.callChange(p.handler.CancelProtectedPathPolicyChange, http.MethodPost, view.ID, "/cancel", member, "pat", nil, http.StatusForbidden)
}

func TestPendingChangeRefusesABadChange(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	for _, patterns := range [][]string{{}, {""}, {"/etc/**"}, {"../x"}, make([]string, 65)} {
		_, text := p.open("default", patterns, base, "pat", http.StatusBadRequest)
		mustContain(test, text, "1 to 64 relative paths")
	}
	p.open("default", policyA, "short", "pat", http.StatusBadRequest)
	p.open("bad name", policyA, base, "pat", http.StatusBadRequest)
	// Nothing is stored, so a delete has nothing to remove.
	p.open("default", nil, base, "pat", http.StatusNotFound)
	// A base that is no longer current is refused when the change opens.
	p.putSigned("default", policyA, base, http.StatusOK)
	_, text := p.open("default", policyB, base, "pat", http.StatusConflict)
	mustContain(test, text, p.read("default").SHA256)
}

func TestPendingChangeIsRefusedWithoutPasskeysConfigured(test *testing.T) {
	p := newPendingChange(test)
	p.handler.Passkeys = nil
	body := map[string]any{"patterns": policyA, "base_sha256": p.read("default").SHA256}
	mustContain(test, p.call(p.handler.OpenProtectedPathPolicyChange, http.MethodPost, "default", "/changes", p.owner, "pat", body, http.StatusForbidden), "passkeys_unavailable")
}

func TestPendingChangeOfAnotherWorkspaceIsNotFound(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	other := newPendingChange(test)
	other.callChange(other.handler.GetProtectedPathPolicyChange, http.MethodGet, view.ID, "", other.owner, "pat", nil, http.StatusNotFound)
	other.callChange(other.handler.CancelProtectedPathPolicyChange, http.MethodPost, view.ID, "/cancel", other.owner, "pat", nil, http.StatusNotFound)
	if polled := p.poll(view.ID, "pat"); polled.Status != "pending" {
		test.Fatalf("polled status = %q, want another workspace's cancel to change nothing", polled.Status)
	}
}

func TestPendingChangeAuditFailureLeavesItPendingAndThePolicyUntouched(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	failAuditInsertForKind(test, "workspace.protected_path_policy.update", p.workspace)
	mustContain(test, p.signAndApprove(view.ID, http.StatusInternalServerError), "audit log write failed")
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want the write rolled back", got)
	}
	if polled := p.poll(view.ID, "pat"); polled.Status != "pending" {
		test.Fatalf("polled status = %q, want the change still pending after the rollback", polled.Status)
	}
}

// The CLI says how long it waits, and the server ends the change then, so a
// cancel that never arrives cannot leave it signable (CHE-13172 review).
func TestPendingChangeEndsAtTheWaitTheCLIAskedFor(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	body := map[string]any{"patterns": policyA, "base_sha256": base, "ttl_seconds": 1}
	var view changeView
	decodeJSON(test, p.call(p.handler.OpenProtectedPathPolicyChange, http.MethodPost, "default", "/changes", p.owner, "pat", body, http.StatusCreated), &view)
	assertion := p.sign(0, p.challengeChange(view.ID, http.StatusOK))
	time.Sleep(1200 * time.Millisecond)
	// No cancel ever arrived; the change still cannot be signed.
	p.approve(view.ID, assertion, http.StatusConflict)
	if polled := p.poll(view.ID, "pat"); polled.Status != "expired" {
		test.Fatalf("polled status = %q, want expired at the requested wait", polled.Status)
	}
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestPendingChangeWaitIsCappedAndOnlyForAPendingChange(test *testing.T) {
	p := newPendingChange(test)
	base := p.read("default").SHA256
	var view changeView
	body := map[string]any{"patterns": policyA, "base_sha256": base, "ttl_seconds": 86400}
	decodeJSON(test, p.call(p.handler.OpenProtectedPathPolicyChange, http.MethodPost, "default", "/changes", p.owner, "pat", body, http.StatusCreated), &view)
	expires, err := time.Parse(time.RFC3339, view.ExpiresAt)
	if err != nil || time.Until(expires) > policyChangeTTL+time.Minute {
		test.Fatalf("expires_at = %q, want at most %s ahead", view.ExpiresAt, policyChangeTTL)
	}
	body["ttl_seconds"] = -1
	p.call(p.handler.OpenProtectedPathPolicyChange, http.MethodPost, "default", "/changes", p.owner, "pat", body, http.StatusBadRequest)
	// A direct write or a challenge takes no wait.
	body["ttl_seconds"] = 5
	p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", p.owner, "interactive_jwt", body, http.StatusBadRequest)
	p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, "default", "", p.owner, "interactive_jwt", body, http.StatusBadRequest)
}

// A cancel that loses to a signature reports how the change really ended.
func TestPendingChangeCancelAfterApprovalReportsApplied(test *testing.T) {
	p := newPendingChange(test)
	view, _ := p.open("default", policyA, p.read("default").SHA256, "pat", http.StatusCreated)
	p.signAndApprove(view.ID, http.StatusOK)
	text := p.callChange(p.handler.CancelProtectedPathPolicyChange, http.MethodPost, view.ID, "/cancel", p.owner, "pat", nil, http.StatusConflict)
	mustContain(test, text, `"status":"applied"`)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want the signed change kept", got)
	}
}

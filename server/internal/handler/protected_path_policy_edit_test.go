package handler

import (
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// Every protected-path policy write carries a person's passkey assertion over
// the exact change (CHE-13171). These tests drive a workspace owner with an
// enrolled passkey through the challenge route and the signed PUT and DELETE.

type policyEdit struct{ *gateFixture }

func newPolicyEdit(test *testing.T, passkeys int) policyEdit {
	return policyEdit{newGateFixture(test, passkeys)}
}

func (p policyEdit) request(method, name, suffix, user, source string, body any) *http.Request {
	path := "/api/workspaces/" + p.workspace + "/protected-path-policies/" + url.PathEscape(name) + suffix
	request := enrollRequest(path, user, source, body)
	request.Method = method
	return withURLParams(request, "id", p.workspace, "name", name)
}

func (p policyEdit) call(handler http.HandlerFunc, method, name, suffix, user, source string, body any, status int) string {
	p.test.Helper()
	return testutil.Call(p.test, handler, p.request(method, name, suffix, user, source, body)).Want(status).Text()
}

func (p policyEdit) read(name string) policyViewSHA {
	p.test.Helper()
	var got policyViewSHA
	decodeJSON(p.test, p.call(p.handler.GetProtectedPathPolicy, http.MethodGet, name, "", p.owner, "interactive_jwt", nil, http.StatusOK), &got)
	return got
}

// challenge asks to replace name with patterns, or to delete it when patterns is nil.
func (p policyEdit) challenge(name string, patterns []string, base string, status int) (issuedChallenge, string) {
	p.test.Helper()
	body := map[string]any{"base_sha256": base}
	if patterns == nil {
		body["delete"] = true
	} else {
		body["patterns"] = patterns
	}
	text := p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, name, "/challenge", p.owner, "interactive_jwt", body, status)
	var issued issuedChallenge
	if status == http.StatusOK {
		decodeJSON(p.test, text, &issued)
	}
	return issued, text
}

func (p policyEdit) put(name string, patterns []string, base string, assertion any, status int) string {
	p.test.Helper()
	body := map[string]any{"patterns": patterns, "base_sha256": base}
	if assertion != nil {
		body["assertion"] = assertion
	}
	return p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, name, "", p.owner, "interactive_jwt", body, status)
}

func (p policyEdit) del(name, base string, assertion any, status int) string {
	p.test.Helper()
	body := map[string]any{"base_sha256": base}
	if assertion != nil {
		body["assertion"] = assertion
	}
	return p.call(p.handler.DeleteProtectedPathPolicy, http.MethodDelete, name, "", p.owner, "interactive_jwt", body, status)
}

func (p policyEdit) putSigned(name string, patterns []string, base string, status int) string {
	p.test.Helper()
	issued, _ := p.challenge(name, patterns, base, http.StatusOK)
	return p.put(name, patterns, base, p.sign(0, issued), status)
}

func (p policyEdit) delSigned(name, base string, status int) string {
	p.test.Helper()
	issued, _ := p.challenge(name, nil, base, http.StatusOK)
	return p.del(name, base, p.sign(0, issued), status)
}

// stored is the comma-joined stored patterns, or "" when the policy has no row.
func (p policyEdit) stored(name string) string {
	p.test.Helper()
	var joined string
	dbfx.QueryRow(p.test, `SELECT COALESCE((SELECT array_to_string(patterns, ',') FROM protected_path_policy WHERE workspace_id = $1 AND name = $2), '')`, p.workspace, name).Scan(&joined)
	return joined
}

type policyViewSHA struct {
	Name     string   `json:"name"`
	Patterns []string `json:"patterns"`
	Source   string   `json:"source"`
	SHA256   string   `json:"sha256"`
}

var (
	policyA = []string{".github/**", "skills/**"}
	policyB = []string{"deploy/**"}
)

func TestProtectedPathPolicyWriteSucceedsOnceSigned(test *testing.T) {
	p := newPolicyEdit(test, 1)
	before := p.read("default")
	if before.Source != "initial" || before.SHA256 == "" {
		test.Fatalf("unwritten policy = %+v, want the initial one with a digest", before)
	}
	p.putSigned("default", policyA, before.SHA256, http.StatusOK)
	after := p.read("default")
	if after.Source != "workspace" || !reflect.DeepEqual(after.Patterns, policyA) || after.SHA256 == before.SHA256 {
		test.Fatalf("after the write = %+v, want the signed patterns under a new digest", after)
	}
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q", got)
	}
}

func TestProtectedPathPolicyWriteWithoutAnAssertionIsRefused(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	p.put("default", policyA, base, nil, http.StatusForbidden)
	p.put("default", policyA, base, map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}, http.StatusForbidden)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
	// Same for a delete of a stored policy.
	p.putSigned("default", policyA, base, http.StatusOK)
	stored := p.read("default").SHA256
	p.del("default", stored, nil, http.StatusForbidden)
	p.del("default", stored, map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}, http.StatusForbidden)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestProtectedPathPolicyAssertionIsBoundToTheChange(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	// The same challenge cannot carry other patterns or another name.
	issued, _ := p.challenge("default", policyA, base, http.StatusOK)
	p.put("default", policyB, base, p.sign(0, issued), http.StatusForbidden)
	issued, _ = p.challenge("default", policyA, base, http.StatusOK)
	p.put("other", policyA, p.read("other").SHA256, p.sign(0, issued), http.StatusForbidden)
	if p.stored("default") != "" || p.stored("other") != "" {
		test.Fatal("a mismatched assertion wrote a policy")
	}
	// A signed replace cannot be spent on a delete of a stored policy.
	p.putSigned("default", policyA, base, http.StatusOK)
	stored := p.read("default").SHA256
	issued, _ = p.challenge("default", policyB, stored, http.StatusOK)
	p.del("default", stored, p.sign(0, issued), http.StatusForbidden)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want the policy untouched by a delete signed as a replace", got)
	}
	// And a signed delete cannot be spent on a replace.
	issued, _ = p.challenge("default", nil, stored, http.StatusOK)
	p.put("default", policyB, stored, p.sign(0, issued), http.StatusForbidden)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want the policy untouched by a replace signed as a delete", got)
	}
}

func TestProtectedPathPolicyAssertionIsSingleUse(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	issued, _ := p.challenge("default", policyA, base, http.StatusOK)
	assertion := p.sign(0, issued)
	p.put("default", policyA, base, assertion, http.StatusOK)
	// Replayed against the version it wrote: the base no longer matches.
	p.put("default", policyA, base, assertion, http.StatusConflict)
}

// A write that leaves the version unchanged keeps the base current, so a replay
// is stopped by the spent challenge alone, not by a stale base.
func TestProtectedPathPolicyReplayWithACurrentBaseIsRefused(test *testing.T) {
	p := newPolicyEdit(test, 1)
	p.putSigned("default", policyA, p.read("default").SHA256, http.StatusOK)
	current := p.read("default").SHA256
	issued, _ := p.challenge("default", policyA, current, http.StatusOK) // same patterns: base stays current
	assertion := p.sign(0, issued)
	p.put("default", policyA, current, assertion, http.StatusOK)
	if p.read("default").SHA256 != current {
		test.Fatal("rewriting the same patterns moved the digest; the replay below would prove nothing")
	}
	p.put("default", policyA, current, assertion, http.StatusForbidden)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q", got)
	}
	// Proof the replay is stopped by consumption: a fresh signature for the same change still works.
	p.putSigned("default", policyA, current, http.StatusOK)
}

func TestProtectedPathPolicyStaleBaseIsA409WithTheCurrentVersion(test *testing.T) {
	p := newPolicyEdit(test, 1)
	stale := p.read("default").SHA256
	p.putSigned("default", policyA, stale, http.StatusOK)
	current := p.read("default")

	// The challenge refuses a stale base, so no assertion is spent on it.
	_, text := p.challenge("default", policyB, stale, http.StatusConflict)
	mustContain(test, text, current.SHA256)

	// A write that carries a stale base is refused the same way and writes nothing.
	body := p.put("default", policyB, stale, map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}, http.StatusConflict)
	mustContain(test, body, current.SHA256)
	mustContain(test, body, ".github/**") // the current policy rides in the 409 so a client can re-apply
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want the current policy", got)
	}
	// A stale delete is a 409 too.
	p.del("default", stale, map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}, http.StatusConflict)
}

func TestProtectedPathPolicyDeleteSucceedsOnceSignedAndFallsBackToInitial(test *testing.T) {
	p := newPolicyEdit(test, 1)
	p.putSigned("default", policyA, p.read("default").SHA256, http.StatusOK)
	stored := p.read("default")
	p.delSigned("default", stored.SHA256, http.StatusNoContent)
	if got := p.stored("default"); got != "" {
		test.Fatalf("delete left %q", got)
	}
	back := p.read("default")
	if back.Source != "initial" || !reflect.DeepEqual(back.Patterns, initialProtectedPaths) {
		test.Fatalf("after delete = %+v, want the initial policy", back)
	}
	// Nothing is stored now: a delete is a 404, before any assertion is spent.
	p.challenge("default", nil, back.SHA256, http.StatusNotFound)
	p.del("default", back.SHA256, nil, http.StatusNotFound)
}

func TestProtectedPathPolicyUnsignedDeleteLeavesThePolicy(test *testing.T) {
	p := newPolicyEdit(test, 1)
	p.putSigned("default", policyA, p.read("default").SHA256, http.StatusOK)
	p.del("default", p.read("default").SHA256, nil, http.StatusForbidden)
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestProtectedPathPolicyChallengeRefusesABadChange(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	for label, patterns := range map[string][]string{
		"no patterns": {}, "empty pattern": {""}, "absolute": {"/etc/**"}, "parent segment": {"../x"},
		"nul byte": {"a\x00b"}, "too many": make([]string, 65),
	} {
		_, text := p.challenge("default", patterns, base, http.StatusBadRequest)
		mustContain(test, text, "1 to 64 relative paths")
		_ = label
	}
	body := map[string]any{"patterns": policyA, "base_sha256": base, "updated_by_member_id": "x"}
	p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", p.owner, "interactive_jwt", body, http.StatusBadRequest)
	p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", p.owner, "interactive_jwt",
		map[string]any{"patterns": policyA, "delete": true, "base_sha256": base}, http.StatusBadRequest)
	p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", p.owner, "interactive_jwt",
		map[string]any{"patterns": policyA, "base_sha256": "short"}, http.StatusBadRequest)
	for _, name := range []string{"a b", "..", ".x"} {
		p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, name, "/challenge", p.owner, "interactive_jwt",
			map[string]any{"patterns": policyA, "base_sha256": base}, http.StatusBadRequest)
	}
	// A signed write is held to the same rules.
	issued, _ := p.challenge("default", policyA, base, http.StatusOK)
	p.put("default", make([]string, 65), base, p.sign(0, issued), http.StatusBadRequest)
	p.put("default", []string{"../x"}, base, p.sign(0, issued), http.StatusBadRequest)
	p.put("default", policyA, "short", p.sign(0, issued), http.StatusBadRequest)
	body = map[string]any{"patterns": policyA, "base_sha256": base, "delete": true}
	p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, "default", "", p.owner, "interactive_jwt", body, http.StatusBadRequest)
	p.call(p.handler.DeleteProtectedPathPolicy, http.MethodDelete, "default", "", p.owner, "interactive_jwt",
		map[string]any{"patterns": policyA, "base_sha256": base}, http.StatusBadRequest)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestProtectedPathPolicyWriteRefusesTokensAgentsAndPlainMembers(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	issued, _ := p.challenge("default", policyA, base, http.StatusOK)
	signed := p.sign(0, issued)
	body := map[string]any{"patterns": policyA, "base_sha256": base, "assertion": signed}
	for _, source := range []string{"task_token", "pat", "daemon_token"} {
		p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", p.owner, source, body, http.StatusForbidden)
		p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, "default", "", p.owner, source, body, http.StatusForbidden)
		p.call(p.handler.DeleteProtectedPathPolicy, http.MethodDelete, "default", "", p.owner, source, body, http.StatusForbidden)
	}
	member := enrollUser(test)
	dbfx.Member(test, p.workspace, member, "member")
	p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", member, "interactive_jwt", body, http.StatusForbidden)
	p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, "default", "", member, "interactive_jwt", body, http.StatusForbidden)
	p.call(p.handler.DeleteProtectedPathPolicy, http.MethodDelete, "default", "", member, "interactive_jwt", body, http.StatusForbidden)
	// The refused calls spent nothing: the owner's own signed write still goes through.
	p.put("default", policyA, base, signed, http.StatusOK)
}

func TestProtectedPathPolicyWriteIsRefusedWithoutPasskeysConfigured(test *testing.T) {
	p := newPolicyEdit(test, 1)
	p.handler.Passkeys = nil
	base := p.read("default").SHA256
	body := map[string]any{"patterns": policyA, "base_sha256": base}
	mustContain(test, p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", p.owner, "interactive_jwt", body, http.StatusForbidden), "passkeys_unavailable")
	mustContain(test, p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, "default", "", p.owner, "interactive_jwt", body, http.StatusForbidden), "passkeys_unavailable")
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

// Only the owner writes (CHE-13171 criterion 3): an admin is refused on the
// challenge, the replace and the delete, even with a passkey of their own.
func TestProtectedPathPolicyAdminIsRefused(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	p.putSigned("default", policyA, base, http.StatusOK)
	stored := p.read("default").SHA256
	admin := enrollUser(test)
	dbfx.Member(test, p.workspace, admin, "admin")
	owner := p.owner
	p.owner = admin
	p.addPasskey() // the admin's own device; index 1
	body := map[string]any{"patterns": policyB, "base_sha256": stored}
	p.call(p.handler.ChallengeProtectedPathPolicy, http.MethodPost, "default", "/challenge", admin, "interactive_jwt", body, http.StatusForbidden)
	body["assertion"] = map[string]any{"challenge_id": "00000000-0000-0000-0000-000000000000"}
	p.call(p.handler.SetProtectedPathPolicy, http.MethodPut, "default", "", admin, "interactive_jwt", body, http.StatusForbidden)
	p.call(p.handler.DeleteProtectedPathPolicy, http.MethodDelete, "default", "", admin, "interactive_jwt", map[string]any{"base_sha256": stored}, http.StatusForbidden)
	p.owner = owner
	if got := p.stored("default"); got != ".github/**,skills/**" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

// An assertion belongs to the person who asked for it: a second owner cannot spend it.
func TestProtectedPathPolicyAssertionOfAnotherPersonIsRefused(test *testing.T) {
	p := newPolicyEdit(test, 1)
	base := p.read("default").SHA256
	issued, _ := p.challenge("default", policyA, base, http.StatusOK)
	signed := p.sign(0, issued)
	second := enrollUser(test)
	dbfx.Member(test, p.workspace, second, "owner")
	p.owner = second
	p.put("default", policyA, base, signed, http.StatusForbidden)
	if got := p.stored("default"); got != "" {
		test.Fatalf("stored = %q, want it untouched", got)
	}
}

func TestProtectedPathPolicyAuditRowsRecordSignedWrites(test *testing.T) {
	p := newPolicyEdit(test, 1)
	p.putSigned("default", policyA, p.read("default").SHA256, http.StatusOK)
	rows := auditRowsFor(test, "workspace.protected_path_policy.update", p.workspace)
	if len(rows) != 1 || rows[0].ActorID != p.owner || rows[0].After["patterns"] != ".github/**,skills/**" {
		test.Fatalf("update audit rows = %+v, want one by the owner with the new patterns", rows)
	}
	p.putSigned("default", policyB, p.read("default").SHA256, http.StatusOK)
	rows = auditRowsFor(test, "workspace.protected_path_policy.update", p.workspace)
	if len(rows) != 2 || rows[1].Before["patterns"] != ".github/**,skills/**" || rows[1].After["patterns"] != "deploy/**" {
		test.Fatalf("second update audit rows = %+v, want before and after", rows)
	}
	p.delSigned("default", p.read("default").SHA256, http.StatusNoContent)
	rows = auditRowsFor(test, "workspace.protected_path_policy.delete", p.workspace)
	if len(rows) != 1 || rows[0].Before["patterns"] != "deploy/**" {
		test.Fatalf("delete audit rows = %+v, want one with the removed patterns", rows)
	}
}

func TestProtectedPathPolicyAuditFailureRollsTheWriteBack(test *testing.T) {
	for _, kind := range []string{"workspace.protected_path_policy.update", "workspace.protected_path_policy.delete"} {
		test.Run(kind, func(test *testing.T) {
			p := newPolicyEdit(test, 1)
			p.putSigned("default", policyA, p.read("default").SHA256, http.StatusOK)
			base := p.read("default").SHA256
			failAuditInsertForKind(test, kind, p.workspace)
			var text string
			if kind == "workspace.protected_path_policy.update" {
				text = p.putSigned("default", policyB, base, http.StatusInternalServerError)
			} else {
				text = p.delSigned("default", base, http.StatusInternalServerError)
			}
			mustContain(test, text, "audit log write failed")
			if got := p.stored("default"); got != ".github/**,skills/**" {
				test.Fatalf("stored = %q, want the write rolled back", got)
			}
		})
	}
}

// A write for one name never moves another, and each name keeps its own version.
func TestProtectedPathPolicyNamesAreIndependent(test *testing.T) {
	p := newPolicyEdit(test, 1)
	defaultBase, otherBase := p.read("default").SHA256, p.read("other").SHA256
	if defaultBase == otherBase {
		test.Fatal("two names share a digest")
	}
	p.putSigned("other", policyB, otherBase, http.StatusOK)
	if got := p.read("default").SHA256; got != defaultBase {
		test.Fatal("a write to another name moved this policy's digest")
	}
	var list struct {
		Policies []policyViewSHA `json:"policies"`
	}
	decodeJSON(test, p.call(p.handler.ListProtectedPathPolicies, http.MethodGet, "", "", p.owner, "interactive_jwt", nil, http.StatusOK), &list)
	if len(list.Policies) != 2 || list.Policies[0].SHA256 != defaultBase {
		test.Fatalf("list = %+v, want the default digest the single read gave", list.Policies)
	}
}

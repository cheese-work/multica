package middleware

import (
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
)

// CHE-12509 gate 1: the fork's decisions:* PAT scopes and upstream v0.15.0's
// full / mcp:* scopes share one personal_access_token.scopes column. REST
// admits a PAT when either rule allows it, and each scope family opens only
// its own surface.
func TestPATScopeUnion_RESTAndMCPSurfaces(t *testing.T) {
	t.Parallel()
	restAllowed := func(method, path string, scopes []string) bool {
		r := httptest.NewRequest(method, path, nil)
		return auth.PATAllowsREST(scopes) || scopedPATMayCall(r, scopes)
	}

	cases := []struct {
		name          string
		scopes        []string
		method, path  string
		wantREST      bool
		wantMCPRead   bool
		wantMCPWrite  bool
		wantDaemonPAT bool
	}{
		{"legacy empty = full", nil, "GET", "/api/issues", true, true, true, true},
		{"explicit full", []string{"full"}, "GET", "/api/issues", true, true, true, true},
		{"mcp:read refused on REST", []string{"mcp:read"}, "GET", "/api/issues", false, true, false, false},
		{"mcp:write refused on REST", []string{"mcp:read", "mcp:write"}, "POST", "/api/issues", false, true, true, false},
		{"mcp scope cannot use the decision feed", []string{"mcp:read", "mcp:write"}, "GET", "/api/decisions/feed", false, true, true, false},
		{"decisions:feed reads the feed", []string{"decisions:feed"}, "GET", "/api/decisions/feed", true, false, false, false},
		{"decisions:feed acks", []string{"decisions:feed"}, "POST", "/api/decisions/feed/abc/ack", true, false, false, false},
		{"decisions:feed cannot reach issues", []string{"decisions:feed"}, "GET", "/api/issues", false, false, false, false},
		{"decisions:read reads one state", []string{"decisions:read"}, "GET", "/api/decisions/abc/state", true, false, false, false},
		{"decisions:ci_request creates CI card", []string{"decisions:ci_request"}, "POST", "/api/decisions/ci", true, false, false, false},
		{"decisions:jev_answer settles one card", []string{"decisions:jev_answer"}, "POST", "/api/decisions/0b4f7c1e-1111-4222-8333-444455556666/jev-answer", true, false, false, false},
		{"decisions:jev_answer cannot answer without an id", []string{"decisions:jev_answer"}, "POST", "/api/decisions//jev-answer", false, false, false, false},
		{"decisions:jev_answer cannot nest the path", []string{"decisions:jev_answer"}, "POST", "/api/decisions/a/b/jev-answer", false, false, false, false},
		{"decisions:jev_answer is POST only", []string{"decisions:jev_answer"}, "GET", "/api/decisions/abc/jev-answer", false, false, false, false},
		{"decisions:jev_answer cannot withdraw", []string{"decisions:jev_answer"}, "POST", "/api/decisions/abc/withdraw", false, false, false, false},
		{"decisions:jev_answer cannot open a CI card", []string{"decisions:jev_answer"}, "POST", "/api/decisions/ci", false, false, false, false},
		{"decisions:jev_answer cannot read the feed", []string{"decisions:jev_answer"}, "GET", "/api/decisions/feed", false, false, false, false},
		{"decisions:jev_answer cannot reach issues", []string{"decisions:jev_answer"}, "GET", "/api/issues", false, false, false, false},
		{"decisions:feed cannot settle a card", []string{"decisions:feed"}, "POST", "/api/decisions/abc/jev-answer", false, false, false, false},
		{"decisions:ci_request cannot settle a card", []string{"decisions:ci_request"}, "POST", "/api/decisions/abc/jev-answer", false, false, false, false},
		{"decisions:ci_request cannot read feed", []string{"decisions:ci_request"}, "GET", "/api/decisions/feed", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := restAllowed(tc.method, tc.path, tc.scopes); got != tc.wantREST {
				t.Errorf("REST %s %s with %v = %v, want %v", tc.method, tc.path, tc.scopes, got, tc.wantREST)
			}
			if got := auth.PATAllowsMCPRead(tc.scopes); got != tc.wantMCPRead {
				t.Errorf("PATAllowsMCPRead(%v) = %v, want %v", tc.scopes, got, tc.wantMCPRead)
			}
			if got := auth.PATAllowsMCPWrite(tc.scopes); got != tc.wantMCPWrite {
				t.Errorf("PATAllowsMCPWrite(%v) = %v, want %v", tc.scopes, got, tc.wantMCPWrite)
			}
			// Daemon auth admits a PAT only when PATAllowsREST holds, so any
			// scoped PAT (decisions:* or mcp:*) is refused there.
			if got := auth.PATAllowsREST(tc.scopes); got != tc.wantDaemonPAT {
				t.Errorf("daemon admits %v = %v, want %v", tc.scopes, got, tc.wantDaemonPAT)
			}
			// decisions:* tokens are never cached, so a cache entry cannot widen one.
			if hasForkPATScope(tc.scopes) && patCacheable(tc.scopes) {
				t.Errorf("fork-scoped PAT %v must not be cacheable", tc.scopes)
			}
		})
	}
}

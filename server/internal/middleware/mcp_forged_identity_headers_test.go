package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-redis/redismock/v9"
	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/auth"
)

// CHE-13106 (parent CHE-13012): isolated regression proof that client-supplied
// identity headers never survive the MCP / OAuth-consent auth middleware.
//
// Synthetic identities only: random UUIDs, httptest, a redismock PAT cache.
// There is no database, no network and live deployment or account involved,
// so this is NOT a live deployment proof.

// forgedIdentityHeaders returns the three server-set-only identity headers
// populated with fresh random UUIDs, as an attacker replaying a leaked
// agent/task pair would send them.
func forgedIdentityHeaders() map[string]string {
	return map[string]string{
		"X-Actor-Source": "task_token",
		"X-Agent-ID":     uuid.NewString(),
		"X-Task-ID":      uuid.NewString(),
	}
}

func assertNoIdentityHeaders(t *testing.T, where string, h http.Header, wantActorSource string) {
	t.Helper()
	for _, k := range []string{"X-Agent-ID", "X-Task-ID"} {
		if v := h.Get(k); v != "" {
			t.Errorf("%s: forged %s survived: %q", where, k, v)
		}
	}
	if got := h.Get("X-Actor-Source"); got != wantActorSource {
		t.Errorf("%s: X-Actor-Source = %q, want %q", where, got, wantActorSource)
	}
}

// No valid credential: the request must be refused before any handler runs,
// and the forged headers must already be gone from the request, so nothing
// downstream (even code reading r.Header after the middleware) can see them.
func TestMCPAuth_ForgedIdentityHeadersWithoutCredentialAreStrippedAndRefused(t *testing.T) {
	cases := []struct {
		name   string
		bearer string // empty = no Authorization header
	}{
		{"no credential", ""},
		{"garbage bearer", "Bearer not-a-real-token"},
		{"forged mat_ task token", "Bearer mat_" + uuid.NewString()},
		{"moa_ token with no store", "Bearer moa_" + uuid.NewString()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := false
			h := MCPAuth(nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached = true
			}))
			req := httptest.NewRequest(http.MethodPost, "/w/acme/mcp", nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", tc.bearer)
			}
			for k, v := range forgedIdentityHeaders() {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if reached {
				t.Fatal("handler reached without a valid credential")
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			// The middleware mutates the request in place; a stripped
			// request carries no identity even though it was refused.
			assertNoIdentityHeaders(t, tc.name, req.Header, "")
		})
	}
}

// Valid credential plus forged headers: the handler is reached, the forged
// agent/task identity is gone, and X-Actor-Source is the server-stamped
// "mcp", never the forged value.
func TestMCPAuth_ForgedIdentityHeadersWithValidPATAreReplacedByServerStamp(t *testing.T) {
	rawToken := "mul_" + uuid.NewString()
	hash := auth.HashToken(rawToken)
	rdb, mock := redismock.NewClientMock()
	cache := auth.NewPATCache(rdb)
	userID := uuid.NewString()
	mock.ExpectGet("mul:auth:pat:v4:" + hash).SetVal(`{"u":"` + userID + `","p":"mul_synthetic","s":["mcp:read"],"w":"` + uuid.NewString() + `"}`)

	var seen http.Header
	h := MCPAuth(nil, cache)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/w/acme/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+rawToken)
	for k, v := range forgedIdentityHeaders() {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	assertNoIdentityHeaders(t, "valid PAT", seen, "mcp")
	if got := seen.Get("X-User-ID"); got != userID {
		t.Errorf("X-User-ID = %q, want credential owner %q", got, userID)
	}
}

// The OAuth consent route sits behind the REST Auth middleware. Forged
// identity headers with no valid credential are refused and stripped there too.
func TestAuth_ForgedIdentityHeadersWithoutCredentialAreStrippedAndRefused(t *testing.T) {
	for _, bearer := range []string{"", "Bearer mat_" + uuid.NewString()} {
		reached := false
		h := Auth(nil, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reached = true
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/oauth/mcp/authorize", nil)
		if bearer != "" {
			req.Header.Set("Authorization", bearer)
		}
		for k, v := range forgedIdentityHeaders() {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if reached {
			t.Fatalf("bearer %q: handler reached without a valid credential", bearer)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q: status = %d, want 401", bearer, rec.Code)
		}
		assertNoIdentityHeaders(t, "auth bearer="+bearer, req.Header, "")
	}
}

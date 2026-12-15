package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
)

// mcpSurface lists every route the MULTICA_MCP_ENABLED kill switch must remove.
var mcpSurface = []struct {
	method, path string
}{
	{http.MethodPost, "/mcp"},
	{http.MethodPost, "/w/acme/mcp"},
	{http.MethodPost, "/api/mcp"},
	{http.MethodPost, "/api/w/acme/mcp"},
	{http.MethodGet, "/.well-known/oauth-protected-resource"},
	{http.MethodGet, "/.well-known/oauth-protected-resource/w/acme/mcp"},
	{http.MethodGet, "/.well-known/oauth-authorization-server"},
	{http.MethodGet, "/.well-known/openid-configuration"},
	{http.MethodGet, "/oauth/authorize"},
	{http.MethodPost, "/oauth/register"},
	{http.MethodPost, "/oauth/token"},
	{http.MethodPost, "/oauth/revoke"},
	{http.MethodGet, "/api/oauth/mcp/client"},
	{http.MethodPost, "/api/oauth/mcp/authorize"},
	{http.MethodGet, "/api/oauth/mcp/grants"},
	{http.MethodDelete, "/api/oauth/mcp/grants/" + "00000000-0000-0000-0000-000000000000"},
}

func TestMCPEnabledEnvDefaultsOff(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		set         bool
		want        bool
	}{
		{"unset", "", false, false},
		{"empty", "", true, false},
		{"false", "false", true, false},
		{"garbage falls back to off", "yes-please", true, false},
		{"true", "true", true, true},
		{"1", "1", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("MULTICA_MCP_ENABLED", tc.value)
			} else {
				t.Setenv("MULTICA_MCP_ENABLED", "")
			}
			if got := mcpPublicEnabled(); got != tc.want {
				t.Fatalf("mcpPublicEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMCPKillSwitchOffUnmountsEverySurface(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	for _, value := range []string{"", "false"} {
		t.Run("MULTICA_MCP_ENABLED="+value, func(t *testing.T) {
			t.Setenv("MULTICA_MCP_ENABLED", value)
			t.Setenv("MULTICA_PUBLIC_URL", "https://api.example.test")
			router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})
			for _, rt := range mcpSurface {
				req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
					t.Errorf("%s %s with kill switch off = %d, want 404/405", rt.method, rt.path, rec.Code)
				}
			}
		})
	}
}

func TestMCPKillSwitchOnMountsSurface(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	t.Setenv("MULTICA_MCP_ENABLED", "true")
	t.Setenv("MULTICA_PUBLIC_URL", "https://api.example.test")
	// /oauth/authorize 404s by design when the web app and API share an
	// origin; give the web app its own origin so the redirect is mounted.
	t.Setenv("MULTICA_APP_URL", "https://app.example.test")
	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})
	for _, rt := range mcpSurface {
		req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
			t.Errorf("%s %s with kill switch on = %d, want it mounted", rt.method, rt.path, rec.Code)
		}
		if rt.path == "/oauth/authorize" {
			if rec.Code != http.StatusFound {
				t.Errorf("GET /oauth/authorize = %d, want 302", rec.Code)
			}
			if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "https://app.example.test/oauth/authorize") {
				t.Errorf("GET /oauth/authorize Location = %q, want redirect to app origin", loc)
			}
		}
	}
}

// OAuth consent approval needs an interactive browser session: a full PAT, a
// cli_jwt, and a forged X-Actor-Source on a cli_jwt must all be refused before
// the handler runs, so no grant can be minted.
func TestMCPOAuthConsentRequiresInteractiveSession(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	t.Setenv("MULTICA_MCP_ENABLED", "true")
	t.Setenv("MULTICA_PUBLIC_URL", "https://api.example.test")
	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})

	sign := func(amr string) string {
		claims := jwt.MapClaims{
			"sub":   testUserID,
			"email": "owner@example.test",
			"exp":   time.Now().Add(time.Hour).Unix(),
		}
		if amr != "" {
			claims["amr"] = amr
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(auth.JWTSecret())
		if err != nil {
			t.Fatalf("sign jwt: %v", err)
		}
		return tok
	}
	fullPAT := mintScopedPATDirect(t, testUserID, []string{auth.PATScopeFull}, uuid.NewString())

	post := func(token string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/oauth/mcp/authorize", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name    string
		token   string
		headers map[string]string
	}{
		{"full PAT", fullPAT, nil},
		{"cli_jwt", sign(""), nil},
		{"cli_jwt with forged interactive header", sign(""), map[string]string{"X-Actor-Source": "interactive_jwt"}},
		{"PAT with forged interactive header", fullPAT, map[string]string{"X-Actor-Source": "interactive_jwt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(tc.token, tc.headers)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("consent approve = %d, want 403 (%s)", rec.Code, rec.Body.String())
			}
		})
	}

	// An interactive session passes the guard; the empty body is then rejected
	// by the handler itself (400), proving the guard is not what blocked it.
	if rec := post(sign("interactive"), nil); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
		t.Fatalf("interactive session blocked by guard: %d (%s)", rec.Code, rec.Body.String())
	}
}

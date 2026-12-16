package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func scopedPATFixture(t *testing.T, scopes []string) (*db.Queries, string) {
	t.Helper()
	pool := openPool(t)
	t.Cleanup(pool.Close)
	ctx := context.Background()
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('Scoped PAT', $1) RETURNING id`, "scoped-"+uuid.NewString()+"@test.invalid").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM personal_access_token WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM "user" WHERE id = $1`, userID)
	})
	raw, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	queries := db.New(pool)
	userUUID := parseTestUUID(t, userID)
	if _, err := queries.CreatePersonalAccessToken(ctx, db.CreatePersonalAccessTokenParams{UserID: userUUID, Name: "scoped", TokenHash: auth.HashToken(raw), TokenPrefix: raw[:12], Scopes: scopes}); err != nil {
		t.Fatal(err)
	}
	return queries, raw
}

// A decisions:feed PAT reaches the answer feed and its ack and nothing else, so
// a leaked sweep token cannot disclaim answers or mint unrestricted PATs.
func TestScopedPATReachesOnlyItsRoutes(t *testing.T) {
	queries, raw := scopedPATFixture(t, []string{"decisions:feed"})
	reached := func(method, path string, mw func(http.Handler) http.Handler) int {
		handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	authMW := Auth(queries, auth.NewPATCache(nil), nil)
	answer := uuid.NewString()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/decisions/feed", http.StatusOK},
		{http.MethodPost, "/api/decisions/feed/" + answer + "/ack", http.StatusOK},
		{http.MethodPost, "/api/tokens", http.StatusForbidden},
		{http.MethodGet, "/api/tokens", http.StatusForbidden},
		{http.MethodGet, "/api/me", http.StatusForbidden},
		{http.MethodPost, "/api/decisions/" + answer + "/disclaim", http.StatusForbidden},
		{http.MethodPost, "/api/decisions/feed", http.StatusForbidden},
		{http.MethodGet, "/api/decisions/feed/" + answer + "/ack", http.StatusForbidden},
		{http.MethodPost, "/api/decisions/feed/" + answer + "/ack/x", http.StatusForbidden},
	} {
		if got := reached(tc.method, tc.path, authMW); got != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, got, tc.want)
		}
	}
	if got := reached(http.MethodGet, "/api/daemon/heartbeat", DaemonAuth(queries, auth.NewPATCache(nil), nil)); got != http.StatusForbidden {
		t.Errorf("daemon route = %d, want 403", got)
	}
}

// A decisions:ci_request PAT reaches POST /api/decisions/ci and nothing else; a
// decisions:feed PAT does not reach it.
func TestCIRequestScopedPATReachesOnlyItsRoute(t *testing.T) {
	reached := func(scopes []string, method, path string) int {
		queries, raw := scopedPATFixture(t, scopes)
		handler := Auth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	ci, feed := []string{"decisions:ci_request"}, []string{"decisions:feed"}
	for _, tc := range []struct {
		scopes       []string
		method, path string
		want         int
	}{
		{ci, http.MethodPost, "/api/decisions/ci", http.StatusOK},
		{ci, http.MethodGet, "/api/decisions/ci", http.StatusForbidden},
		{ci, http.MethodPost, "/api/decisions/ci/x", http.StatusForbidden},
		{ci, http.MethodPost, "/api/decisions", http.StatusForbidden},
		{ci, http.MethodPost, "/api/decisions/ask", http.StatusForbidden},
		{ci, http.MethodGet, "/api/decisions/feed", http.StatusForbidden},
		{ci, http.MethodGet, "/api/me", http.StatusForbidden},
		{feed, http.MethodPost, "/api/decisions/ci", http.StatusForbidden},
	} {
		if got := reached(tc.scopes, tc.method, tc.path); got != tc.want {
			t.Errorf("%v %s %s = %d, want %d", tc.scopes, tc.method, tc.path, got, tc.want)
		}
	}
}

// A decisions:read PAT reaches GET /api/decisions/{id}/state and nothing else;
// the other scopes do not reach it.
func TestReadScopedPATReachesOnlyTheStateRoute(t *testing.T) {
	reached := func(scopes []string, method, path string) int {
		queries, raw := scopedPATFixture(t, scopes)
		handler := Auth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	read, feed, ci := []string{"decisions:read"}, []string{"decisions:feed"}, []string{"decisions:ci_request"}
	const id = "/api/decisions/0b4f7c1e-1111-4222-8333-444455556666"
	for _, tc := range []struct {
		scopes       []string
		method, path string
		want         int
	}{
		{read, http.MethodGet, id + "/state", http.StatusOK},
		{read, http.MethodPost, id + "/state", http.StatusForbidden},
		{read, http.MethodGet, id, http.StatusForbidden},
		{read, http.MethodGet, id + "/artifacts", http.StatusForbidden},
		{read, http.MethodGet, "/api/decisions/feed", http.StatusForbidden},
		{read, http.MethodGet, "/api/decisions//state", http.StatusForbidden},
		{read, http.MethodGet, id + "/x/state", http.StatusForbidden},
		{read, http.MethodPost, id + "/withdraw", http.StatusForbidden},
		{read, http.MethodGet, "/api/me", http.StatusForbidden},
		{feed, http.MethodGet, id + "/state", http.StatusForbidden},
		{ci, http.MethodGet, id + "/state", http.StatusForbidden},
	} {
		if got := reached(tc.scopes, tc.method, tc.path); got != tc.want {
			t.Errorf("%v %s %s = %d, want %d", tc.scopes, tc.method, tc.path, got, tc.want)
		}
	}
}

// An issues:read PAT reaches the five GET routes doop reads (R1 to R5) and
// nothing else. Static siblings of /api/issues/{id} (search, child-progress,
// review-findings, unread) must stay closed even though chi would route them
// before {id}; so must every write, token, decision and identity route.
func TestIssuesReadScopedPATReachesOnlyR1ToR5(t *testing.T) {
	reached := func(scopes []string, method, path string) int {
		queries, raw := scopedPATFixture(t, scopes)
		handler := Auth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	read := []string{"issues:read"}
	const uid = "0b4f7c1e-1111-4222-8333-444455556666"
	const ident = "CHE-9726"
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		// R1 to R5, with UUID and identifier ids and the readers' query strings.
		{http.MethodGet, "/api/issues", http.StatusOK},
		{http.MethodGet, "/api/issues?limit=100&offset=0&workspace_id=" + uid + "&properties=" + uid, http.StatusOK},
		{http.MethodGet, "/api/issues/" + uid, http.StatusOK},
		{http.MethodGet, "/api/issues/" + ident, http.StatusOK},
		{http.MethodGet, "/api/issues/" + ident + "?workspace_id=" + uid, http.StatusOK},
		{http.MethodGet, "/api/issues/" + uid + "/comments", http.StatusOK},
		{http.MethodGet, "/api/issues/" + ident + "/comments?roots_only=true&thread=" + uid + "&tail=30", http.StatusOK},
		{http.MethodGet, "/api/issues/" + uid + "/task-runs", http.StatusOK},
		{http.MethodGet, "/api/issues/" + ident + "/task-runs", http.StatusOK},
		{http.MethodGet, "/api/properties", http.StatusOK},
		{http.MethodGet, "/api/properties?workspace_id=" + uid, http.StatusOK},
		{http.MethodGet, "/api/issues/mul-1", http.StatusOK},
		// Static siblings chi routes before {id}: not an id.
		{http.MethodGet, "/api/issues/search?q=x", http.StatusForbidden},
		{http.MethodGet, "/api/issues/child-progress", http.StatusForbidden},
		{http.MethodGet, "/api/issues/review-findings", http.StatusForbidden},
		{http.MethodGet, "/api/issues/unread", http.StatusForbidden},
		{http.MethodGet, "/api/issues/subscribed", http.StatusForbidden},
		{http.MethodGet, "/api/issues/children", http.StatusForbidden},
		{http.MethodGet, "/api/issues/search/comments", http.StatusForbidden},
		// Malformed ids.
		{http.MethodGet, "/api/issues/CHE", http.StatusForbidden},
		{http.MethodGet, "/api/issues/CHE-", http.StatusForbidden},
		{http.MethodGet, "/api/issues/-12", http.StatusForbidden},
		{http.MethodGet, "/api/issues/9726", http.StatusForbidden},
		{http.MethodGet, "/api/issues/CHE-12x", http.StatusForbidden},
		{http.MethodGet, "/api/issues/" + uid + "0", http.StatusForbidden},
		{http.MethodGet, "/api/issues//comments", http.StatusForbidden},
		{http.MethodGet, "/api/issues/" + ident + "/comments/x", http.StatusForbidden},
		// Other reads of the same issue.
		{http.MethodGet, "/api/issues/" + uid + "/timeline", http.StatusForbidden},
		{http.MethodGet, "/api/issues/" + ident + "/metadata", http.StatusForbidden},
		{http.MethodGet, "/api/issues/" + ident + "/active-task", http.StatusForbidden},
		{http.MethodGet, "/api/issues/" + ident + "/relations", http.StatusForbidden},
		{http.MethodGet, "/api/properties/" + uid, http.StatusForbidden},
		// Writes and other methods on the open paths.
		{http.MethodHead, "/api/issues/" + ident, http.StatusForbidden},
		{http.MethodHead, "/api/issues", http.StatusForbidden},
		{http.MethodOptions, "/api/issues/" + ident, http.StatusForbidden},
		{http.MethodPost, "/api/issues/" + uid + "/comments", http.StatusForbidden},
		{http.MethodPut, "/api/issues/" + uid, http.StatusForbidden},
		{http.MethodPatch, "/api/issues/" + uid, http.StatusForbidden},
		{http.MethodDelete, "/api/issues/" + uid, http.StatusForbidden},
		{http.MethodPost, "/api/issues", http.StatusForbidden},
		{http.MethodPost, "/api/issues/query", http.StatusForbidden},
		{http.MethodPost, "/api/properties", http.StatusForbidden},
		{http.MethodPost, "/api/issues/" + uid + "/task-runs", http.StatusForbidden},
		// Tokens, identity, decisions.
		{http.MethodGet, "/api/tokens", http.StatusForbidden},
		{http.MethodPost, "/api/tokens", http.StatusForbidden},
		{http.MethodPost, "/api/tokens/current/renew", http.StatusForbidden},
		{http.MethodGet, "/api/decisions/feed", http.StatusForbidden},
		{http.MethodGet, "/api/decisions/" + uid + "/state", http.StatusForbidden},
		{http.MethodPost, "/api/decisions/ci", http.StatusForbidden},
		{http.MethodGet, "/api/me", http.StatusForbidden},
	} {
		if got := reached(read, tc.method, tc.path); got != tc.want {
			t.Errorf("issues:read %s %s = %d, want %d", tc.method, tc.path, got, tc.want)
		}
	}

	// A daemon route refuses every scoped PAT.
	queries, raw := scopedPATFixture(t, read)
	req := httptest.NewRequest(http.MethodGet, "/api/daemon/heartbeat", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	w := httptest.NewRecorder()
	DaemonAuth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })).ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("issues:read on a daemon route = %d, want 403", w.Code)
	}
}

// Scopes isolate: a decisions:* token opens none of R1 to R5, and issues:read
// opens no decision route.
func TestIssuesReadAndDecisionScopesDoNotOverlap(t *testing.T) {
	reached := func(scopes []string, method, path string) int {
		queries, raw := scopedPATFixture(t, scopes)
		handler := Auth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	const uid = "0b4f7c1e-1111-4222-8333-444455556666"
	r1r5 := []string{"/api/issues", "/api/issues/" + uid, "/api/issues/CHE-1/comments", "/api/issues/" + uid + "/task-runs", "/api/properties"}
	for _, scope := range []string{"decisions:read", "decisions:feed", "decisions:ci_request"} {
		for _, path := range r1r5 {
			if got := reached([]string{scope}, http.MethodGet, path); got != http.StatusForbidden {
				t.Errorf("%s GET %s = %d, want 403", scope, path, got)
			}
		}
	}
	read := []string{"issues:read"}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/decisions/" + uid + "/state"},
		{http.MethodGet, "/api/decisions/feed"},
		{http.MethodPost, "/api/decisions/feed/" + uid + "/ack"},
		{http.MethodPost, "/api/decisions/ci"},
	} {
		if got := reached(read, tc.method, tc.path); got != http.StatusForbidden {
			t.Errorf("issues:read %s %s = %d, want 403", tc.method, tc.path, got)
		}
	}
	// A token holding both scopes opens the union and nothing more.
	both := []string{"issues:read", "decisions:read"}
	if got := reached(both, http.MethodGet, "/api/issues/"+uid); got != http.StatusOK {
		t.Errorf("both scopes: issue = %d, want 200", got)
	}
	if got := reached(both, http.MethodGet, "/api/decisions/"+uid+"/state"); got != http.StatusOK {
		t.Errorf("both scopes: decision state = %d, want 200", got)
	}
	if got := reached(both, http.MethodPut, "/api/issues/"+uid); got != http.StatusForbidden {
		t.Errorf("both scopes: PUT issue = %d, want 403", got)
	}
}

func TestUnscopedPATStillReachesEveryRoute(t *testing.T) {
	queries, raw := scopedPATFixture(t, nil)
	handler := Auth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("unscoped PAT = %d, want 200", w.Code)
	}
}

func parseTestUUID(t *testing.T, s string) (id pgtype.UUID) {
	t.Helper()
	if err := id.Scan(s); err != nil {
		t.Fatal(err)
	}
	return id
}

// A decisions:jev_answer PAT reaches POST /api/decisions/{id}/jev-answer and
// nothing else; the other decision scopes do not reach it.
func TestJevAnswerScopedPATReachesOnlyItsRoute(t *testing.T) {
	reached := func(scopes []string, method, path string) int {
		queries, raw := scopedPATFixture(t, scopes)
		handler := Auth(queries, auth.NewPATCache(nil), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	jev, feed, ci, read := []string{"decisions:jev_answer"}, []string{"decisions:feed"}, []string{"decisions:ci_request"}, []string{"decisions:read"}
	const id = "/api/decisions/0b4f7c1e-1111-4222-8333-444455556666"
	for _, tc := range []struct {
		scopes       []string
		method, path string
		want         int
	}{
		{jev, http.MethodPost, id + "/jev-answer", http.StatusOK},
		{jev, http.MethodGet, id + "/jev-answer", http.StatusForbidden},
		{jev, http.MethodPost, id + "/withdraw", http.StatusForbidden},
		{jev, http.MethodPost, id + "/supersede", http.StatusForbidden},
		{jev, http.MethodPost, "/api/decisions/ask", http.StatusForbidden},
		{jev, http.MethodPost, "/api/decisions/ci", http.StatusForbidden},
		{jev, http.MethodPost, "/api/decision-answers/" + id[len("/api/decisions/"):] + "/disclaim", http.StatusForbidden},
		{jev, http.MethodGet, "/api/decisions/feed", http.StatusForbidden},
		{jev, http.MethodGet, id + "/state", http.StatusForbidden},
		{jev, http.MethodGet, "/api/me", http.StatusForbidden},
		{jev, http.MethodPost, "/api/tokens", http.StatusForbidden},
		{feed, http.MethodPost, id + "/jev-answer", http.StatusForbidden},
		{ci, http.MethodPost, id + "/jev-answer", http.StatusForbidden},
		{read, http.MethodPost, id + "/jev-answer", http.StatusForbidden},
	} {
		if got := reached(tc.scopes, tc.method, tc.path); got != tc.want {
			t.Errorf("%v %s %s = %d, want %d", tc.scopes, tc.method, tc.path, got, tc.want)
		}
	}
}

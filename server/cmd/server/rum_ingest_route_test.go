package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/rum"
)

const rumValidBatch = `{"events":[{"event":"page_ready","route":"issue","client_env":"web","duration_ms":12}]}`

// CHE-11322: the ingest route through the real router, auth, CSRF and
// membership middleware against the integration database.
func TestRUMIngestRouteRealMiddleware(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sink, err := rum.NewSink(dir, "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close(ctx)
	hub := realtime.NewHub()
	go hub.Run()
	router, _ := NewRouterWithOptions(testPool, hub, events.New(), analytics.NoopClient{}, nil, RouterOptions{RUMSink: sink})
	srv := httptest.NewServer(router)
	defer srv.Close()

	// A second workspace the test user does not belong to.
	var otherWS string
	if err := testPool.QueryRow(ctx, `INSERT INTO workspace (name, slug) VALUES ('rum other', $1) RETURNING id`, "rum-other-"+uuid.NewString()[:8]).Scan(&otherWS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM workspace WHERE id = $1`, otherWS) })

	do := func(ws, body string, mutate func(*http.Request)) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/telemetry/rum?workspace_id="+ws, strings.NewReader(body))
		if mutate != nil {
			mutate(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) }
	cookieWith := func(csrf bool) func(*http.Request) {
		return func(r *http.Request) {
			rec := httptest.NewRecorder()
			if err := auth.SetAuthCookies(rec, testToken); err != nil {
				t.Fatal(err)
			}
			for _, c := range rec.Result().Cookies() {
				r.AddCookie(c)
				if csrf && c.Name == auth.CSRFCookieName {
					r.Header.Set(auth.CSRFHeaderName, c.Value)
				}
			}
		}
	}

	if got := do(testWorkspaceID, rumValidBatch, nil); got != http.StatusUnauthorized {
		t.Errorf("unauthenticated = %d, want 401", got)
	}
	if got := do(testWorkspaceID, rumValidBatch, bearer); got != http.StatusAccepted {
		t.Errorf("Bearer member = %d, want 202", got)
	}
	if got := do(testWorkspaceID, rumValidBatch, cookieWith(true)); got != http.StatusAccepted {
		t.Errorf("cookie + CSRF = %d, want 202", got)
	}
	if got := do(testWorkspaceID, rumValidBatch, cookieWith(false)); got != http.StatusForbidden {
		t.Errorf("cookie without CSRF = %d, want 403", got)
	}
	if got := do(otherWS, rumValidBatch, bearer); got != http.StatusForbidden && got != http.StatusNotFound {
		t.Errorf("second workspace non-member = %d, want 403/404", got)
	}
	if got := do(testWorkspaceID, strings.Repeat("x", rum.MaxBatchBytes+1), bearer); got != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized = %d, want 413", got)
	}
	for _, bad := range []string{`{"events":[{"event":"page_ready","route":"issue","client_env":"web","url":"/x"}]}`, `{"events":[{"event":"nope","route":"issue","client_env":"web"}]}`, `{"events":[{"event":"page_ready","route":"issue","client_env":"web","duration_ms":-1}]}`, `{"events":[]}`} {
		if got := do(testWorkspaceID, bad, bearer); got != http.StatusBadRequest {
			t.Errorf("invalid %s = %d, want 400", bad, got)
		}
	}
	// 60/min per user; five valid requests were already spent above (2 accepted + 1 oversized + 4 invalid
	// count against the bucket), so a burst must hit 429 before 60 more.
	got429 := false
	for i := 0; i < 70 && !got429; i++ {
		got429 = do(testWorkspaceID, rumValidBatch, bearer) == http.StatusTooManyRequests
	}
	if !got429 {
		t.Error("no 429 after exceeding 60 requests/minute")
	}
}

func TestRUMRouteAbsentWhenSinkDisabled(t *testing.T) {
	hub := realtime.NewHub()
	go hub.Run()
	router, _ := NewRouterWithOptions(testPool, hub, events.New(), analytics.NoopClient{}, nil, RouterOptions{})
	srv := httptest.NewServer(router)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/telemetry/rum?workspace_id="+testWorkspaceID, strings.NewReader(rumValidBatch))
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		t.Fatalf("disabled route accepted a batch: %d", resp.StatusCode)
	}
	cfg, err := http.Get(srv.URL + "/api/config")
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Body.Close()
	body, _ := io.ReadAll(cfg.Body)
	if !strings.Contains(string(body), `"rum_enabled":false`) {
		t.Fatalf("config = %s, want rum_enabled false", body)
	}
}

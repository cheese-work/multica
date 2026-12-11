package ghsnapshot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// quotaServer serves the token mint plus a PR endpoint with an ETag. Every
// non-token request is counted in hits; requests carrying a matching
// If-None-Match get 304.
func quotaServer(t *testing.T, hits *int32, remaining string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_x","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
			return
		}
		atomic.AddInt32(hits, 1)
		w.Header().Set("X-RateLimit-Remaining", remaining)
		w.Header().Set("X-RateLimit-Limit", "5600")
		w.Header().Set("X-RateLimit-Reset", itoa(time.Now().Add(30*time.Minute).Unix()))
		if r.Method == http.MethodGet && r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"n":1}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func callerStat(c *Client, class string) CallerStat {
	for _, s := range c.QuotaStatus().Callers {
		if s.Class == class {
			return s
		}
	}
	return CallerStat{}
}

func TestRestGetRevalidatesWithETag(t *testing.T) {
	var hits int32
	srv := quotaServer(t, &hits, "5000")
	c := newTestClient(t, srv.URL)
	ctx := context.Background()
	path := "/repos/o/r/pulls/7"

	first, err := c.restGet(ctx, 1, path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.restGet(ctx, 1, path)
	if err != nil {
		t.Fatalf("revalidation: %v", err)
	}
	if string(first) != `{"n":1}` || string(second) != string(first) {
		t.Fatalf("bodies = %q / %q, want the cached body on 304", first, second)
	}
	st := callerStat(c, "pulls")
	if st.Network != 1 || st.NotModified != 1 {
		t.Fatalf("pulls stats = %+v, want 1 network (200) and 1 not_modified", st)
	}
}

func TestRestGetSingleflightCollapsesConcurrentReads(t *testing.T) {
	var hits int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"t","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
			return
		}
		atomic.AddInt32(&hits, 1)
		<-release
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if _, err := c.installationToken(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.restGet(context.Background(), 1, "/repos/o/r/pulls/9"); err != nil {
				t.Error(err)
			}
		}()
	}
	// Let every goroutine join the in-flight call before the server answers.
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("server saw %d requests for 8 concurrent identical reads, want 1", got)
	}
	if st := callerStat(c, "pulls"); st.Deduped != 7 {
		t.Fatalf("deduped = %d, want 7", st.Deduped)
	}
}

func TestBelowFloorShedsColdReadsAndServesCachedWithoutRequest(t *testing.T) {
	var hits int32
	srv := quotaServer(t, &hits, "5000")
	c := newTestClient(t, srv.URL)
	ctx := context.Background()

	// Warm one cached path while quota is healthy.
	warm, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1")
	if err != nil {
		t.Fatal(err)
	}
	// Quota collapses: 100 of 5600 left, window open for 30 more minutes.
	c.recordRate(1, 100, 5600, time.Now().Add(30*time.Minute))
	before := atomic.LoadInt32(&hits)

	// A cold read is shed without touching GitHub.
	_, err = c.restGet(ctx, 1, "/repos/o/r/pulls/2")
	var rl *RateLimitError
	if !errors.As(err, &rl) || !rl.Shed || rl.Primary {
		t.Fatalf("cold read below floor: err = %v, want a shed RateLimitError (not primary)", err)
	}
	// A cached path is served from the cache with no request: a changed
	// resource would otherwise return a full 200 and spend quota.
	got, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1")
	if err != nil {
		t.Fatalf("cached read below floor: %v", err)
	}
	if string(got) != string(warm) {
		t.Fatalf("cached read body = %s, want %s", got, warm)
	}
	if atomic.LoadInt32(&hits) != before {
		t.Fatal("shed reads still reached the server")
	}
	// An essential read (priority refresh) is allowed and goes to GitHub.
	if _, err := c.restGet(WithEssential(ctx), 1, "/repos/o/r/pulls/3"); err != nil {
		t.Fatalf("essential read below floor: %v", err)
	}
	// Writes are never shed.
	if _, err := c.restDo(ctx, 1, http.MethodPost, "/repos/o/r/issues/1/comments", []byte(`{}`), http.StatusOK); err != nil {
		t.Fatalf("write below floor: %v", err)
	}
	if st := callerStat(c, "pulls"); st.Shed != 2 {
		t.Fatalf("shed = %d, want 2", st.Shed)
	}
}

func TestBelowFloorShedsCachedReadsOlderThanFreshnessBound(t *testing.T) {
	var hits int32
	srv := quotaServer(t, &hits, "5000")
	c := newTestClient(t, srv.URL)
	ctx := context.Background()
	if _, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1"); err != nil {
		t.Fatal(err)
	}
	c.recordRate(1, 100, 5600, time.Now().Add(30*time.Minute))
	before := atomic.LoadInt32(&hits)

	// Fresh: served from the cache.
	if _, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1"); err != nil {
		t.Fatalf("fresh cached read below floor: %v", err)
	}
	// Age the entry past the bound: now it is shed.
	c.quota.revalidated(strconv.FormatInt(1, 10)+"|/repos/o/r/pulls/1", time.Now().Add(-maxStaleBelowFloor-time.Second))
	_, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1")
	var rl *RateLimitError
	if !errors.As(err, &rl) || !rl.Shed {
		t.Fatalf("expired cached read below floor: err = %v, want a shed RateLimitError", err)
	}
	if atomic.LoadInt32(&hits) != before {
		t.Fatal("shed reads reached the server")
	}
	// A 304 refreshes the validation time: after quota recovers, the
	// revalidation succeeds and a later low-quota read is fresh again.
	c.recordRate(1, 5000, 5600, time.Now().Add(30*time.Minute))
	if _, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1"); err != nil {
		t.Fatalf("revalidation with healthy quota: %v", err)
	}
	c.recordRate(1, 100, 5600, time.Now().Add(30*time.Minute))
	if _, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1"); err != nil {
		t.Fatalf("read after revalidation: %v", err)
	}
}

func TestBelowFloorReadsRaceWithPriorityRevalidation(t *testing.T) {
	var hits int32
	srv := quotaServer(t, &hits, "5000")
	c := newTestClient(t, srv.URL)
	ctx := context.Background()
	if _, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1"); err != nil {
		t.Fatal(err)
	}
	c.recordRate(1, 100, 5600, time.Now().Add(30*time.Minute))

	// Priority refreshes revalidate (304 moves the validation time) while
	// background reads below the floor check the same entry. Run with -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, err := c.restGet(WithEssential(ctx), 1, "/repos/o/r/pulls/1"); err != nil {
					t.Errorf("priority read: %v", err)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, err := c.restGet(ctx, 1, "/repos/o/r/pulls/1"); err != nil {
					t.Errorf("below-floor read: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestRateLimitProbeIsNeverShedOrCached(t *testing.T) {
	var hits int32
	srv := quotaServer(t, &hits, "5000")
	c := newTestClient(t, srv.URL)
	c.recordRate(1, 0, 5600, time.Now().Add(time.Hour))
	for i := 0; i < 2; i++ {
		if _, err := c.restGet(context.Background(), 1, "/rate_limit"); err != nil {
			t.Fatalf("probe %d: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("probe hits = %d, want 2 (never cached)", got)
	}
}

func TestQuotaStatusReportsInstallationAndFloor(t *testing.T) {
	c := newTestClient(t, "http://unused")
	reset := time.Now().Add(20 * time.Minute)
	c.recordRate(7, 300, 5600, reset)
	st := c.QuotaStatus()
	if len(st.Installations) != 1 {
		t.Fatalf("installations = %+v", st.Installations)
	}
	got := st.Installations[0]
	if got.InstallationID != 7 || got.Remaining != 300 || got.Limit != 5600 || got.Floor != 560 || !got.Throttled {
		t.Fatalf("status = %+v, want remaining 300/5600, floor 560, throttled", got)
	}
	c.floorOverride = 200
	if st := c.QuotaStatus(); st.Installations[0].Throttled || st.Installations[0].Floor != 200 {
		t.Fatalf("with floor 200 and 300 left status = %+v, want not throttled", st.Installations[0])
	}
}

func TestClassifyPath(t *testing.T) {
	for path, want := range map[string]string{
		"/repos/o/r/pulls/7":                                                     "pulls",
		"/repos/o/r/pulls/7/reviews?per_page=100&page=1":                         "pulls/reviews",
		"/repos/o/r/commits/0123456789abcdef0123456789abcdef01234567/check-runs": "commits/check-runs",
		"/repos/o/r/actions/runs/55/attempts/1/jobs?page=1":                      "actions/runs",
		"/rate_limit": "rate_limit",
		"/repos/o/r":  "repo",
	} {
		if got := classifyPath(path); got != want {
			t.Errorf("classifyPath(%q) = %q, want %q", path, got, want)
		}
	}
}

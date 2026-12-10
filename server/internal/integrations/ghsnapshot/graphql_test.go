package ghsnapshot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// graphqlServer serves the token mint, POST /graphql and GET /rate_limit.
// gqlRemaining is sent as the GraphQL bucket's X-RateLimit-Remaining.
func graphqlServer(t *testing.T, gqlHits, probeHits *int32, gqlRemaining, coreRemaining int, gqlBody string) *httptest.Server {
	t.Helper()
	reset := itoa(time.Now().Add(30 * time.Minute).Unix())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_x","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
		case r.URL.Path == "/graphql":
			atomic.AddInt32(gqlHits, 1)
			w.Header().Set("X-RateLimit-Remaining", itoa(int64(gqlRemaining)))
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Reset", reset)
			_, _ = w.Write([]byte(gqlBody))
		case r.URL.Path == "/rate_limit":
			atomic.AddInt32(probeHits, 1)
			_, _ = w.Write([]byte(`{"resources":{"core":{"limit":5600,"remaining":` + itoa(int64(coreRemaining)) + `,"reset":` + reset + `},"graphql":{"limit":5000,"remaining":` + itoa(int64(gqlRemaining)) + `,"reset":` + reset + `}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const gqlOK = `{"data":{"node":{"id":"n"}}}`

func gqlCall(c *Client, ctx context.Context, query string) error {
	var out struct{ Node *struct{ ID string } }
	return c.GraphQL(ctx, 1, "test", query, map[string]string{"id": "n"}, &out)
}

func TestGraphQLTracksItsOwnBucketAndMetersByClass(t *testing.T) {
	var g, p int32
	srv := graphqlServer(t, &g, &p, 4000, 5000, gqlOK)
	c := newTestClient(t, srv.URL)
	if err := gqlCall(c, context.Background(), "query { x }"); err != nil {
		t.Fatal(err)
	}
	st := c.QuotaStatus()
	if len(st.Installations) != 1 || st.Installations[0].GraphQL == nil {
		t.Fatalf("installations = %+v, want one with a graphql bucket", st.Installations)
	}
	in := st.Installations[0]
	if in.GraphQL.Remaining != 4000 || in.GraphQL.Limit != 5000 || in.GraphQL.Floor != 500 || in.GraphQL.Throttled {
		t.Fatalf("graphql bucket = %+v", in.GraphQL)
	}
	if in.Limit != 0 || in.Remaining != 0 {
		t.Fatalf("GraphQL headers leaked into the core bucket: %+v", in)
	}
	if s := callerStat(c, "graphql test"); s.Network != 1 {
		t.Fatalf("graphql test stats = %+v, want 1 network", s)
	}
}

func TestGraphQLShedsReadsBelowFloorButNeverMutationsOrEssential(t *testing.T) {
	var g, p int32
	srv := graphqlServer(t, &g, &p, 5000, 5000, gqlOK)
	c := newTestClient(t, srv.URL)
	c.recordGraphQLRate(1, 100, 5000, time.Now().Add(time.Hour))

	err := gqlCall(c, context.Background(), "query { x }")
	var rl *RateLimitError
	if !errors.As(err, &rl) || !rl.Shed {
		t.Fatalf("read below floor: err = %v, want a shed RateLimitError", err)
	}
	if atomic.LoadInt32(&g) != 0 {
		t.Fatal("a shed read must not reach GitHub")
	}
	if s := callerStat(c, "graphql test"); s.Shed != 1 {
		t.Fatalf("stats = %+v, want 1 shed", s)
	}
	if err := gqlCall(c, context.Background(), "mutation { x }"); err != nil {
		t.Fatalf("mutation below floor: %v, want it sent (writes are never shed)", err)
	}
	// The mutation's response restored the bucket to 5000: drop it again so
	// only the essential exemption can let the read through.
	c.recordGraphQLRate(1, 100, 5000, time.Now().Add(time.Hour))
	if err := gqlCall(c, WithEssential(context.Background()), "query { x }"); err != nil {
		t.Fatalf("essential read below floor: %v, want it sent", err)
	}
	if got := atomic.LoadInt32(&g); got != 2 {
		t.Fatalf("graphql hits = %d, want 2", got)
	}
}

func TestGraphQLRateLimitedAnswerZeroesTheBucket(t *testing.T) {
	var g, p int32
	srv := graphqlServer(t, &g, &p, 0, 5000, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`)
	c := newTestClient(t, srv.URL)
	err := gqlCall(c, context.Background(), "query { x }")
	var rl *RateLimitError
	if !errors.As(err, &rl) || !rl.Primary {
		t.Fatalf("err = %v, want a primary RateLimitError", err)
	}
	if b := c.QuotaStatus().Installations[0].GraphQL; b == nil || b.Remaining != 0 || !b.Throttled {
		t.Fatalf("bucket = %+v, want remaining 0 and throttled", b)
	}
}

func TestRateLimitRecordsTheGraphQLBucket(t *testing.T) {
	var g, p int32
	srv := graphqlServer(t, &g, &p, 321, 4000, gqlOK)
	c := newTestClient(t, srv.URL)
	if _, _, err := c.RateLimit(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	in := c.QuotaStatus().Installations[0]
	if in.Remaining != 4000 || in.GraphQL == nil || in.GraphQL.Remaining != 321 || !in.GraphQL.Throttled {
		t.Fatalf("status = %+v, want core 4000 and a throttled graphql bucket at 321", in)
	}
}

func TestAdmitBrokerTokenShedsReadsBelowFloorOnEitherBucket(t *testing.T) {
	cases := []struct {
		name      string
		gql, core int
		wantShed  bool
	}{
		{"both healthy", 5000, 5000, false},
		{"core below floor", 5000, 100, true},
		{"graphql below floor", 100, 5000, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var g, p int32
			srv := graphqlServer(t, &g, &p, tc.gql, tc.core, gqlOK)
			c := newTestClient(t, srv.URL)
			err := c.AdmitBrokerToken(context.Background(), 1, BrokerTokenRead)
			var rl *RateLimitError
			if shed := errors.As(err, &rl) && rl.Shed; shed != tc.wantShed {
				t.Fatalf("read token: err = %v, want shed=%v", err, tc.wantShed)
			}
			s := callerStat(c, BrokerReadClass)
			if tc.wantShed && s.Shed != 1 || !tc.wantShed && s.Network != 1 {
				t.Fatalf("read-token stats = %+v", s)
			}
			// A write token is issued whatever the quota.
			if err := c.AdmitBrokerToken(context.Background(), 1, BrokerTokenWrite); err != nil {
				t.Fatalf("write token: %v, want it never shed", err)
			}
			if w := callerStat(c, BrokerWriteClass); w.Network != 1 || w.Shed != 0 {
				t.Fatalf("write-token stats = %+v, want 1 issued", w)
			}
		})
	}
}

func TestAdmitBrokerTokenProbesOnlyWhenTheReadingIsStale(t *testing.T) {
	var g, p int32
	srv := graphqlServer(t, &g, &p, 5000, 5000, gqlOK)
	c := newTestClient(t, srv.URL)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := c.AdmitBrokerToken(ctx, 1, BrokerTokenRead); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(&p); got != 1 {
		t.Fatalf("rate_limit probes = %d, want 1 for three admissions within the reading age", got)
	}
	now := time.Now().Add(time.Minute)
	c.now = func() time.Time { return now }
	if err := c.AdmitBrokerToken(ctx, 1, BrokerTokenRead); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&p); got != 2 {
		t.Fatalf("rate_limit probes = %d, want 2 after the reading aged out", got)
	}
}

func TestAdmitBrokerTokenOnDisabledClientAdmits(t *testing.T) {
	var c *Client
	if err := c.AdmitBrokerToken(context.Background(), 1, BrokerTokenRead); err != nil {
		t.Fatalf("nil client: %v, want nil", err)
	}
}

func TestAdmitBrokerTokenNeverShedsIdentityProbe(t *testing.T) {
	var g, p int32
	srv := graphqlServer(t, &g, &p, 5000, 5000, gqlOK)
	c := newTestClient(t, srv.URL)
	c.recordRate(1, 10, 5600, time.Now().Add(time.Hour))
	c.recordGraphQLRate(1, 10, 5000, time.Now().Add(time.Hour))
	if err := c.AdmitBrokerToken(context.Background(), 1, BrokerTokenIdentity); err != nil {
		t.Fatalf("identity probe below floor: %v, want it admitted (the run's broker needs it)", err)
	}
	if s := callerStat(c, BrokerIdentityClass); s.Network != 1 || s.Shed != 0 {
		t.Fatalf("identity stats = %+v", s)
	}
}

// A cold cache must not let followers admit while the first probe is still
// reading the quota: every simultaneous admission waits for the one probe.
func TestAdmitBrokerTokenFollowersAwaitTheInFlightProbe(t *testing.T) {
	release := make(chan struct{})
	var probes int32
	reset := itoa(time.Now().Add(30 * time.Minute).Unix())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"t","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
		case r.URL.Path == "/rate_limit":
			atomic.AddInt32(&probes, 1)
			<-release
			_, _ = w.Write([]byte(`{"resources":{"core":{"limit":5600,"remaining":50,"reset":` + reset + `},"graphql":{"limit":5000,"remaining":5000,"reset":` + reset + `}}}`))
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if _, err := c.installationToken(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	const n = 6
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() { errs <- c.AdmitBrokerToken(context.Background(), 1, BrokerTokenRead) }()
	}
	time.Sleep(200 * time.Millisecond) // every admission is now waiting on the probe
	select {
	case err := <-errs:
		t.Fatalf("an admission returned (%v) before the probe finished", err)
	default:
	}
	close(release)
	for i := 0; i < n; i++ {
		var rl *RateLimitError
		if err := <-errs; !errors.As(err, &rl) || !rl.Shed {
			t.Fatalf("admission %d: %v, want shed (core quota is 50)", i, err)
		}
	}
	if got := atomic.LoadInt32(&probes); got != 1 {
		t.Fatalf("probes = %d, want 1", got)
	}
}

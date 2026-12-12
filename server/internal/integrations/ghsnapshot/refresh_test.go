package ghsnapshot

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dbreader"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type emptyRows struct{}

func (*emptyRows) Close()                                       {}
func (*emptyRows) Err() error                                   { return nil }
func (*emptyRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (*emptyRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (*emptyRows) Next() bool                                   { return false }
func (*emptyRows) Scan(...any) error                            { return nil }
func (*emptyRows) Values() ([]any, error)                       { return nil, nil }
func (*emptyRows) RawValues() [][]byte                          { return nil }
func (*emptyRows) Conn() *pgx.Conn                              { return nil }
func (*emptyRows) TypeMap() *pgtype.Map                         { return nil }

type queryCountingDB struct {
	queries int
}

func (*queryCountingDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag(""), nil
}

func (d *queryCountingDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	d.queries++
	return &emptyRows{}, nil
}

func (*queryCountingDB) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func (*queryCountingDB) Begin(context.Context) (pgx.Tx, error) {
	return nil, errors.New("queryCountingDB does not begin transactions")
}

func enabledClient(t *testing.T) *Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{appID: "1", privateKey: key, tokens: map[int64]cachedToken{}, now: time.Now}
}

func TestListGitHubPRRowsByAddressUsesConfiguredReplica(t *testing.T) {
	primaryDB := &queryCountingDB{}
	replicaDB := &queryCountingDB{}
	primaryQueries := db.New(primaryDB)
	m := NewManager(nil, primaryQueries, nil, nil)
	m.SetReadSelector(dbreader.New(primaryQueries, replicaDB, nil))

	rows, err := m.listGitHubPRRowsByAddress(context.Background(), db.ListGitHubPRRowsByAddressParams{
		InstallationID: 1,
		RepoOwner:      "owner",
		RepoName:       "repo",
		PrNumber:       2,
	})
	if err != nil {
		t.Fatalf("list rows: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %#v, want empty result", rows)
	}
	if primaryDB.queries != 0 || replicaDB.queries != 1 {
		t.Fatalf("query calls: primary=%d replica=%d, want primary=0 replica=1", primaryDB.queries, replicaDB.queries)
	}
}

func TestChecksWatchSweepUsesConfiguredReplica(t *testing.T) {
	primaryDB := &queryCountingDB{}
	replicaDB := &queryCountingDB{}
	primaryQueries := db.New(primaryDB)
	m := NewManager(nil, primaryQueries, nil, nil)
	m.SetReadSelector(dbreader.New(primaryQueries, replicaDB, nil))

	m.sweepChecksWatched(context.Background())
	if primaryDB.queries != 0 || replicaDB.queries != 1 {
		t.Fatalf("query calls: primary=%d replica=%d, want primary=0 replica=1", primaryDB.queries, replicaDB.queries)
	}
}

// TestManagerDisabledNoOps is the clean-degradation guarantee (acceptance
// criterion 4): with no App key the manager touches nothing.
func TestManagerDisabledNoOps(t *testing.T) {
	m := NewManager(nil, nil, nil, nil)
	if m.Enabled() {
		t.Fatal("nil-client manager must be disabled")
	}
	m.Enqueue(1, "o", "r", 2)
	m.MaybeEnqueueOnView(1, "o", "r", 2, time.Time{}, false)
	m.EnqueueIfConsumed(context.Background(), 1, "o", "r", 2)
	if len(m.queue) != 0 {
		t.Fatalf("disabled manager enqueued %d items, want 0", len(m.queue))
	}
	// Start must be a safe no-op (no workers, no panic).
	m.Start(context.Background())
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

type failingQueryRowDB struct{ queryCountingDB }

func (*failingQueryRowDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return errRow{err: errors.New("database unavailable")}
}

// TestEnqueueIfConsumedDropsOnGateError: a failed gate lookup drops the
// refresh instead of enqueueing it, so a database hiccup cannot release every
// unconsumed PR onto the GitHub API. The sweeps re-arm consumed PRs later.
func TestEnqueueIfConsumedDropsOnGateError(t *testing.T) {
	m := NewManager(enabledClient(t), db.New(&failingQueryRowDB{}), nil, nil)
	m.EnqueueIfConsumed(context.Background(), 1, "o", "r", 7)
	if len(m.queue) != 0 {
		t.Fatalf("gate error enqueued %d items, want 0", len(m.queue))
	}
}

// TestEnqueueCoalesces proves the dedup / single-in-flight key (acceptance
// criterion 3): the same PR address enqueued repeatedly is coalesced to one
// pending item; distinct addresses are not.
func TestEnqueueCoalesces(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	// Workers are NOT started, so items accumulate in the queue for inspection.
	m.Enqueue(1, "o", "r", 7)
	m.Enqueue(1, "o", "r", 7)
	m.Enqueue(1, "o", "r", 7)
	if len(m.queue) != 1 {
		t.Fatalf("same address enqueued 3× produced %d queued items, want 1", len(m.queue))
	}
	m.Enqueue(1, "o", "r", 8) // different PR
	m.Enqueue(1, "o", "other", 7)
	if len(m.queue) != 3 {
		t.Fatalf("queue length = %d, want 3 distinct", len(m.queue))
	}
}

// TestMaybeEnqueueOnViewRespectsTTL: a fresh snapshot is not refreshed on view;
// a stale or missing one is.
func TestMaybeEnqueueOnViewRespectsTTL(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(10000, 0)
	m.now = func() time.Time { return now }

	m.MaybeEnqueueOnView(1, "o", "r", 1, now.Add(-10*time.Second), true) // fresh (<60s)
	if len(m.queue) != 0 {
		t.Fatal("fresh snapshot should not refresh on view")
	}
	m.MaybeEnqueueOnView(1, "o", "r", 2, now.Add(-5*time.Minute), true) // stale
	m.MaybeEnqueueOnView(1, "o", "r", 3, time.Time{}, false)            // never fetched
	if len(m.queue) != 2 {
		t.Fatalf("stale/missing snapshots enqueued %d, want 2", len(m.queue))
	}
}

// TestProcessRateLimitedSetsPause proves a rate-limited fetch records a pause
// only for that installation (acceptance criterion 3) and writes nothing.
func TestProcessRateLimitedSetsPause(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(20000, 0)
	m.now = func() time.Time { return now }
	m.jitter = func() time.Duration { return 0 }
	// A cancelled ctx keeps the rescheduled retry from lingering after the test.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.ctx = ctx
	// CHE-374 review round 4, item 2: process() now checks row eligibility
	// (github_enabled) before the outbound fetch, so this pure-unit test (no
	// real DB wired) stubs that seam directly to report one eligible row —
	// exercising the rate-limit path in isolation from row selection, which is
	// covered by its own DB-backed regression tests in refresh_db_test.go.
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	m.fetch = func(context.Context, *Client, int64, string, string, int32) (*PRSnapshot, error) {
		return nil, &RateLimitError{RetryAfter: 90 * time.Second}
	}
	// queries/pool are nil; the fetch errors before any DB write, proving the
	// rate-limit path never touches storage.
	m.process(ctx, address{InstallationID: 1, Owner: "o", Repo: "r", Number: 1})

	if got := m.rateUntil[1]; !got.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("rateUntil = %v, want %v", got, now.Add(90*time.Second))
	}
}

// TestRateLimitPauseIsReadableAndLogged (CHE-8795) proves a rate-limited fetch
// makes the pause readable per installation and logs its start and its end, so
// a stalled snapshot names its reason without reading the server log.
func TestRateLimitPauseIsReadableAndLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(30000, 0)
	m.now = func() time.Time { return now }
	m.jitter = func() time.Duration { return 0 }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.ctx = ctx
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	m.fetch = func(context.Context, *Client, int64, string, string, int32) (*PRSnapshot, error) {
		return nil, &RateLimitError{RetryAfter: 30 * time.Minute}
	}

	if _, paused := m.RateLimitUntil(1); paused {
		t.Fatal("installation 1 reads as paused before any rate limit")
	}
	m.process(ctx, address{InstallationID: 1, Owner: "o", Repo: "r", Number: 1})

	until, paused := m.RateLimitUntil(1)
	if !paused || !until.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("RateLimitUntil(1) = %v, %v; want %v, true", until, paused, now.Add(30*time.Minute))
	}
	if _, paused := m.RateLimitUntil(2); paused {
		t.Fatal("a pause on installation 1 leaks to installation 2")
	}
	started := logs.String()
	for _, want := range []string{"level=WARN", "ghsnapshot: rate limit started", "installation_id=1", "retry_after=30m0s", "until="} {
		if !strings.Contains(started, want) {
			t.Fatalf("start log missing %q:\n%s", want, started)
		}
	}

	// A second limit inside the same pause is not a new pause: one start line.
	m.extendRateLimit(1, 10*time.Minute)
	if n := strings.Count(logs.String(), "ghsnapshot: rate limit started"); n != 1 {
		t.Fatalf("start lines = %d, want 1 for one pause", n)
	}

	now = now.Add(31 * time.Minute)
	if _, paused := m.RateLimitUntil(1); paused {
		t.Fatal("installation 1 still reads as paused after the deadline")
	}
	ended := logs.String()
	for _, want := range []string{"level=INFO", "ghsnapshot: rate limit ended", "installation_id=1"} {
		if !strings.Contains(ended, want) {
			t.Fatalf("end log missing %q:\n%s", want, ended)
		}
	}
	if n := strings.Count(ended, "ghsnapshot: rate limit ended"); n != 1 {
		t.Fatalf("end lines = %d, want 1", n)
	}
}

func TestRateLimitedInstallationDoesNotOccupyWorkers(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	m.concurrency = 12
	m.sweepInterval = time.Hour
	m.jitter = func() time.Duration { return 0 }
	// CHE-374 review round 4, item 2: stub the pre-fetch row-eligibility seam
	// (no real DB wired in this pure-unit test) so process() proceeds to fetch
	// exactly as before the eligibility check was introduced.
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	m.extendRateLimit(1, 2*time.Second)

	limitedFetched := make(chan struct{}, 1)
	otherFetched := make(chan struct{}, 1)
	m.fetch = func(_ context.Context, _ *Client, installationID int64, _ string, _ string, _ int32) (*PRSnapshot, error) {
		switch installationID {
		case 1:
			limitedFetched <- struct{}{}
		case 2:
			otherFetched <- struct{}{}
		}
		return nil, errors.New("stop after fetch")
	}

	// Fill an entire worker pool with addresses from the paused installation,
	// then queue an unrelated tenant behind them.
	for number := int32(1); number <= int32(m.concurrency); number++ {
		m.Enqueue(1, "o", "r", number)
	}
	m.Enqueue(2, "o", "r", 1)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	select {
	case <-otherFetched:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("rate-limited installation occupied the global worker pool")
	}
	select {
	case <-limitedFetched:
		t.Fatal("paused installation fetched before Retry-After")
	default:
	}
}

func TestRateLimitDeadlineNeverShortens(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(21000, 0)
	m.now = func() time.Time { return now }

	m.extendRateLimit(1, 90*time.Second)
	m.extendRateLimit(1, 30*time.Second)
	if got := m.rateUntil[1]; !got.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("shorter Retry-After replaced deadline: %v", got)
	}

	m.extendRateLimit(1, 2*time.Minute)
	if got := m.rateUntil[1]; !got.Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("later Retry-After was not retained: %v", got)
	}
}

func TestRateLimitIsolatedByInstallation(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(22000, 0)
	m.now = func() time.Time { return now }
	m.jitter = func() time.Duration { return 0 }
	// CHE-374 review round 4, item 2: stub the pre-fetch row-eligibility seam
	// (no real DB wired in this pure-unit test) so process() proceeds to fetch.
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	m.extendRateLimit(1, time.Hour)

	called := false
	m.fetch = func(context.Context, *Client, int64, string, string, int32) (*PRSnapshot, error) {
		called = true
		return nil, errors.New("stop after fetch")
	}
	m.process(context.Background(), address{InstallationID: 2, Owner: "o", Repo: "r", Number: 1})
	if !called {
		t.Fatal("installation 1 rate limit blocked installation 2")
	}
	if pause := m.rateLimitPause(2); pause > 0 {
		t.Fatalf("installation 2 unexpectedly paused for %v", pause)
	}
}

func TestPersistentRateLimitReturnsToTTLSweep(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	m.jitter = func() time.Duration { return 0 }
	m.ctx = context.Background()
	// CHE-374 review round 4, item 2: stub the pre-fetch row-eligibility seam
	// (no real DB wired in this pure-unit test) so process() proceeds to fetch.
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	m.fetch = func(context.Context, *Client, int64, string, string, int32) (*PRSnapshot, error) {
		return nil, &RateLimitError{RetryAfter: time.Millisecond}
	}

	m.process(context.Background(), address{InstallationID: 1, Owner: "o", Repo: "r", Number: 1})
	// The old implementation scheduled an unbounded direct retry here. The
	// manager now records Retry-After and returns ownership to the bounded
	// open/draft TTL sweep or a later external event.
	time.Sleep(10 * time.Millisecond)
	if len(m.queue) != 0 {
		t.Fatalf("rate-limited fetch scheduled %d direct retries, want 0", len(m.queue))
	}
}

// TestScheduleChaseBounded proves the chase window terminates (acceptance
// criterion 7): after maxChaseAttempts the address stops being rescheduled.
func TestScheduleChaseBounded(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.ctx = ctx
	addr := address{InstallationID: 1, Owner: "o", Repo: "r", Number: 1}
	for i := 0; i < maxChaseAttempts; i++ {
		m.scheduleChase(addr)
		if m.attempts[addr] != i+1 {
			t.Fatalf("attempt %d recorded as %d", i+1, m.attempts[addr])
		}
	}
	// One more chase past the cap clears tracking and does not reschedule.
	m.scheduleChase(addr)
	if _, ok := m.attempts[addr]; ok {
		t.Fatal("chase past the cap must stop and clear attempts")
	}
}

// CHE-3419: an installation that fails the allowlist policy is never queued;
// the denial is logged once per sweep interval, and an allowed one is unchanged.
func TestEnqueueSkipsDisallowedInstallation(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(30000, 0)
	m.now = func() time.Time { return now }
	m.SetInstallationFilter(func(id int64) bool { return id == 1 })

	m.Enqueue(2, "o", "r", 7)
	m.Enqueue(2, "o", "r", 8)
	if len(m.queue) != 0 || len(m.active) != 0 {
		t.Fatalf("disallowed installation queued %d items (active %d), want 0", len(m.queue), len(m.active))
	}
	m.Enqueue(1, "o", "r", 7)
	if len(m.queue) != 1 {
		t.Fatalf("allowed installation queued %d items, want 1", len(m.queue))
	}
	m.MaybeEnqueueOnView(2, "o", "r", 9, time.Time{}, false)
	if len(m.queue) != 1 {
		t.Fatalf("view trigger queued a disallowed installation: queue=%d", len(m.queue))
	}
}

// CHE-5313: a refresh that hangs (blocked fetch or write) must not hold its
// worker forever; with every worker wedged no snapshot refreshes and every
// checks_finished wakeup stalls.
func TestHungRefreshDoesNotWedgeWorker(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	m.concurrency = 1
	m.processTimeout = 100 * time.Millisecond
	m.jitter = func() time.Duration { return 0 }
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	second := make(chan struct{}, 1)
	m.fetch = func(ctx context.Context, _ *Client, _ int64, _ string, _ string, number int32) (*PRSnapshot, error) {
		if number == 1 {
			<-ctx.Done() // a stuck GitHub call that only the context can end
			return nil, ctx.Err()
		}
		second <- struct{}{}
		return nil, errors.New("stop after fetch")
	}
	m.Enqueue(1, "o", "r", 1)
	m.Enqueue(1, "o", "r", 2)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	select {
	case <-second:
	case <-time.After(2 * time.Second):
		t.Fatal("a hung refresh wedged the only worker")
	}
}

func TestEnqueuePriorityBypassesRateLimitAndCancelsDeferral(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	m.concurrency = 2
	m.sweepInterval = time.Hour
	m.jitter = func() time.Duration { return 0 }
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}
	m.extendRateLimit(1, 5*time.Minute)

	fetched := make(chan int32, 4)
	m.fetch = func(_ context.Context, _ *Client, _ int64, _ string, _ string, number int32) (*PRSnapshot, error) {
		fetched <- number
		return nil, errors.New("stop after fetch")
	}

	// Both addresses enter the normal queue and become deferred behind the 5m pause.
	m.Enqueue(1, "o", "r", 10)
	m.Enqueue(1, "o", "r", 20)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	// Wait until both normal enqueues have been picked up and deferred.
	deadline := time.Now().Add(time.Second)
	for {
		m.mu.Lock()
		nDeferred := len(m.deferred)
		m.mu.Unlock()
		if nDeferred == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Priority enqueue cancels PR 20's deferral timer and fetches it immediately,
	// while PR 10 and the installation pause stay intact.
	m.EnqueuePriority(1, "o", "r", 20)

	select {
	case got := <-fetched:
		if got != 20 {
			t.Fatalf("fetched PR %d, want 20", got)
		}
	case <-time.After(time.Second):
		t.Fatal("priority enqueue did not bypass rate-limit deferral")
	}
	select {
	case unexpected := <-fetched:
		t.Fatalf("background PR %d unexpectedly bypassed rate limit", unexpected)
	case <-time.After(50 * time.Millisecond):
	}
	if _, paused := m.RateLimitUntil(1); !paused {
		t.Fatal("installation rate limit pause must remain active for background sweeps")
	}
}

func TestEnqueuePriorityRespectsPerPRCooldownOnRateLimit(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	var nowMu sync.Mutex
	now := time.Unix(40000, 0)
	m.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	m.jitter = func() time.Duration { return 0 }
	m.concurrency = 1
	m.sweepInterval = time.Hour
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}

	calls := make(chan struct{}, 4)
	m.fetch = func(context.Context, *Client, int64, string, string, int32) (*PRSnapshot, error) {
		calls <- struct{}{}
		return nil, &RateLimitError{RetryAfter: 2 * time.Minute}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	// First priority probe hits 403/429 and sets a 2m per-PR cooldown.
	m.EnqueuePriority(1, "o", "r", 99)
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("first priority probe did not run")
	}
	// Wait for finish() to clear active[addr].
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		active := m.active[address{InstallationID: 1, Owner: "o", Repo: "r", Number: 99}]
		m.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Second priority probe inside the cooldown must defer rather than hammer GitHub.
	m.EnqueuePriority(1, "o", "r", 99)
	select {
	case <-calls:
		t.Fatal("priority probe hammered GitHub inside per-PR cooldown")
	case <-time.After(50 * time.Millisecond):
	}

	// Once the cooldown expires, priority probing runs again.
	nowMu.Lock()
	now = now.Add(3 * time.Minute)
	nowMu.Unlock()
	m.EnqueuePriority(1, "o", "r", 99)
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("priority probe did not resume after per-PR cooldown expired")
	}
}

func TestTrailingEnqueuePriorityRespectsNewRateLimitCooldown(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(45000, 0)
	m.now = func() time.Time { return now }
	m.jitter = func() time.Duration { return 0 }
	m.concurrency = 1
	m.sweepInterval = time.Hour
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}

	inFetch := make(chan struct{}, 1)
	releaseFetch := make(chan struct{})
	calls := make(chan struct{}, 4)
	var once sync.Once
	m.fetch = func(context.Context, *Client, int64, string, string, int32) (*PRSnapshot, error) {
		calls <- struct{}{}
		once.Do(func() {
			inFetch <- struct{}{}
			<-releaseFetch
		})
		return nil, &RateLimitError{RetryAfter: 2 * time.Minute}
	}

	addr := address{InstallationID: 1, Owner: "o", Repo: "r", Number: 77}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		m.release(addr)
	})
	m.Start(ctx)

	m.Enqueue(1, "o", "r", 77)
	select {
	case <-inFetch:
		<-calls
	case <-time.After(time.Second):
		t.Fatal("initial fetch did not start")
	}

	// EnqueuePriority arrives while the initial fetch is in flight and before it hits RateLimitError.
	m.EnqueuePriority(1, "o", "r", 77)
	close(releaseFetch)

	select {
	case <-calls:
		t.Fatal("trailing EnqueuePriority bypassed newly recorded per-PR cooldown")
	case <-time.After(100 * time.Millisecond):
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		deferred := m.deferred[addr] != nil
		prioritized := m.priority[addr]
		m.mu.Unlock()
		if deferred && !prioritized {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("trailing request was not deferred behind rateUntil with priority cleared")
}

func TestPriorityProbeDoesNotExtendActiveInstallationPause(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	var nowMu sync.Mutex
	now := time.Unix(50000, 0)
	m.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	m.jitter = func() time.Duration { return 0 }
	m.concurrency = 1
	m.sweepInterval = time.Hour
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}

	initialDeadline := now.Add(2 * time.Minute)
	m.ExtendRateLimit(1, 2*time.Minute)

	// Advance 1 minute into the active pause, then let a priority probe hit a
	// secondary RateLimitError (5m). It must cool down that PR without sliding
	// the installation-wide pause forward past initialDeadline.
	nowMu.Lock()
	now = now.Add(time.Minute)
	nowMu.Unlock()

	calls := make(chan int32, 4)
	m.fetch = func(_ context.Context, _ *Client, _ int64, _ string, _ string, number int32) (*PRSnapshot, error) {
		calls <- number
		return nil, &RateLimitError{RetryAfter: 5 * time.Minute}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	m.EnqueuePriority(1, "o", "r", 20)
	select {
	case got := <-calls:
		if got != 20 {
			t.Fatalf("fetched PR %d, want 20", got)
		}
	case <-time.After(time.Second):
		t.Fatal("priority probe did not run")
	}

	// Wait until process/finish completes.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		active := m.active[address{InstallationID: 1, Owner: "o", Repo: "r", Number: 20}]
		m.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	until, paused := m.RateLimitUntil(1)
	if !paused || !until.Equal(initialDeadline) {
		t.Fatalf("RateLimitUntil(1) = %v (paused=%v), want unchanged %v", until, paused, initialDeadline)
	}
}

func TestPrimaryRateLimitBlocksPriorityProbeUntilReset(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(55000, 0)
	m.now = func() time.Time { return now }
	m.jitter = func() time.Duration { return 0 }
	m.concurrency = 1
	m.sweepInterval = time.Hour
	m.listRows = func(context.Context, db.ListGitHubPRRowsByAddressParams) ([]db.ListGitHubPRRowsByAddressRow, error) {
		return []db.ListGitHubPRRowsByAddressRow{{State: "open"}}, nil
	}

	calls := make(chan int32, 4)
	m.fetch = func(_ context.Context, _ *Client, _ int64, _ string, _ string, number int32) (*PRSnapshot, error) {
		calls <- number
		return nil, &RateLimitError{RetryAfter: 5 * time.Minute, Primary: true}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)

	m.EnqueuePriority(1, "o", "r", 20)
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("first priority probe did not run")
	}

	// A different priority PR on the same exhausted installation must not send
	// doomed 403 requests while the primary rate limit pause is active.
	m.EnqueuePriority(1, "o", "r", 21)
	select {
	case got := <-calls:
		t.Fatalf("priority PR %d bypassed primary rate limit exhaustion", got)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestEnqueueCICoalescesNonCompletedBursts(t *testing.T) {
	m := NewManager(enabledClient(t), nil, nil, nil)
	now := time.Unix(60000, 0)
	m.now = func() time.Time { return now }

	addr := address{InstallationID: 1, Owner: "o", Repo: "r", Number: 10}
	m.recordSuccess(addr)

	// Non-completed CI event within cooldown is skipped (avoids 100x in_progress churn).
	m.EnqueueCI(1, "o", "r", 10, false)
	if len(m.queue) != 0 {
		t.Fatalf("non-completed CI burst queued %d items within cooldown, want 0", len(m.queue))
	}

	// Completed CI event always triggers an immediate refresh.
	m.EnqueueCI(1, "o", "r", 10, true)
	if len(m.queue) != 1 {
		t.Fatalf("completed CI event queued %d items, want 1", len(m.queue))
	}
}

func TestLowRateHeadroomCheck(t *testing.T) {
	c := enabledClient(t)
	now := time.Unix(70000, 0)
	c.now = func() time.Time { return now }

	if c.LowRateHeadroom(1, 1000) {
		t.Fatal("unobserved installation must not report low headroom")
	}
	c.recordRateHeadroom(1, 400, now.Add(20*time.Minute))
	if !c.LowRateHeadroom(1, 1000) {
		t.Fatal("expected low headroom when remaining=400 < floor=1000")
	}
	c.recordRateHeadroom(2, 2500, now.Add(20*time.Minute))
	if c.LowRateHeadroom(2, 1000) {
		t.Fatal("installation 2 has 2500 remaining >= 1000")
	}
}

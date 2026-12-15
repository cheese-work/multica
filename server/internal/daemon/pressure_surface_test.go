package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/repocache"
)

func newPressureTestDaemon(t *testing.T, probe *swappableProbe, clock *fakeClock) *Daemon {
	t.Helper()
	d := New(Config{WorkspacesRoot: t.TempDir(), DaemonID: "daemon-test", ServerBaseURL: "https://api.example.test"},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.pressureProbe = probe.Get
	d.pressureNow = clock.Now
	return d
}

func healthPressure(t *testing.T, d *Daemon) (present, value bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	d.healthHandler(time.Now()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	v, ok := raw["disk_pressure"]
	b, _ := v.(bool)
	return ok, b
}

func TestHealthReportsDiskPressureOnTripAndRecovery(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 300, 1000, 900))
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	d := newPressureTestDaemon(t, probe, clock)
	ctx := context.Background()

	d.checkDiskPressure(ctx)
	if present, _ := healthPressure(t, d); present {
		t.Fatal("healthy host must omit disk_pressure")
	}

	probe.Set(fsOf(500, 10, 1000, 900))
	clock.Advance(pressureProbeInterval)
	d.checkDiskPressure(ctx)
	if present, v := healthPressure(t, d); !present || !v {
		t.Fatalf("tripped host: disk_pressure present=%v value=%v", present, v)
	}

	probe.Set(fsOf(500, 300, 1000, 900))
	for i := 0; i < pressureRecoverSamples; i++ {
		clock.Advance(pressureProbeInterval)
		d.checkDiskPressure(ctx)
	}
	if present, _ := healthPressure(t, d); present {
		t.Fatal("recovered host must omit disk_pressure again")
	}
}

// syncRecorder is a repoCacheBackend that only counts Sync calls.
type syncRecorder struct {
	repoCacheBackend
	calls atomic.Int64
}

func (s *syncRecorder) Sync(string, []repocache.RepoInfo) error { s.calls.Add(1); return nil }

func TestBackgroundRepoSyncDefersWhileHeldAndResumesOnRecovery(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 10, 1000, 900))
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	d := newPressureTestDaemon(t, probe, clock)
	rec := &syncRecorder{}
	d.repoCache = rec
	repos := []RepoData{{URL: "https://example.test/o/r.git"}}

	d.syncWorkspaceRepos("ws-1", repos)
	if got := rec.calls.Load(); got != 0 {
		t.Fatalf("sync ran %d times while the breaker held", got)
	}

	probe.Set(fsOf(500, 300, 1000, 900))
	for i := 0; i < pressureRecoverSamples; i++ {
		clock.Advance(pressureProbeInterval)
		d.checkDiskPressure(context.Background())
	}
	d.waitBackgroundSyncs()
	if got := rec.calls.Load(); got != 1 {
		t.Fatalf("deferred sync ran %d times after recovery, want 1", got)
	}
}

func TestBackgroundRepoSyncRunsOnHealthyHost(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 300, 1000, 900))
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	d := newPressureTestDaemon(t, probe, clock)
	rec := &syncRecorder{}
	d.repoCache = rec
	d.syncWorkspaceRepos("ws-1", []RepoData{{URL: "https://example.test/o/r.git"}})
	if got := rec.calls.Load(); got != 1 {
		t.Fatalf("healthy host synced %d times, want 1", got)
	}
}

// Without the batch route the daemon falls back to per-runtime claims, which
// cannot say "chat only". While held it must send none of them.
func TestHeldDaemonSkipsLegacyClaims(t *testing.T) {
	var batch, legacy atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/daemon/tasks/claim"):
			batch.Add(1)
			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "/tasks/claim"):
			legacy.Add(1)
			_, _ = w.Write([]byte(`{"task":null}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	probe := &swappableProbe{}
	probe.Set(fsOf(500, 10, 1000, 900))
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	d := New(Config{ServerBaseURL: srv.URL, DaemonID: "daemon-test", WorkspacesRoot: t.TempDir()},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.pressureProbe, d.pressureNow = probe.Get, clock.Now
	d.checkDiskPressure(context.Background())

	// First call learns the route is missing; neither call may use the legacy route.
	for i := 0; i < 2; i++ {
		if _, err := d.claimTasksWSFirst(context.Background(), "daemon-test", []string{"rt-1"}, 2, nil); err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
	}
	if got := legacy.Load(); got != 0 {
		t.Fatalf("held daemon made %d legacy per-runtime claims", got)
	}
}

func TestDeferredRepoSyncsMergeByURL(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 10, 1000, 900))
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	d := newPressureTestDaemon(t, probe, clock)
	var got []string
	d.repoCache = &recordingSyncCache{onSync: func(ws string, repos []repocache.RepoInfo) {
		for _, r := range repos {
			got = append(got, ws+" "+r.URL)
		}
	}}

	a := RepoData{URL: "https://example.test/o/a.git"}
	b := RepoData{URL: "https://example.test/o/b.git"}
	d.syncWorkspaceRepos("ws-1", []RepoData{a})
	d.syncWorkspaceRepos("ws-1", []RepoData{b})
	d.syncWorkspaceRepos("ws-1", []RepoData{a}) // a repeat must not duplicate

	probe.Set(fsOf(500, 300, 1000, 900))
	for i := 0; i < pressureRecoverSamples; i++ {
		clock.Advance(pressureProbeInterval)
		d.checkDiskPressure(context.Background())
	}
	d.waitBackgroundSyncs()
	if len(got) != 2 {
		t.Fatalf("replayed %v, want both repos once", got)
	}
}

// recordingSyncCache hands the synced repo list to a callback.
type recordingSyncCache struct {
	repoCacheBackend
	onSync func(ws string, repos []repocache.RepoInfo)
}

func (c *recordingSyncCache) Sync(ws string, repos []repocache.RepoInfo) error {
	c.onSync(ws, repos)
	return nil
}

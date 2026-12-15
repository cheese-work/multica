package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pressureClaimFixture runs the real claim loop against a fake server that
// records the max_non_dm_tasks of every claim and always replies empty.
type pressureClaimFixture struct {
	d      *Daemon
	claims atomic.Int64
	mu     sync.Mutex
	held   []bool // per claim: true when max_non_dm_tasks == 0 was sent
}

func (f *pressureClaimFixture) record(held bool) {
	f.mu.Lock()
	f.held = append(f.held, held)
	f.mu.Unlock()
}

// since returns the held flags of claims after index n.
func (f *pressureClaimFixture) since(n int) []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.held[n:]...)
}

func (f *pressureClaimFixture) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.held)
}

func newPressureClaimFixture(t *testing.T, probe func() []fsSample, clock func() time.Time) (*pressureClaimFixture, func()) {
	t.Helper()
	f := &pressureClaimFixture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/daemon/tasks/claim") {
			var body struct {
				MaxNonDM *int `json:"max_non_dm_tasks"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.record(body.MaxNonDM != nil && *body.MaxNonDM == 0)
			f.claims.Add(1)
			_, _ = w.Write([]byte(`{"tasks":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	d := New(Config{
		ServerBaseURL:      srv.URL,
		HeartbeatInterval:  time.Hour,
		PollInterval:       10 * time.Millisecond,
		MaxConcurrentTasks: 2,
	}, slog.New(slog.NewTextHandler(noopWriter{}, nil)))
	d.workspaces["ws-1"] = &workspaceState{workspaceID: "ws-1", runtimeIDs: []string{"rt-1"}}
	d.runtimeIndex["rt-1"] = Runtime{ID: "rt-1", Provider: "claude"}
	d.cancelPollInterval = time.Hour
	d.pressureProbe = probe
	d.pressureNow = clock
	f.d = d

	sem := newTaskSlotSemaphore(d.cfg.MaxConcurrentTasks)
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	go d.runBatchPoller(ctx, ctx, sem, make(chan struct{}, 1), &wg)
	return f, func() { cancel(); wg.Wait() }
}

// fakeClock is a settable clock safe for the poller goroutine.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// swappableProbe lets a test change what the daemon "sees".
type swappableProbe struct {
	mu sync.Mutex
	s  []fsSample
}

func (p *swappableProbe) Set(s ...fsSample) { p.mu.Lock(); p.s = s; p.mu.Unlock() }
func (p *swappableProbe) Get() []fsSample {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]fsSample(nil), p.s...)
}

func TestClaimLoop_TrippedClaimsChatOnly(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 10, 1000, 900)) // 2% free: trip
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	f, stop := newPressureClaimFixture(t, probe.Get, clock.Now)
	defer stop()

	admissionWaitFor(t, "claims while tripped", func() bool { return f.count() >= 3 })
	for i, held := range f.since(0) {
		if !held {
			t.Fatalf("claim %d asked for issue tasks while tripped", i)
		}
	}
	if !f.d.pressure.Tripped() {
		t.Fatal("monitor not tripped")
	}
	if got := f.d.heartbeatRequest("rt-1"); !got.DiskPressure {
		t.Fatal("heartbeat did not report disk_pressure")
	}

	// Space returns: two healthy samples, spaced by the sample gap, release it.
	probe.Set(fsOf(500, 300, 1000, 900))
	for i := 0; i < pressureRecoverSamples; i++ {
		clock.Advance(pressureProbeInterval)
		f.d.checkDiskPressure(context.Background())
	}
	n := f.count()
	admissionWaitFor(t, "claims after recovery", func() bool { return f.count() >= n+3 })
	for i, held := range f.since(n + 1) {
		if held {
			t.Fatalf("claim %d after recovery still capped", i)
		}
	}
	if got := f.d.heartbeatRequest("rt-1"); got.DiskPressure {
		t.Fatal("heartbeat still reports disk_pressure after recovery")
	}
}

func TestClaimLoop_HealthyHostNeverCaps(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 300, 1000, 900))
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	f, stop := newPressureClaimFixture(t, probe.Get, clock.Now)
	defer stop()
	admissionWaitFor(t, "claims", func() bool { return f.count() >= 3 })
	for i, held := range f.since(0) {
		if held {
			t.Fatalf("claim %d capped on a healthy host", i)
		}
	}
}

func TestClaimLoop_RestartInBandStartsHeld(t *testing.T) {
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 45, 1000, 900)) // 9%: between trip and recover
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	f, stop := newPressureClaimFixture(t, probe.Get, clock.Now)
	defer stop()
	admissionWaitFor(t, "claims", func() bool { return f.count() >= 3 })
	for i, held := range f.since(0) {
		if !held {
			t.Fatalf("claim %d on a fresh daemon in the hysteresis band was not held", i)
		}
	}
}

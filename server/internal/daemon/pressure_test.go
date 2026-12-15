package daemon

import (
	"testing"
	"time"
)

const gib = uint64(1) << 30

// fs builds a sample for a volume of totalGiB with the given free GiB and
// inode counts (files == 0 means inodes are not reported by this filesystem).
func fsOf(totalGiB, freeGiB uint64, files, filesFree uint64) fsSample {
	return fsSample{Path: "/x", Total: totalGiB * gib, Avail: freeGiB * gib, Files: files, FilesFree: filesFree}
}

func TestClassifyFS(t *testing.T) {
	cases := []struct {
		name string
		s    fsSample
		want pressureLevel
	}{
		{"plenty", fsOf(500, 300, 1000, 900), pressureOK},
		{"warn on percent", fsOf(500, 70, 0, 0), pressureWarn},            // 14%
		{"big disk above both floors", fsOf(4000, 700, 0, 0), pressureOK}, // 17.5%
		{"warn on absolute bytes", fsOf(100, 19, 0, 0), pressureWarn},     // 19%: <20 GiB
		{"trip on percent", fsOf(500, 39, 0, 0), pressureTrip},            // 7.8%
		{"trip on absolute bytes", fsOf(100, 9, 0, 0), pressureTrip},      // 9 GiB < 10 GiB clamp
		{"small volume trip floor 2GiB", fsOf(10, 1, 0, 0), pressureTrip}, // 1 GiB < 2 GiB
		{"small volume not tripped above floor", fsOf(20, 3, 0, 0), pressureWarn},
		{"20 GiB warning on a 50 GiB mount", fsOf(50, 15, 0, 0), pressureWarn}, // 30%, 15 GiB < 20 GiB
		{"above the 20 GiB warning", fsOf(50, 21, 0, 0), pressureOK},
		{"20 GiB warning on a 32 GiB mount", fsOf(32, 15, 0, 0), pressureWarn}, // 47%, 15 GiB < 20 GiB
		{"warn on inodes", fsOf(500, 300, 1000, 99), pressureWarn},             // 9.9%
		{"trip on inodes", fsOf(500, 300, 1000, 49), pressureTrip},             // 4.9%
		{"inodes not reported", fsOf(500, 300, 0, 0), pressureOK},              // btrfs-style
		{"probe failure trips", fsSample{Path: "/x", Err: errTestProbe}, pressureTrip},
		{"zero total is a failure", fsSample{Path: "/x"}, pressureTrip},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := classifyFS(tc.s)
			if got != tc.want {
				t.Fatalf("classifyFS(%+v) = %v, want %v", tc.s, got, tc.want)
			}
		})
	}
}

var errTestProbe = &probeErr{}

type probeErr struct{}

func (*probeErr) Error() string { return "probe failed" }

func TestRecoveredFS(t *testing.T) {
	cases := []struct {
		name string
		s    fsSample
		want bool
	}{
		{"healthy", fsOf(500, 300, 1000, 900), true},
		{"just above trip is not recovered", fsOf(500, 45, 0, 0), false}, // 9%
		{"12 percent recovered", fsOf(500, 60, 0, 0), true},
		{"inode band not recovered", fsOf(500, 300, 1000, 70), false}, // 7%
		{"probe failure", fsSample{Err: errTestProbe}, false},
	}
	for _, tc := range cases {
		if got := recoveredFS(tc.s); got != tc.want {
			t.Errorf("%s: recoveredFS = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPressureMonitor_TripRecoverHysteresis(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	healthy := []fsSample{fsOf(500, 300, 1000, 900)}
	band := []fsSample{fsOf(500, 45, 1000, 900)} // 9%: above trip, below recover
	trip := []fsSample{fsOf(500, 20, 1000, 900)}

	step := func(s []fsSample) pressureObservation {
		now = now.Add(30 * time.Second)
		return m.Observe(now, s)
	}

	if o := step(healthy); o.Tripped || o.Edge != "" {
		t.Fatalf("healthy start: %+v", o)
	}
	o := step(trip)
	if !o.Tripped || o.Edge != pressureEdgeTrip {
		t.Fatalf("trip: %+v", o)
	}
	// Staying tripped must not re-alert (edge-only).
	if o := step(trip); !o.Tripped || o.Edge != "" {
		t.Fatalf("second trip sample re-alerted: %+v", o)
	}
	// One healthy sample is not enough.
	if o := step(healthy); !o.Tripped || o.Edge != "" {
		t.Fatalf("recovered after one healthy sample: %+v", o)
	}
	// Flap back into the band resets the streak.
	if o := step(band); !o.Tripped {
		t.Fatalf("band sample released the hold: %+v", o)
	}
	if o := step(healthy); !o.Tripped {
		t.Fatalf("streak not reset by band sample: %+v", o)
	}
	// Second consecutive healthy sample recovers, once.
	o = step(healthy)
	if o.Tripped || o.Edge != pressureEdgeRecover {
		t.Fatalf("expected recover edge: %+v", o)
	}
	if o := step(healthy); o.Tripped || o.Edge != "" {
		t.Fatalf("recover re-alerted: %+v", o)
	}
}

func TestPressureMonitor_WorstMountWins(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	o := m.Observe(now, []fsSample{fsOf(500, 300, 0, 0), fsOf(500, 20, 0, 0)})
	if !o.Tripped {
		t.Fatalf("one tripped mount must hold claims: %+v", o)
	}
	if len(o.Reasons) == 0 {
		t.Fatalf("no reason reported for the tripped mount")
	}
}

func TestPressureMonitor_StartupInBandStaysHeld(t *testing.T) {
	// A restarted daemon has no memory of an earlier trip. A volume sitting in
	// the hysteresis band must not claim until it proves two healthy samples.
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	band := []fsSample{fsOf(500, 45, 0, 0)}
	o := m.Observe(now, band)
	if !o.Tripped {
		t.Fatalf("first sample in band must start held: %+v", o)
	}
	healthy := []fsSample{fsOf(500, 300, 0, 0)}
	m.Observe(now.Add(30*time.Second), healthy)
	if o := m.Observe(now.Add(60*time.Second), healthy); o.Tripped {
		t.Fatalf("two healthy samples must release: %+v", o)
	}
}

func TestPressureMonitor_FirstSampleHealthyClaims(t *testing.T) {
	m := newPressureMonitor()
	if o := m.Observe(time.Now(), []fsSample{fsOf(500, 300, 0, 0)}); o.Tripped {
		t.Fatalf("healthy host must not start held: %+v", o)
	}
}

func TestPressureMonitor_RapidSamplesDoNotFakeRecovery(t *testing.T) {
	// Claim-time probes land milliseconds apart; they must not count as two
	// separate healthy samples.
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	m.Observe(now, []fsSample{fsOf(500, 20, 0, 0)})
	healthy := []fsSample{fsOf(500, 300, 0, 0)}
	now = now.Add(31 * time.Second)
	m.Observe(now, healthy)
	for i := 0; i < 5; i++ {
		now = now.Add(100 * time.Millisecond)
		if o := m.Observe(now, healthy); !o.Tripped {
			t.Fatalf("burst sample %d released the hold", i)
		}
	}
	now = now.Add(30 * time.Second)
	if o := m.Observe(now, healthy); o.Tripped {
		t.Fatalf("a spaced second healthy sample must release: %+v", o)
	}
}

func TestPressureMonitor_TripIsImmediateEvenWhenRapid(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	m.Observe(now, []fsSample{fsOf(500, 300, 0, 0)})
	if o := m.Observe(now.Add(50*time.Millisecond), []fsSample{fsOf(500, 10, 0, 0)}); !o.Tripped {
		t.Fatalf("trip must not wait for the sample gap: %+v", o)
	}
}

func TestPressureMonitor_SweepOnWarnEdgeAndCooldown(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	warn := []fsSample{fsOf(500, 70, 0, 0)}
	if o := m.Observe(now, []fsSample{fsOf(500, 300, 0, 0)}); o.Sweep {
		t.Fatalf("healthy sample requested a sweep")
	}
	now = now.Add(30 * time.Second)
	if o := m.Observe(now, warn); !o.Sweep || o.Tripped {
		t.Fatalf("warn edge must sweep without holding claims: %+v", o)
	}
	now = now.Add(30 * time.Second)
	if o := m.Observe(now, warn); o.Sweep {
		t.Fatalf("sweep repeated inside the cooldown: %+v", o)
	}
	now = now.Add(pressureSweepCooldown)
	if o := m.Observe(now, warn); !o.Sweep {
		t.Fatalf("persistent warn must sweep again after the cooldown: %+v", o)
	}
}

func TestPressureMonitor_SweepOnTripEdge(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	m.Observe(now, []fsSample{fsOf(500, 300, 0, 0)})
	if o := m.Observe(now.Add(30*time.Second), []fsSample{fsOf(500, 10, 0, 0)}); !o.Sweep || !o.Tripped {
		t.Fatalf("trip edge must sweep: %+v", o)
	}
}

func TestPressureMonitor_WarnWithinSampleGapNeverCountsAsRecovery(t *testing.T) {
	// 500 GiB disk, 13% free = healthy, 9% = band. After a trip: 13% at 30 s,
	// 9% at 31 s, 13% at 36 s must not release the hold.
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	h := []fsSample{fsOf(500, 65, 0, 0)}
	band := []fsSample{fsOf(500, 45, 0, 0)}
	m.Observe(now, []fsSample{fsOf(500, 20, 0, 0)})
	steps := []struct {
		at time.Duration
		s  []fsSample
	}{{30 * time.Second, h}, {31 * time.Second, band}, {36 * time.Second, h}}
	for _, st := range steps {
		if o := m.Observe(now.Add(st.at), st.s); !o.Tripped {
			t.Fatalf("hold released at +%v", st.at)
		}
	}
	if o := m.Observe(now.Add(66*time.Second), h); o.Tripped || o.Edge != pressureEdgeRecover {
		t.Fatalf("two spaced healthy samples must release: %+v", o)
	}
}

func TestPressureMonitor_WarnInsideGapSweepsImmediately(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := newPressureMonitor()
	m.Observe(now, []fsSample{fsOf(500, 300, 0, 0)})
	o := m.Observe(now.Add(time.Second), []fsSample{fsOf(500, 70, 0, 0)}) // 14%: warn
	if !o.Sweep || o.Level != pressureWarn {
		t.Fatalf("warn one second after a healthy sample must sweep: %+v", o)
	}
}

// disk_min_free_pct moves the trip level and keeps the default 7/4 point gaps
// for warn and recovery.
func TestThresholdsForMinFree(t *testing.T) {
	if got := thresholdsForMinFree(0); got != defaultPressureThresholds {
		t.Fatalf("unset -> %+v", got)
	}
	if got := thresholdsForMinFree(DefaultDiskMinFreePct); got != defaultPressureThresholds {
		t.Fatalf("default value must equal the built-in thresholds, got %+v", got)
	}
	th := thresholdsForMinFree(15)
	if th.tripFree != 15 || th.warnFree != 22 || th.recoverFree != 19 {
		t.Fatalf("15%% -> %+v", th)
	}
	// 1000 GiB volume, 18% free: ok at the default (trip 8), warn at trip 15
	// (warn 22), and tripped at trip 20.
	s := fsOf(1000, 180, 0, 0)
	if lvl, _ := classifyFSWith(s, defaultPressureThresholds); lvl != pressureOK {
		t.Fatalf("default: %v", lvl)
	}
	if lvl, _ := classifyFSWith(s, thresholdsForMinFree(15)); lvl != pressureWarn {
		t.Fatalf("trip 15: %v", lvl)
	}
	if lvl, _ := classifyFSWith(s, thresholdsForMinFree(20)); lvl != pressureTrip {
		t.Fatalf("trip 20: %v", lvl)
	}
	if recoveredFSWith(fsOf(1000, 230, 0, 0), thresholdsForMinFree(20)) {
		t.Fatal("23% must not recover a trip-20 breaker (needs 24%)")
	}
	if !recoveredFSWith(fsOf(1000, 250, 0, 0), thresholdsForMinFree(20)) {
		t.Fatal("25% should recover a trip-20 breaker")
	}
}

func TestBreakerStateReportsLimitingMount(t *testing.T) {
	m := newPressureMonitor()
	now := time.Unix(1_700_000_000, 0)
	ok := fsSample{Path: "/a", Total: 500 * gib, Avail: 300 * gib, Files: 1000, FilesFree: 900}
	low := fsSample{Path: "/b", Total: 500 * gib, Avail: 10 * gib, Files: 1000, FilesFree: 900}

	m.Observe(now, []fsSample{ok, ok})
	if lvl, mount := m.breakerState(); lvl != "ok" || mount != "" {
		t.Fatalf("healthy: %s %q", lvl, mount)
	}
	m.Observe(now.Add(time.Minute), []fsSample{ok, low})
	if lvl, mount := m.breakerState(); lvl != "trip" || mount != "/b" {
		t.Fatalf("tripped: %s %q", lvl, mount)
	}
	// Recovery window: the hold lasts two healthy samples and the mount that
	// tripped it stays named until the hold lifts.
	t1 := now.Add(2 * time.Minute)
	m.Observe(t1, []fsSample{ok, ok})
	if lvl, mount := m.breakerState(); lvl != "trip" || mount != "/b" {
		t.Fatalf("first healthy sample: %s %q, want trip /b", lvl, mount)
	}
	m.Observe(t1.Add(pressureMinSampleGap), []fsSample{ok, ok})
	if lvl, mount := m.breakerState(); lvl != "ok" || mount != "" {
		t.Fatalf("recovered: %s %q, want ok and empty", lvl, mount)
	}
	// A second hold with distinct mounts: a mount that meets the recovery
	// threshold while still warning must not take over the name of the mount
	// that tripped the hold.
	m2 := newPressureMonitor()
	trip := fsSample{Path: "/trip", Total: 500 * gib, Avail: 10 * gib, Files: 1000, FilesFree: 900}
	back := fsSample{Path: "/trip", Total: 500 * gib, Avail: 300 * gib, Files: 1000, FilesFree: 900}
	warnRecovered := fsSample{Path: "/other", Total: 500 * gib, Avail: 70 * gib, Files: 1000, FilesFree: 900} // 14%: warn, but >= 12% recovery
	n := now.Add(10 * time.Minute)
	m2.Observe(n, []fsSample{trip, ok})
	m2.Observe(n.Add(time.Minute), []fsSample{back, warnRecovered})
	if lvl, mount := m2.breakerState(); lvl != "trip" || mount != "/trip" {
		t.Fatalf("warning-level recovery sample: %s %q, want trip /trip", lvl, mount)
	}
	m2.Observe(n.Add(2*time.Minute), []fsSample{back, warnRecovered})
	if lvl, mount := m2.breakerState(); lvl != "warn" || mount != "/other" {
		t.Fatalf("after recovery: %s %q, want warn /other (hold lifted, its own warning remains)", lvl, mount)
	}
	var nilMonitor *pressureMonitor
	if lvl, mount := nilMonitor.breakerState(); lvl != "ok" || mount != "" {
		t.Fatalf("nil monitor: %s %q", lvl, mount)
	}
}

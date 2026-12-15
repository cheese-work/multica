//go:build linux

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Real-path proof for the disk-pressure breaker (CHE-12901 PR 2). The
// scenarios read genuine statfs numbers from a volume the test really fills,
// so they need a small filesystem the caller mounts; they skip otherwise.
// scripts/test-disk-pressure.sh mounts both volumes in a private mount
// namespace (no root needed) and runs them:
//
//	MULTICA_PRESSURE_BYTES_VOLUME  tmpfs, size=8g
//	MULTICA_PRESSURE_INODE_VOLUME  tmpfs, size=30g, nr_inodes=1000

func realVolume(t *testing.T, env string) string {
	t.Helper()
	dir := os.Getenv(env)
	if dir == "" {
		t.Skipf("%s not set; run scripts/test-disk-pressure.sh", env)
	}
	return dir
}

func fallocateFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		t.Fatalf("fallocate %d bytes: %v", size, err)
	}
}

type realScenario struct {
	dir  string
	warn func() // leaves the volume in the warn band
	trip func() // leaves it below the trip threshold
	free func() // returns every byte and inode
}

func runRealScenario(t *testing.T, s realScenario) {
	probe := func() []fsSample { return probeFilesystems([]string{s.dir}) }
	now := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	startDaemon := func() (*pressureClaimFixture, func()) {
		return newPressureClaimFixture(t, probe, now.Now)
	}
	sample := func() fsSample {
		got := probe()
		if len(got) != 1 {
			t.Fatalf("probe returned %d samples", len(got))
		}
		return got[0]
	}
	assertClaims := func(f *pressureClaimFixture, wantHeld bool, label string) {
		t.Helper()
		start := f.count()
		admissionWaitFor(t, label, func() bool { return f.count() >= start+4 })
		for i, held := range f.since(start + 1) {
			if held != wantHeld {
				t.Fatalf("%s: claim %d held=%v, want %v", label, i, held, wantHeld)
			}
		}
	}

	t.Logf("empty volume: total=%d avail=%d files=%d free=%d", sample().Total, sample().Avail, sample().Files, sample().FilesFree)
	// An 8 GiB volume is under the fixed 20 GiB warning from the start: it
	// claims (warn never holds) but must not begin tripped.
	if lvl, why := classifyFS(sample()); lvl > pressureWarn {
		t.Fatalf("fresh volume is %v (%s); the harness volume is mis-sized", lvl, why)
	}

	// 1. Healthy: issue claims flow.
	f, stop := startDaemon()
	assertClaims(f, false, "healthy volume")

	// 2. Warn band: still claiming.
	s.warn()
	if lvl, _ := classifyFS(sample()); lvl != pressureWarn {
		stop()
		t.Fatalf("warn fill produced level %v: %+v", lvl, sample())
	}
	now.Advance(pressureProbeInterval)
	f.d.checkDiskPressure(context.Background())
	if f.d.pressure.Tripped() {
		stop()
		t.Fatal("warn band must not hold claims")
	}
	assertClaims(f, false, "warn band")

	// 3. Trip: zero issue claims while the volume stays full.
	s.trip()
	if lvl, _ := classifyFS(sample()); lvl != pressureTrip {
		stop()
		t.Fatalf("trip fill produced level %v: %+v", lvl, sample())
	}
	now.Advance(pressureProbeInterval)
	f.d.checkDiskPressure(context.Background())
	if !f.d.pressure.Tripped() {
		stop()
		t.Fatal("full volume did not trip")
	}
	assertClaims(f, true, "tripped")
	if !f.d.heartbeatRequest("rt-1").DiskPressure {
		stop()
		t.Fatal("heartbeat does not report disk_pressure")
	}

	// 4. Daemon restart while still full: the new process holds from claim one.
	stop()
	f2, stop2 := startDaemon()
	assertClaims(f2, true, "restart while full")
	stop2()

	// 5. Space freed while the daemon is down: a fresh daemon claims at once.
	s.free()
	// The 8 GiB volume stays in the 20 GiB warning band when empty; it must be
	// out of trip and fully recovered.
	if lvl, _ := classifyFS(sample()); lvl >= pressureTrip || !recoveredFS(sample()) {
		t.Fatalf("volume still %v after free: %+v", lvl, sample())
	}
	f3, stop3 := startDaemon()
	assertClaims(f3, false, "restart after free")
	stop3()

	// 6. Automatic recovery in a running daemon: trip, free, two healthy samples.
	s.trip()
	f4, stop4 := startDaemon()
	defer stop4()
	assertClaims(f4, true, "tripped again")
	s.free()
	for i := 0; i < pressureRecoverSamples; i++ {
		now.Advance(pressureProbeInterval)
		f4.d.checkDiskPressure(context.Background())
	}
	if f4.d.pressure.Tripped() {
		t.Fatal("daemon did not recover after space was freed")
	}
	assertClaims(f4, false, "recovered")
}

func TestDiskPressureRealVolume_Bytes(t *testing.T) {
	dir := realVolume(t, "MULTICA_PRESSURE_BYTES_VOLUME")
	const mib = int64(1) << 20
	big := filepath.Join(dir, "ballast")
	runRealScenario(t, realScenario{
		dir: dir,
		// 8 GiB volume: always in the 20 GiB warning band, trip below 2 GiB free.
		warn: func() { fallocateFile(t, big, 5500*mib) }, // ~2.6 GiB free
		trip: func() { fallocateFile(t, big, 6400*mib) }, // ~1.75 GiB free
		free: func() {
			if err := os.Remove(big); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		},
	})
}

func TestDiskPressureRealVolume_Inodes(t *testing.T) {
	dir := realVolume(t, "MULTICA_PRESSURE_INODE_VOLUME")
	ballast := filepath.Join(dir, "many")
	created := 0
	fill := func(n int) {
		if err := os.MkdirAll(ballast, 0o700); err != nil {
			t.Fatal(err)
		}
		for ; created < n; created++ {
			if err := os.WriteFile(filepath.Join(ballast, fmt.Sprintf("f%04d", created)), nil, 0o600); err != nil {
				t.Fatalf("create file %d: %v", created, err)
			}
		}
	}
	runRealScenario(t, realScenario{
		dir: dir,
		// 1000 inodes: warn below 100 free, trip below 50 free.
		warn: func() { fill(910) },
		trip: func() { fill(960) },
		free: func() {
			if err := os.RemoveAll(ballast); err != nil {
				t.Fatal(err)
			}
			created = 0
		},
	})
}

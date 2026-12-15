package daemon

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

// Disk-pressure circuit breaker (CHE-12901 PR 2).
//
// A host that claims issue tasks into a full disk fails every one of them with
// ENOSPC and leaves half-built workspaces behind. The breaker probes the
// filesystems the daemon writes to and works at two levels:
//
//   - warn: free space (under 15%, or under 20 GiB) or free inodes (under 10%) are getting low. The daemon starts an
//     immediate Tier-0 sweep (regenerable artifacts and sandbox HOME caches of
//     inactive tasks, then the quota GC pass) instead of waiting for the GC
//     ticker. Claims continue.
//   - trip: the daemon stops claiming issue tasks. Chat claims, heartbeats,
//     terminal reports and GC keep running. The heartbeat reports
//     disk_pressure=true.
//
// A trip lifts after pressureRecoverSamples consecutive healthy samples, which
// needs more headroom than the trip threshold, so a volume hovering at the
// boundary does not flap. Alerts fire on the ok->trip and trip->ok edges only.
// The state is derived from live statfs readings, not stored: a restarted
// daemon whose first sample is not fully recovered starts held and must prove
// recovery the same way.

type pressureLevel int

const (
	pressureOK pressureLevel = iota
	pressureWarn
	pressureTrip
)

func (l pressureLevel) String() string {
	switch l {
	case pressureWarn:
		return "warn"
	case pressureTrip:
		return "trip"
	}
	return "ok"
}

const (
	pressureProbeInterval = 30 * time.Second
	// pressureMinSampleGap keeps claim-time probes, which can land
	// milliseconds apart, from counting as separate healthy samples. A trip is
	// never delayed by it.
	pressureMinSampleGap = 5 * time.Second
	// pressureSweepCooldown spaces repeated sweeps while pressure persists.
	pressureSweepCooldown = 10 * time.Minute
	// pressureRecoverSamples is the number of consecutive healthy samples that
	// lifts a trip.
	pressureRecoverSamples = 2

	pressureEdgeTrip    = "tripped"
	pressureEdgeRecover = "recovered"

	warnFreePercent      = 15.0
	warnFreeInodePercent = 10.0
	tripFreePercent      = 8.0
	tripFreeInodePercent = 5.0
	// Recovery needs clear headroom over the trip thresholds.
	recoverFreePercent      = 12.0
	recoverFreeInodePercent = 8.0

	tripBytesMin = 2 * gibBytes
	tripBytesMax = 10 * gibBytes
	// warnBytesFloor is the fixed 20 GiB warning, independent of the trip clamp.
	warnBytesFloor = 20 * gibBytes
	gibBytes       = uint64(1) << 30
	recoverFactor  = 1.5 // recovered free bytes >= trip bytes x 1.5
)

// pressureThresholds holds the free-space percentages the breaker compares
// against. Inode percentages and the byte floors are fixed.
type pressureThresholds struct {
	warnFree, tripFree, recoverFree float64
}

// defaultPressureThresholds are the 15/8/12 percent defaults.
var defaultPressureThresholds = pressureThresholds{
	warnFree: warnFreePercent, tripFree: tripFreePercent, recoverFree: recoverFreePercent,
}

// thresholdsForMinFree derives all three levels from the one operator knob,
// disk_min_free_pct (the trip level), keeping the default 7- and 4-point gaps.
// A zero or out-of-range value falls back to the defaults.
func thresholdsForMinFree(minFreePct float64) pressureThresholds {
	if minFreePct < minDiskMinFreePct || minFreePct > maxDiskMinFreePct {
		return defaultPressureThresholds
	}
	return pressureThresholds{
		tripFree:    minFreePct,
		warnFree:    minFreePct + (warnFreePercent - tripFreePercent),
		recoverFree: minFreePct + (recoverFreePercent - tripFreePercent),
	}
}

// fsSample is one statfs reading. Files == 0 means the filesystem does not
// report inodes (btrfs, some network mounts), so inode checks are skipped.
type fsSample struct {
	Path      string
	Total     uint64 // bytes
	Avail     uint64 // bytes available to the daemon's user
	Files     uint64
	FilesFree uint64
	Err       error
}

// tripBytes is the absolute trip floor: 10 GiB, scaled down to a tenth of the
// volume on small volumes but never below 2 GiB.
func tripBytes(total uint64) uint64 {
	b := total / 10
	if b < tripBytesMin {
		b = tripBytesMin
	}
	if b > tripBytesMax {
		b = tripBytesMax
	}
	return b
}

func pct(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return 100 * float64(part) / float64(whole)
}

// classifyFS returns the level of one reading and why it is not ok.
func classifyFS(s fsSample) (pressureLevel, string) {
	return classifyFSWith(s, defaultPressureThresholds)
}

func classifyFSWith(s fsSample, th pressureThresholds) (pressureLevel, string) {
	if s.Err != nil {
		return pressureTrip, fmt.Sprintf("%s: probe failed: %v", s.Path, s.Err)
	}
	if s.Total == 0 {
		return pressureTrip, fmt.Sprintf("%s: probe reported zero size", s.Path)
	}
	free := pct(s.Avail, s.Total)
	inodes := -1.0
	if s.Files > 0 {
		inodes = pct(s.FilesFree, s.Files)
	}
	switch {
	case free < th.tripFree || s.Avail < tripBytes(s.Total):
		return pressureTrip, fmt.Sprintf("%s: %.1f%% free (%d MiB)", s.Path, free, s.Avail>>20)
	case inodes >= 0 && inodes < tripFreeInodePercent:
		return pressureTrip, fmt.Sprintf("%s: %.1f%% inodes free", s.Path, inodes)
	case free < th.warnFree || s.Avail < warnBytesFloor:
		return pressureWarn, fmt.Sprintf("%s: %.1f%% free (%d MiB)", s.Path, free, s.Avail>>20)
	case inodes >= 0 && inodes < warnFreeInodePercent:
		return pressureWarn, fmt.Sprintf("%s: %.1f%% inodes free", s.Path, inodes)
	}
	return pressureOK, ""
}

// recoveredFS reports whether a reading has the headroom that lifts a trip.
func recoveredFS(s fsSample) bool {
	return recoveredFSWith(s, defaultPressureThresholds)
}

func recoveredFSWith(s fsSample, th pressureThresholds) bool {
	if s.Err != nil || s.Total == 0 {
		return false
	}
	if pct(s.Avail, s.Total) < th.recoverFree {
		return false
	}
	if float64(s.Avail) < recoverFactor*float64(tripBytes(s.Total)) {
		return false
	}
	if s.Files > 0 && pct(s.FilesFree, s.Files) < recoverFreeInodePercent {
		return false
	}
	return true
}

// pressureObservation is the monitor's verdict for one Observe call.
type pressureObservation struct {
	Level   pressureLevel
	Tripped bool
	// Edge is pressureEdgeTrip or pressureEdgeRecover on the call that flipped
	// the hold, empty otherwise.
	Edge string
	// Sweep asks the caller to run the Tier-0 sweep now.
	Sweep   bool
	Reasons []string
}

// pressureMonitor is the hysteresis state machine. It owns no I/O.
type pressureMonitor struct {
	mu        sync.Mutex
	started   bool
	tripped   bool
	healthy   int
	level     pressureLevel
	lastObs   time.Time
	lastSweep time.Time
	reasons   []string
	// limiting is the mount that sets the current level (worst sample).
	limiting string
	th       pressureThresholds
}

func newPressureMonitor() *pressureMonitor {
	return &pressureMonitor{th: defaultPressureThresholds}
}

// newPressureMonitorWithMinFree builds a monitor whose trip level is
// minFreePct percent free (disk_min_free_pct).
func newPressureMonitorWithMinFree(minFreePct float64) *pressureMonitor {
	return &pressureMonitor{th: thresholdsForMinFree(minFreePct)}
}

// breakerState reports the level name and the mount limiting it, for the
// hygiene status block. Safe on a nil monitor.
func (m *pressureMonitor) breakerState() (level, limitingMount string) {
	if m == nil {
		return pressureOK.String(), ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.level.String(), m.limiting
}

// Tripped reports whether issue claims are held. Safe on a nil monitor.
func (m *pressureMonitor) Tripped() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tripped
}

func (m *pressureMonitor) snapshot() pressureObservation {
	return pressureObservation{Level: m.level, Tripped: m.tripped, Reasons: m.reasons}
}

// Observe folds one probe of every watched mount into the state.
//
// Only a healthy reading is throttled: it counts toward recovery when at least
// pressureMinSampleGap has passed since the last counted reading, so claim-time
// probes milliseconds apart cannot fake two samples. Every unhealthy reading,
// warning or trip, is acted on at once and resets the recovery streak.
func (m *pressureMonitor) Observe(now time.Time, samples []fsSample) pressureObservation {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(samples) == 0 {
		// Nothing to watch (unsupported platform): never hold claims.
		return m.snapshot()
	}
	th := m.th
	if th == (pressureThresholds{}) {
		th = defaultPressureThresholds
	}
	worst := pressureOK
	allRecovered := true
	var reasons []string
	// badMount names the worst mount that is tripped or short of recovery;
	// warnMount a mount that only warns. A mount that has met the recovery
	// threshold but still warns (14% free, say) must not take over the name
	// of the mount that tripped a hold that is still in force.
	badMount, warnMount := "", ""
	badLvl := pressureOK
	for _, s := range samples {
		lvl, why := classifyFSWith(s, th)
		if lvl > worst {
			worst = lvl
		}
		if lvl != pressureOK {
			reasons = append(reasons, why)
		}
		if !recoveredFSWith(s, th) {
			allRecovered = false
		}
		if lvl == pressureTrip || !recoveredFSWith(s, th) {
			if badMount == "" || lvl > badLvl {
				badMount, badLvl = s.Path, lvl
			}
		} else if lvl == pressureWarn && warnMount == "" {
			warnMount = s.Path
		}
	}
	limiting := badMount
	if limiting == "" {
		limiting = warnMount
	}
	unhealthy := worst == pressureTrip || !allRecovered

	edge := ""
	switch {
	case !m.started:
		if worst == pressureTrip {
			edge = pressureEdgeTrip
		}
		m.tripped = unhealthy
		m.healthy = 0
		m.lastObs = now
	case !m.tripped:
		if worst == pressureTrip {
			m.tripped = true
			m.healthy = 0
			m.lastObs = now
			edge = pressureEdgeTrip
		}
	case unhealthy:
		m.healthy = 0
		m.lastObs = now
	case now.Sub(m.lastObs) >= pressureMinSampleGap:
		m.lastObs = now
		m.healthy++
		if m.healthy >= pressureRecoverSamples {
			m.tripped = false
			m.healthy = 0
			edge = pressureEdgeRecover
		}
	}
	m.started = true

	prev := m.level
	level := worst
	if m.tripped {
		level = pressureTrip
	}
	m.level = level
	m.reasons = reasons
	// While claims are held, keep naming the mount that tripped through the
	// healthy recovery samples; clear it only once the hold lifts.
	if badMount == "" && m.tripped && m.limiting != "" {
		limiting = m.limiting
	}
	if !m.tripped && level == pressureOK {
		limiting = ""
	}
	m.limiting = limiting

	sweep := false
	if level >= pressureWarn && (level > prev || now.Sub(m.lastSweep) >= pressureSweepCooldown) {
		sweep = true
		m.lastSweep = now
	}
	return pressureObservation{Level: level, Tripped: m.tripped, Edge: edge, Sweep: sweep, Reasons: reasons}
}

// pressurePaths lists the directories whose filesystems the daemon writes to:
// workspaces, per-task temp, the user home (agent caches) and the profile dir
// (daemon log, config). Paths that do not exist yet resolve to their nearest
// existing parent when probed.
func (d *Daemon) pressurePaths() []string {
	var paths []string
	if d.cfg.WorkspacesRoot != "" {
		paths = append(paths, d.cfg.WorkspacesRoot)
	}
	if base, _, err := taskTempBaseDir(); err == nil && base != "" {
		paths = append(paths, base)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths, home)
	}
	if dir, err := cli.ProfileDir(d.cfg.Profile); err == nil && dir != "" {
		paths = append(paths, dir)
	}
	return paths
}

// probePressure reads every watched filesystem once.
func (d *Daemon) probePressure() []fsSample {
	if d.pressureProbe != nil {
		return d.pressureProbe()
	}
	return probeFilesystems(d.pressurePaths())
}

// checkDiskPressure probes, folds the reading into the monitor, logs the
// ok<->trip edges once and starts the Tier-0 sweep when asked. It reports
// whether issue claims are held. Safe to call from any goroutine.
func (d *Daemon) checkDiskPressure(ctx context.Context) bool {
	if d.pressure == nil {
		return false
	}
	now := time.Now()
	if d.pressureNow != nil {
		now = d.pressureNow()
	}
	obs := d.pressure.Observe(now, d.probePressure())
	switch obs.Edge {
	case pressureEdgeTrip:
		d.logger.Error("disk pressure: holding new issue claims", "reasons", obs.Reasons)
	case pressureEdgeRecover:
		d.logger.Warn("disk pressure: recovered, resuming issue claims")
		d.resumeDeferredRepoSyncs()
	}
	if obs.Sweep {
		d.requestPressureSweep(ctx, obs.Level)
	}
	return obs.Tripped
}

// deferRepoSyncWhileHeld parks a background repo sync while the breaker holds
// claims. It reports whether the sync was deferred.
func (d *Daemon) deferRepoSyncWhileHeld(ctx context.Context, workspaceID string, repos []RepoData) bool {
	if !d.checkDiskPressure(ctx) {
		return false
	}
	d.deferredSyncMu.Lock()
	if d.deferredSyncs == nil {
		d.deferredSyncs = map[string][]RepoData{}
	}
	// Background syncs carry partial lists (the repos one task registered), so
	// merge by URL rather than keeping only the newest list.
	d.deferredSyncs[workspaceID] = mergeRepoData(d.deferredSyncs[workspaceID], repos)
	d.deferredSyncMu.Unlock()
	d.logger.Info("disk pressure: deferring background repo sync", "workspace_id", workspaceID, "repos", len(repos))
	return true
}

// mergeRepoData returns have plus every repo of add whose URL is not in have;
// a repo present in both takes add's copy.
func mergeRepoData(have, add []RepoData) []RepoData {
	out := make([]RepoData, 0, len(have)+len(add))
	idx := map[string]int{}
	for _, r := range append(append([]RepoData(nil), have...), add...) {
		if i, ok := idx[r.URL]; ok {
			out[i] = r
			continue
		}
		idx[r.URL] = len(out)
		out = append(out, r)
	}
	return out
}

// resumeDeferredRepoSyncs replays the syncs parked while the breaker held.
func (d *Daemon) resumeDeferredRepoSyncs() {
	d.deferredSyncMu.Lock()
	pending := d.deferredSyncs
	d.deferredSyncs = nil
	d.deferredSyncMu.Unlock()
	for id, repos := range pending {
		d.bgSyncs.Add(1)
		go func(id string, repos []RepoData) {
			defer d.bgSyncs.Done()
			d.syncWorkspaceRepos(id, repos)
		}(id, repos)
	}
}

// diskPressureLoop keeps the monitor fresh while the daemon is idle.
func (d *Daemon) diskPressureLoop(ctx context.Context) {
	d.checkDiskPressure(ctx)
	ticker := time.NewTicker(pressureProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.checkDiskPressure(ctx)
		}
	}
}

// requestPressureSweep runs the Tier-0 sweep in the background, at most one at
// a time. It honours the operator's GC switch: a daemon with GC disabled never
// deletes on its own.
func (d *Daemon) requestPressureSweep(ctx context.Context, level pressureLevel) {
	if !d.cfg.GCEnabled || !d.pressureSweeping.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer d.pressureSweeping.Store(false)
		freed := d.runPressureSweep(ctx)
		d.logger.Info("disk pressure: Tier-0 sweep finished", "level", level.String(), "bytes_reclaimed", freed)
	}()
}

// runPressureSweep reclaims regenerable artifacts, sandbox HOME caches
// included, from every inactive task, oldest first, then runs the regular GC
// cycle so the quota tiers apply. Running tasks, active environments and
// unowned directories are skipped by the same checks the quota GC uses.
func (d *Daemon) runPressureSweep(ctx context.Context) int64 {
	root := d.cfg.WorkspacesRoot
	var freed int64
	d.gcMu.Lock()
	if d.gcMayRun(ctx, "pressure-tier0") {
		rc := newGCRunContext(false, 0, nil)
		cands := d.collectQuotaCandidates(ctx, root, rc)
		sort.Slice(cands, func(i, j int) bool {
			if !cands[i].idleAt.Equal(cands[j].idleAt) {
				return cands[i].idleAt.Before(cands[j].idleAt)
			}
			return cands[i].taskDir < cands[j].taskDir
		})
		matcher := newArtifactMatcher(nil, execenv.ManagedReclaimableArtifactSubpaths())
		for _, c := range cands {
			if ctx.Err() != nil {
				break
			}
			freed += d.evictQuotaArtifacts(ctx, c.taskDir, matcher, rc, nil)
		}
	}
	d.gcMu.Unlock()
	if ctx.Err() == nil {
		d.runGC(ctx)
	}
	return freed
}

// issueClaimsHeld is used by the claim path: it refreshes the reading and
// reports whether issue claims must be held.
func (d *Daemon) issueClaimsHeld(ctx context.Context) bool {
	return d.checkDiskPressure(ctx)
}

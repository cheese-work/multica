package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Portable host hygiene (CHE-12901 PR 3).
//
// Four knobs decide whether a host keeps its disk healthy: sandbox_mode,
// gc_max_bytes, gc_completed_task_ttl and disk_min_free_pct. Each resolves as
// env > profile config.json > built-in safe default, and the winning source is
// tagged so `multica daemon status --output json` shows, per host, where every
// value came from. A new host needs no systemd drop-in: the same config.json
// (or none) gives the same behavior, and drift is a single JSON diff.

// HygieneSource names the layer a hygiene value came from.
type HygieneSource string

const (
	HygieneSourceEnv     HygieneSource = "env"
	HygieneSourceConfig  HygieneSource = "config"
	HygieneSourceDefault HygieneSource = "default"
)

// DefaultDiskMinFreePct is the free-space percentage below which the
// disk-pressure breaker trips (see pressure.go).
const DefaultDiskMinFreePct = 8.0

const (
	// Bounds for disk_min_free_pct. Warn sits 7 points above the trip value and
	// recovery 4 above it (the 15/8/12 shape of the defaults), so the upper
	// bound keeps warn below 100%.
	minDiskMinFreePct = 1.0
	maxDiskMinFreePct = 40.0

	hygieneEnvSandboxMode = "MULTICA_SANDBOX_MODE"
	hygieneEnvGCMaxBytes  = "MULTICA_GC_MAX_BYTES"
	hygieneEnvGCTTL       = "MULTICA_GC_COMPLETED_TASK_TTL"
	hygieneEnvDiskMinFree = "MULTICA_DISK_MIN_FREE_PCT"
)

// HygieneSetting is one effective value and where it came from. Value is the
// canonical text form so two hosts compare with a plain string diff.
type HygieneSetting struct {
	Value  string        `json:"value"`
	Source HygieneSource `json:"source"`
}

// HygieneSettings is the resolved portable configuration.
type HygieneSettings struct {
	SandboxMode        HygieneSetting `json:"sandbox_mode"`
	GCMaxBytes         HygieneSetting `json:"gc_max_bytes"`
	GCCompletedTaskTTL HygieneSetting `json:"gc_completed_task_ttl"`
	DiskMinFreePct     HygieneSetting `json:"disk_min_free_pct"`
}

type hygieneResolved struct {
	Settings           HygieneSettings
	SandboxMode        sandbox.Mode
	GCMaxBytes         int64
	GCCompletedTaskTTL time.Duration
	DiskMinFreePct     float64
}

func parseDiskMinFreePct(raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid percentage %q", raw)
	}
	return checkDiskMinFreePct(v)
}

func checkDiskMinFreePct(v float64) (float64, error) {
	if v != v || v < minDiskMinFreePct || v > maxDiskMinFreePct {
		return 0, fmt.Errorf("must be between %g and %g (got %g)", minDiskMinFreePct, maxDiskMinFreePct, v)
	}
	return v, nil
}

func parseHygieneTTL(raw string) (time.Duration, error) {
	d, err := parseFlexDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("must be >= 0 (got %s)", raw)
	}
	return d, nil
}

func parseHygieneBytes(raw string) (int64, error) {
	n, err := ParseByteSize(raw)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("must be >= 0 (got %s)", raw)
	}
	return n, nil
}

func formatPct(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// ValidateHygieneConfigValue checks a config.json hygiene value at write time
// (`multica config set`) with the same parsers the daemon uses at load time,
// and returns the normalized form to store. An empty value clears the key.
func ValidateHygieneConfigValue(key, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	switch key {
	case "sandbox_mode":
		m, err := sandbox.ParseMode(value)
		if err != nil {
			return "", err
		}
		return string(m), nil
	case "gc_max_bytes":
		if _, err := parseHygieneBytes(value); err != nil {
			return "", fmt.Errorf("gc_max_bytes: %w", err)
		}
		return value, nil
	case "gc_completed_task_ttl":
		if _, err := parseHygieneTTL(value); err != nil {
			return "", fmt.Errorf("gc_completed_task_ttl: %w", err)
		}
		return value, nil
	case "disk_min_free_pct":
		v, err := parseDiskMinFreePct(value)
		if err != nil {
			return "", fmt.Errorf("disk_min_free_pct: %w", err)
		}
		return formatPct(v), nil
	}
	return "", fmt.Errorf("%q is not a hygiene key", key)
}

// pick returns the first non-blank source: env, then config.json. The config
// field is read (and its JSON type checked) only when env does not decide, so
// a malformed value shadowed by env cannot affect startup.
func pick(envVal string, cfgVal *cli.HygieneValue) (raw string, src HygieneSource, err error) {
	if v := strings.TrimSpace(envVal); v != "" {
		return v, HygieneSourceEnv, nil
	}
	text, set, err := cfgVal.Text()
	if err != nil {
		return "", HygieneSourceConfig, err
	}
	if set {
		return text, HygieneSourceConfig, nil
	}
	return "", HygieneSourceDefault, nil
}

func hygieneErr(envKey, cfgKey string, src HygieneSource, err error) error {
	if src == HygieneSourceEnv {
		return fmt.Errorf("%s: %w", envKey, err)
	}
	return fmt.Errorf("config.json %s: %w", cfgKey, err)
}

// resolveHygiene applies env > config.json > default to every hygiene knob.
// Only the winning source is parsed, so a stale config.json value shadowed by
// env cannot stop the daemon from starting.
func resolveHygiene(getenv func(string) string, cc cli.CLIConfig) (hygieneResolved, error) {
	var r hygieneResolved

	raw, src, err := pick(getenv(hygieneEnvSandboxMode), cc.SandboxMode)
	if err != nil {
		return r, hygieneErr(hygieneEnvSandboxMode, "sandbox_mode", src, err)
	}
	mode, err := sandbox.ParseMode(raw)
	if err != nil {
		return r, hygieneErr(hygieneEnvSandboxMode, "sandbox_mode", src, err)
	}
	r.SandboxMode = mode
	r.Settings.SandboxMode = HygieneSetting{Value: string(mode), Source: src}

	r.GCMaxBytes = DefaultGCMaxBytes
	raw, src, err = pick(getenv(hygieneEnvGCMaxBytes), cc.GCMaxBytes)
	if err != nil {
		return r, hygieneErr(hygieneEnvGCMaxBytes, "gc_max_bytes", src, err)
	}
	if src != HygieneSourceDefault {
		if r.GCMaxBytes, err = parseHygieneBytes(raw); err != nil {
			return r, hygieneErr(hygieneEnvGCMaxBytes, "gc_max_bytes", src, err)
		}
	}
	r.Settings.GCMaxBytes = HygieneSetting{Value: strconv.FormatInt(r.GCMaxBytes, 10), Source: src}

	r.GCCompletedTaskTTL = DefaultGCCompletedTaskTTL
	raw, src, err = pick(getenv(hygieneEnvGCTTL), cc.GCCompletedTaskTTL)
	if err != nil {
		return r, hygieneErr(hygieneEnvGCTTL, "gc_completed_task_ttl", src, err)
	}
	if src != HygieneSourceDefault {
		if r.GCCompletedTaskTTL, err = parseHygieneTTL(raw); err != nil {
			return r, hygieneErr(hygieneEnvGCTTL, "gc_completed_task_ttl", src, err)
		}
	}
	r.Settings.GCCompletedTaskTTL = HygieneSetting{Value: r.GCCompletedTaskTTL.String(), Source: src}

	r.DiskMinFreePct = DefaultDiskMinFreePct
	raw, src, err = pick(getenv(hygieneEnvDiskMinFree), cc.DiskMinFreePct)
	if err != nil {
		return r, hygieneErr(hygieneEnvDiskMinFree, "disk_min_free_pct", src, err)
	}
	if src != HygieneSourceDefault {
		if r.DiskMinFreePct, err = parseDiskMinFreePct(raw); err != nil {
			return r, hygieneErr(hygieneEnvDiskMinFree, "disk_min_free_pct", src, err)
		}
	}
	r.Settings.DiskMinFreePct = HygieneSetting{Value: formatPct(r.DiskMinFreePct), Source: src}
	return r, nil
}

// HygieneStatus is the `hygiene` block of /health, `multica daemon status
// --output json` and the heartbeat. Field order is part of the contract.
type HygieneStatus struct {
	SandboxMode        HygieneSetting `json:"sandbox_mode"`
	GCMaxBytes         HygieneSetting `json:"gc_max_bytes"`
	GCCompletedTaskTTL HygieneSetting `json:"gc_completed_task_ttl"`
	DiskMinFreePct     HygieneSetting `json:"disk_min_free_pct"`
	// Breaker is the disk-pressure level: ok, warn or trip.
	Breaker string `json:"breaker"`
	// LimitingMount is the watched filesystem that sets the level; empty when ok.
	LimitingMount string `json:"limiting_mount"`
	// TrashFailed counts .gc-trash entries the last drain could not remove.
	TrashFailed int `json:"trash_failed"`
	// HomeCacheBytes is the disposable per-task HOME cache still on disk;
	// RetainedRoots is the number of task env roots under the workspaces root.
	// Both come from a background scan and are omitted-by-zero until ScannedAt
	// is set.
	HomeCacheBytes int64  `json:"home_cache_bytes"`
	RetainedRoots  int    `json:"retained_roots"`
	ScannedAt      string `json:"scanned_at,omitempty"`
}

// Protocol converts the status to its heartbeat wire form.
func (h HygieneStatus) Protocol() *protocol.DaemonHygiene {
	conv := func(s HygieneSetting) protocol.DaemonHygieneSetting {
		return protocol.DaemonHygieneSetting{Value: s.Value, Source: string(s.Source)}
	}
	return &protocol.DaemonHygiene{
		SandboxMode:        conv(h.SandboxMode),
		GCMaxBytes:         conv(h.GCMaxBytes),
		GCCompletedTaskTTL: conv(h.GCCompletedTaskTTL),
		DiskMinFreePct:     conv(h.DiskMinFreePct),
		Breaker:            h.Breaker,
		LimitingMount:      h.LimitingMount,
		TrashFailed:        h.TrashFailed,
		HomeCacheBytes:     h.HomeCacheBytes,
		RetainedRoots:      h.RetainedRoots,
		ScannedAt:          h.ScannedAt,
	}
}

type hygieneRuntime struct {
	Breaker        string
	LimitingMount  string
	TrashFailed    int
	HomeCacheBytes int64
	RetainedRoots  int
	ScannedAt      time.Time
}

func buildHygieneStatus(s HygieneSettings, rt hygieneRuntime) HygieneStatus {
	st := HygieneStatus{
		SandboxMode:        s.SandboxMode,
		GCMaxBytes:         s.GCMaxBytes,
		GCCompletedTaskTTL: s.GCCompletedTaskTTL,
		DiskMinFreePct:     s.DiskMinFreePct,
		Breaker:            rt.Breaker,
		LimitingMount:      rt.LimitingMount,
		TrashFailed:        rt.TrashFailed,
		HomeCacheBytes:     rt.HomeCacheBytes,
		RetainedRoots:      rt.RetainedRoots,
	}
	if !rt.ScannedAt.IsZero() {
		st.ScannedAt = rt.ScannedAt.UTC().Format(time.RFC3339)
	}
	return st
}

// hygieneScanTTL spaces the background walk of the workspaces root. The walk
// stats every file under every disposable HOME cache, so /health must never
// run it inline.
const hygieneScanTTL = 10 * time.Minute

// hygieneScan caches the last retained-roots / HOME-cache measurement.
type hygieneScan struct {
	mu       sync.Mutex
	running  bool
	at       time.Time
	roots    int
	homeSize int64
}

func (s *hygieneScan) get() (roots int, homeBytes int64, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roots, s.homeSize, s.at
}

// measureRetained counts task env roots (<root>/<workspace>/<task>) and the
// bytes of their disposable sandbox HOME caches. Dot-directories (.gc-trash,
// repo caches) are not task roots.
func measureRetained(ctx context.Context, root string) (roots int, homeBytes int64) {
	wsEntries, err := os.ReadDir(root)
	if err != nil {
		return 0, 0
	}
	for _, ws := range wsEntries {
		if ctx.Err() != nil {
			return roots, homeBytes
		}
		if !ws.IsDir() || strings.HasPrefix(ws.Name(), ".") {
			continue
		}
		tasks, err := os.ReadDir(filepath.Join(root, ws.Name()))
		if err != nil {
			continue
		}
		for _, task := range tasks {
			if !task.IsDir() || strings.HasPrefix(task.Name(), ".") {
				continue
			}
			roots++
			taskDir := filepath.Join(root, ws.Name(), task.Name())
			for _, sub := range execenv.SandboxHomeDisposableSubpaths() {
				homeBytes += lstatTreeBytes(ctx, filepath.Join(taskDir, sub))
			}
		}
	}
	return roots, homeBytes
}

// lstatTreeBytes sums regular-file sizes under dir without following links.
func lstatTreeBytes(ctx context.Context, dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if e.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if e.Type().IsRegular() {
			if info, ierr := e.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// refreshHygieneScan starts at most one background measurement when the cached
// one is older than hygieneScanTTL. It returns immediately.
func (d *Daemon) refreshHygieneScan() {
	if d == nil || d.hygieneScan == nil || d.cfg.WorkspacesRoot == "" {
		return
	}
	s := d.hygieneScan
	s.mu.Lock()
	if s.running || (!s.at.IsZero() && time.Since(s.at) < hygieneScanTTL) {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		roots, bytes := measureRetained(ctx, d.cfg.WorkspacesRoot)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.running = false
		if ctx.Err() != nil {
			return // partial walk: keep the previous reading
		}
		s.roots, s.homeSize, s.at = roots, bytes, time.Now()
	}()
}

// HygieneStatus reports the live hygiene block. Safe on a partially built
// daemon (tests): missing parts read as their zero value.
func (d *Daemon) HygieneStatus() HygieneStatus {
	d.refreshHygieneScan()
	rt := hygieneRuntime{Breaker: pressureOK.String()}
	if d.pressure != nil {
		rt.Breaker, rt.LimitingMount = d.pressure.breakerState()
	}
	if d.trash != nil {
		rt.TrashFailed = int(d.trash.lastFailed.Load())
	}
	if d.hygieneScan != nil {
		rt.RetainedRoots, rt.HomeCacheBytes, rt.ScannedAt = d.hygieneScan.get()
	}
	return buildHygieneStatus(d.cfg.Hygiene, rt)
}

package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

// LoadConfig reads the profile config.json: with no env set, config.json values
// win over defaults and carry the "config" source tag; env overrides them.
func TestLoadConfigHygienePrecedenceFromProfileConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	for _, k := range []string{hygieneEnvSandboxMode, hygieneEnvGCMaxBytes, hygieneEnvGCTTL, hygieneEnvDiskMinFree} {
		t.Setenv(k, "")
	}
	if err := cli.SaveCLIConfigForProfile(cli.CLIConfig{
		SandboxMode: "on", GCMaxBytes: "20GiB", GCCompletedTaskTTL: "7d", DiskMinFreePct: 12,
	}, "hyg"); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(Overrides{Profile: "hyg"})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.SandboxMode != "on" || cfg.GCMaxBytes != 20<<30 || cfg.GCCompletedTaskTTL != 7*24*time.Hour || cfg.DiskMinFreePct != 12 {
		t.Fatalf("effective = %v %d %v %v", cfg.SandboxMode, cfg.GCMaxBytes, cfg.GCCompletedTaskTTL, cfg.DiskMinFreePct)
	}
	for name, s := range map[string]HygieneSetting{
		"sandbox": cfg.Hygiene.SandboxMode, "bytes": cfg.Hygiene.GCMaxBytes,
		"ttl": cfg.Hygiene.GCCompletedTaskTTL, "pct": cfg.Hygiene.DiskMinFreePct,
	} {
		if s.Source != HygieneSourceConfig {
			t.Errorf("%s source = %q, want config", name, s.Source)
		}
	}

	t.Setenv(hygieneEnvSandboxMode, "audit")
	t.Setenv(hygieneEnvGCMaxBytes, "1GiB")
	cfg, err = LoadConfig(Overrides{Profile: "hyg"})
	if err != nil {
		t.Fatalf("LoadConfig with env: %v", err)
	}
	if cfg.SandboxMode != "audit" || cfg.Hygiene.SandboxMode.Source != HygieneSourceEnv ||
		cfg.GCMaxBytes != 1<<30 || cfg.Hygiene.GCMaxBytes.Source != HygieneSourceEnv ||
		cfg.Hygiene.GCCompletedTaskTTL.Source != HygieneSourceConfig {
		t.Fatalf("env override failed: %+v", cfg.Hygiene)
	}
}

func TestMeasureRetained(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string, size int) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	subs := execenv.SandboxHomeDisposableSubpaths()
	mk(filepath.Join("ws1", "task-a", subs[0], "blob"), 100) // home/.cache
	mk(filepath.Join("ws1", "task-a", subs[1], "mod"), 50)   // home/go
	mk(filepath.Join("ws1", "task-a", "workdir", "keep"), 999)
	mk(filepath.Join("ws1", "task-b", "workdir", "keep"), 1)
	mk(filepath.Join("ws2", "task-c", subs[0], "blob"), 7)
	mk(filepath.Join(".gc-trash", "x", "y"), 5) // not a task root
	mk(filepath.Join("ws1", ".hidden", "z"), 5)

	roots, bytes := measureRetained(t.Context(), root)
	if roots != 3 || bytes != 157 {
		t.Fatalf("roots=%d bytes=%d, want 3 and 157", roots, bytes)
	}
}

func TestTrashDrainRecordsFailures(t *testing.T) {
	root := t.TempDir()
	tm := newTrashManager(root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if got := tm.lastFailed.Load(); got != 0 {
		t.Fatalf("initial lastFailed = %d", got)
	}
	trash := tm.trashDir()
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(trash, gcTrashEntryPrefix+"ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	removed, failed := tm.DrainOnce(t.Context())
	if removed != 1 || failed != 0 || tm.lastFailed.Load() != 0 {
		t.Fatalf("clean drain: removed=%d failed=%d last=%d", removed, failed, tm.lastFailed.Load())
	}
	tm.lastFailed.Store(3)
	tm.DrainOnce(t.Context())
	if tm.lastFailed.Load() != 0 {
		t.Fatalf("a later clean drain must reset trash_failed, got %d", tm.lastFailed.Load())
	}
}

func TestHealthReportsHygieneBlock(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ws", "task", "home", ".cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ws", "task", "home", ".cache", "f"), make([]byte, 64), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := resolveHygiene(envMap(map[string]string{"MULTICA_SANDBOX_MODE": "on"}), cli.CLIConfig{GCMaxBytes: "1GiB"})
	if err != nil {
		t.Fatal(err)
	}
	probe := &swappableProbe{}
	probe.Set(fsOf(500, 300, 1000, 900))
	d := newPressureTestDaemon(t, probe, &fakeClock{t: time.Unix(1_700_000_000, 0)})
	d.cfg.WorkspacesRoot = root
	d.cfg.Hygiene = res.Settings
	d.checkDiskPressure(t.Context())

	get := func() map[string]any {
		rec := httptest.NewRecorder()
		d.healthHandler(time.Now()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		return raw["hygiene"].(map[string]any)
	}

	h := get()
	if h["breaker"] != "ok" || h["trash_failed"].(float64) != 0 {
		t.Fatalf("hygiene = %v", h)
	}
	if sb := h["sandbox_mode"].(map[string]any); sb["value"] != "on" || sb["source"] != "env" {
		t.Fatalf("sandbox_mode = %v", sb)
	}
	if gb := h["gc_max_bytes"].(map[string]any); gb["source"] != "config" {
		t.Fatalf("gc_max_bytes = %v", gb)
	}
	if pct := h["disk_min_free_pct"].(map[string]any); pct["value"] != "8" || pct["source"] != "default" {
		t.Fatalf("disk_min_free_pct = %v", pct)
	}
	// The scan runs in the background; poll for the first reading.
	deadline := time.Now().Add(5 * time.Second)
	for h["scanned_at"] == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		h = get()
	}
	if h["scanned_at"] == nil || h["retained_roots"].(float64) != 1 || h["home_cache_bytes"].(float64) != 64 {
		t.Fatalf("retained scan = %v", h)
	}

	// Heartbeat telemetry carries the same block.
	hb := d.HygieneStatus().Protocol()
	if hb.Breaker != "ok" || hb.SandboxMode.Source != "env" || hb.RetainedRoots != 1 {
		t.Fatalf("heartbeat hygiene = %+v", hb)
	}

	// Trip: breaker + limiting mount appear in the block.
	probe.Set(fsSample{Path: "/mnt/full", Total: 500 * gib, Avail: 10 * gib, Files: 1000, FilesFree: 900})
	d.checkDiskPressure(t.Context())
	if h = get(); h["breaker"] != "trip" || h["limiting_mount"] != "/mnt/full" {
		t.Fatalf("tripped hygiene = %v", h)
	}
}

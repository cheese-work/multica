package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
)

func cfgOf(js string) cli.CLIConfig {
	var c cli.CLIConfig
	if err := json.Unmarshal([]byte(js), &c); err != nil {
		panic(err)
	}
	return c
}

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// Precedence table (CHE-12917): env > config.json > built-in default, with a
// source tag per knob. Every knob is exercised with env only, config only,
// both and neither.
func TestResolveHygienePrecedence(t *testing.T) {
	type want struct {
		sandbox  sandbox.Mode
		maxBytes int64
		ttl      time.Duration
		minFree  float64
		sources  [4]HygieneSource // sandbox, bytes, ttl, pct
	}
	def := func(w want) want { return w }
	cases := []struct {
		name string
		env  map[string]string
		cfg  cli.CLIConfig
		want want
	}{
		{
			name: "neither",
			want: def(want{sandbox.ModeOff, DefaultGCMaxBytes, DefaultGCCompletedTaskTTL, DefaultDiskMinFreePct,
				[4]HygieneSource{HygieneSourceDefault, HygieneSourceDefault, HygieneSourceDefault, HygieneSourceDefault}}),
		},
		{
			name: "env only",
			env: map[string]string{
				"MULTICA_SANDBOX_MODE": "on", "MULTICA_GC_MAX_BYTES": "10GiB",
				"MULTICA_GC_COMPLETED_TASK_TTL": "2d", "MULTICA_DISK_MIN_FREE_PCT": "10",
			},
			want: want{sandbox.ModeOn, 10 << 30, 48 * time.Hour, 10,
				[4]HygieneSource{HygieneSourceEnv, HygieneSourceEnv, HygieneSourceEnv, HygieneSourceEnv}},
		},
		{
			name: "config only",
			cfg:  cfgOf(`{"sandbox_mode":"audit","gc_max_bytes":"20GiB","gc_completed_task_ttl":"7d","disk_min_free_pct":12}`),
			want: want{sandbox.ModeAudit, 20 << 30, 7 * 24 * time.Hour, 12,
				[4]HygieneSource{HygieneSourceConfig, HygieneSourceConfig, HygieneSourceConfig, HygieneSourceConfig}},
		},
		{
			name: "both: env wins",
			env: map[string]string{
				"MULTICA_SANDBOX_MODE": "off", "MULTICA_GC_MAX_BYTES": "0",
				"MULTICA_GC_COMPLETED_TASK_TTL": "0", "MULTICA_DISK_MIN_FREE_PCT": "5",
			},
			cfg: cfgOf(`{"sandbox_mode":"on","gc_max_bytes":"20GiB","gc_completed_task_ttl":"7d","disk_min_free_pct":12}`),
			want: want{sandbox.ModeOff, 0, 0, 5,
				[4]HygieneSource{HygieneSourceEnv, HygieneSourceEnv, HygieneSourceEnv, HygieneSourceEnv}},
		},
		{
			name: "mixed per knob",
			env:  map[string]string{"MULTICA_SANDBOX_MODE": "on"},
			cfg:  cfgOf(`{"gc_max_bytes":"1GiB"}`),
			want: want{sandbox.ModeOn, 1 << 30, DefaultGCCompletedTaskTTL, DefaultDiskMinFreePct,
				[4]HygieneSource{HygieneSourceEnv, HygieneSourceConfig, HygieneSourceDefault, HygieneSourceDefault}},
		},
		{
			name: "blank env falls through to config",
			env:  map[string]string{"MULTICA_SANDBOX_MODE": "  "},
			cfg:  cfgOf(`{"sandbox_mode":"on"}`),
			want: want{sandbox.ModeOn, DefaultGCMaxBytes, DefaultGCCompletedTaskTTL, DefaultDiskMinFreePct,
				[4]HygieneSource{HygieneSourceConfig, HygieneSourceDefault, HygieneSourceDefault, HygieneSourceDefault}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveHygiene(envMap(tc.env), tc.cfg)
			if err != nil {
				t.Fatalf("resolveHygiene: %v", err)
			}
			if got.SandboxMode != tc.want.sandbox || got.GCMaxBytes != tc.want.maxBytes ||
				got.GCCompletedTaskTTL != tc.want.ttl || got.DiskMinFreePct != tc.want.minFree {
				t.Fatalf("values = %v %d %v %v, want %v %d %v %v",
					got.SandboxMode, got.GCMaxBytes, got.GCCompletedTaskTTL, got.DiskMinFreePct,
					tc.want.sandbox, tc.want.maxBytes, tc.want.ttl, tc.want.minFree)
			}
			srcs := [4]HygieneSource{got.Settings.SandboxMode.Source, got.Settings.GCMaxBytes.Source,
				got.Settings.GCCompletedTaskTTL.Source, got.Settings.DiskMinFreePct.Source}
			if srcs != tc.want.sources {
				t.Fatalf("sources = %v, want %v", srcs, tc.want.sources)
			}
		})
	}
}

func TestResolveHygieneRejectsInvalid(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		cfg     cli.CLIConfig
		wantErr string
	}{
		{"bad env sandbox", map[string]string{"MULTICA_SANDBOX_MODE": "maybe"}, cli.CLIConfig{}, "MULTICA_SANDBOX_MODE"},
		{"bad cfg sandbox", nil, cfgOf(`{"sandbox_mode":"maybe"}`), "config.json sandbox_mode"},
		{"bad cfg bytes", nil, cfgOf(`{"gc_max_bytes":"lots"}`), "config.json gc_max_bytes"},
		{"bad cfg ttl", nil, cfgOf(`{"gc_completed_task_ttl":"soon"}`), "config.json gc_completed_task_ttl"},
		{"negative cfg ttl", nil, cfgOf(`{"gc_completed_task_ttl":"-1h"}`), "config.json gc_completed_task_ttl"},
		{"cfg pct too high", nil, cfgOf(`{"disk_min_free_pct":90}`), "config.json disk_min_free_pct"},
		{"cfg wrong type", nil, cfgOf(`{"disk_min_free_pct":"bad"}`), "config.json disk_min_free_pct"},
		{"cfg object type", nil, cfgOf(`{"gc_max_bytes":{"x":1}}`), "config.json gc_max_bytes"},
		{"cfg pct negative", nil, cfgOf(`{"disk_min_free_pct":-1}`), "config.json disk_min_free_pct"},
		{"env pct junk", map[string]string{"MULTICA_DISK_MIN_FREE_PCT": "x"}, cli.CLIConfig{}, "MULTICA_DISK_MIN_FREE_PCT"},
		{"env pct zero", map[string]string{"MULTICA_DISK_MIN_FREE_PCT": "0"}, cli.CLIConfig{}, "MULTICA_DISK_MIN_FREE_PCT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveHygiene(envMap(tc.env), tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want mention of %q", err, tc.wantErr)
			}
		})
	}
}

// A bad config.json value must not fail startup when env already decides the
// knob: only the winning source is parsed.
func TestResolveHygieneIgnoresShadowedConfig(t *testing.T) {
	got, err := resolveHygiene(envMap(map[string]string{"MULTICA_SANDBOX_MODE": "on"}), cfgOf(`{"sandbox_mode":"garbage"}`))
	if err != nil || got.SandboxMode != sandbox.ModeOn {
		t.Fatalf("got %v, %v", got.SandboxMode, err)
	}
}

func TestValidateHygieneConfigValue(t *testing.T) {
	ok := map[string]string{
		"sandbox_mode": "ON", "gc_max_bytes": "50GiB", "gc_completed_task_ttl": "14d", "disk_min_free_pct": "8",
	}
	for k, v := range ok {
		if _, err := ValidateHygieneConfigValue(k, v); err != nil {
			t.Errorf("%s=%q: %v", k, v, err)
		}
	}
	if n, _ := ValidateHygieneConfigValue("sandbox_mode", "ON"); n != "on" {
		t.Errorf("sandbox_mode not normalized: %q", n)
	}
	for k, v := range map[string]string{
		"sandbox_mode": "x", "gc_max_bytes": "-1", "gc_completed_task_ttl": "-1h", "disk_min_free_pct": "0", "nope": "1",
	} {
		if _, err := ValidateHygieneConfigValue(k, v); err == nil {
			t.Errorf("%s=%q: want error", k, v)
		}
	}
}

// Golden: the hygiene block is the one JSON object operators diff across hosts,
// so its field names and order are part of the contract.
func TestHygieneStatusGoldenJSON(t *testing.T) {
	res, err := resolveHygiene(envMap(map[string]string{"MULTICA_SANDBOX_MODE": "on"}),
		cfgOf(`{"gc_max_bytes":"1GiB"}`))
	if err != nil {
		t.Fatal(err)
	}
	st := buildHygieneStatus(res.Settings, hygieneRuntime{
		Breaker: "warn", LimitingMount: "/data", TrashFailed: 2,
		HomeCacheBytes: 4096, RetainedRoots: 7, ScannedAt: time.Date(2026, 12, 16, 1, 2, 3, 0, time.UTC),
	})
	got, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	const golden = `{
  "sandbox_mode": {
    "value": "on",
    "source": "env"
  },
  "gc_max_bytes": {
    "value": "1073741824",
    "source": "config"
  },
  "gc_completed_task_ttl": {
    "value": "336h0m0s",
    "source": "default"
  },
  "disk_min_free_pct": {
    "value": "8",
    "source": "default"
  },
  "breaker": "warn",
  "limiting_mount": "/data",
  "trash_failed": 2,
  "home_cache_bytes": 4096,
  "retained_roots": 7,
  "scanned_at": "2026-12-16T01:02:03Z"
}`
	if string(got) != golden {
		t.Fatalf("hygiene JSON drifted:\n%s\nwant:\n%s", got, golden)
	}
}

func TestHygieneStatusBeforeFirstScan(t *testing.T) {
	st := buildHygieneStatus(HygieneSettings{}, hygieneRuntime{Breaker: "ok"})
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), "scanned_at") {
		t.Fatalf("scanned_at must be omitted before the first scan: %s", b)
	}
}

// A wrong JSON type in one hygiene field must neither drop the rest of the
// profile nor matter while env decides that field (CHE-12917 review).
func TestHygieneWrongTypeKeepsRestOfProfile(t *testing.T) {
	cc := cfgOf(`{"disk_min_free_pct":"bad","gc_max_bytes":"20GiB","server_url":"http://x"}`)
	if cc.ServerURL != "http://x" {
		t.Fatalf("profile dropped: %+v", cc)
	}
	got, err := resolveHygiene(envMap(map[string]string{"MULTICA_DISK_MIN_FREE_PCT": "12"}), cc)
	if err != nil {
		t.Fatalf("env override must shadow the bad config value: %v", err)
	}
	if got.GCMaxBytes != 20<<30 || got.Settings.GCMaxBytes.Source != HygieneSourceConfig || got.DiskMinFreePct != 12 {
		t.Fatalf("got %+v", got)
	}
	if _, err := resolveHygiene(envMap(nil), cc); err == nil || !strings.Contains(err.Error(), "config.json disk_min_free_pct") {
		t.Fatalf("without the override the field-specific error must surface, got %v", err)
	}
}

package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

func TestDaemonStartSupervisorFlagIsHiddenAndOffByDefault(t *testing.T) {
	flag := daemonStartCmd.Flags().Lookup("supervisor")
	if flag == nil {
		t.Fatal("daemon start has no --supervisor flag")
	}
	if flag.DefValue != "false" {
		t.Errorf("--supervisor default = %q, want false", flag.DefValue)
	}
	if !flag.Hidden {
		t.Error("--supervisor must stay hidden until the cutover is qualified")
	}
}

func TestBuildDaemonStartArgsForwardsSupervisorOnlyWhenSet(t *testing.T) {
	newCmd := func(set bool) *cobra.Command {
		cmd := &cobra.Command{Use: "start"}
		cmd.Flags().Bool("supervisor", set, "")
		cmd.Flags().String("profile", "", "")
		cmd.Flags().String("server-url", "", "")
		return cmd
	}
	for _, arg := range buildDaemonStartArgs(newCmd(false)) {
		if strings.Contains(arg, "supervisor") {
			t.Fatalf("flag off: child args contain %q", arg)
		}
	}
	found := false
	for _, arg := range buildDaemonStartArgs(newCmd(true)) {
		found = found || arg == "--supervisor"
	}
	if !found {
		t.Fatal("flag on: child args do not carry --supervisor")
	}
}

// Without the flag the foreground start takes the existing path and never
// reaches the supervisor host. With it, only the supervisor host runs.
func TestDaemonForegroundRoutesOnSupervisorFlag(t *testing.T) {
	clearDaemonTaskEnv(t)
	const profile = "supervisor-route"
	mkProfiles(t, profile)
	origSync := syncDaemonAutostart
	syncDaemonAutostart = func(string, bool) {}
	t.Cleanup(func() { syncDaemonAutostart = origSync })

	var legacy, host int
	origRun := runDaemonWithHealthListener
	runDaemonWithHealthListener = func(_ *daemon.Daemon, _ context.Context, _ net.Listener) error {
		legacy++
		return context.Canceled
	}
	t.Cleanup(func() { runDaemonWithHealthListener = origRun })
	origHost := runDaemonSupervisorHost
	runDaemonSupervisorHost = func(string, daemonSupervisorOptions) error { host++; return nil }
	t.Cleanup(func() { runDaemonSupervisorHost = origHost })

	for _, tc := range []struct {
		name         string
		set          bool
		wantLegacy   int
		wantHostRuns int
	}{
		{"flag off", false, 1, 0},
		{"flag on", true, 0, 1},
	} {
		legacy, host = 0, 0
		cmd := &cobra.Command{Use: "start"}
		cmd.Flags().String("profile", profile, "")
		cmd.Flags().String("server-url", "http://127.0.0.1:1", "")
		cmd.Flags().Bool("supervisor", tc.set, "")
		err := runDaemonForeground(cmd)
		if tc.set && runtime.GOOS != "linux" {
			// The supervisor host is Linux only: elsewhere the flag is refused
			// and neither path runs.
			if err == nil || !strings.Contains(err.Error(), "Linux only") || legacy != 0 || host != 0 {
				t.Fatalf("%s on %s: err = %v, legacy runs = %d, host runs = %d; want a Linux-only refusal and no run", tc.name, runtime.GOOS, err, legacy, host)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if legacy != tc.wantLegacy || host != tc.wantHostRuns {
			t.Errorf("%s: legacy runs = %d, supervisor host runs = %d; want %d and %d", tc.name, legacy, host, tc.wantLegacy, tc.wantHostRuns)
		}
	}
}

func TestDaemonSupervisorConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const profile = "supervisor-config"

	cfg, err := daemonSupervisorConfig(profile, daemonSupervisorOptions{
		Executable: "/opt/multica", ServerURL: "http://server.example", Version: "v1", Commit: "abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := daemonDirForProfile(profile)
	if cfg.StateDir != dir {
		t.Errorf("StateDir = %q, want the daemon profile directory %q", cfg.StateDir, dir)
	}
	if cfg.LogPath != filepath.Join(dir, "daemon.log") {
		t.Errorf("LogPath = %q, want daemon.log in the profile directory", cfg.LogPath)
	}
	if cfg.HealthPort != resolveHealthPort(profile) {
		t.Errorf("HealthPort = %d, want the profile health port %d", cfg.HealthPort, resolveHealthPort(profile))
	}
	if cfg.WorkerBinary != "/opt/multica" {
		t.Errorf("WorkerBinary = %q", cfg.WorkerBinary)
	}
	wantArgs := []string{supervisor.WorkerHelperArg, "--profile", profile}
	if strings.Join(cfg.WorkerArgs, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Errorf("WorkerArgs = %q, want %q", cfg.WorkerArgs, wantArgs)
	}
	if cfg.Profile != profile || cfg.CLIVersion != "v1" || cfg.CLICommit != "abc" {
		t.Errorf("identity fields = %q %q %q", cfg.Profile, cfg.CLIVersion, cfg.CLICommit)
	}
	if cfg.MaxConcurrentTasks <= 0 {
		t.Errorf("MaxConcurrentTasks = %d, want the daemon default so the budget exists", cfg.MaxConcurrentTasks)
	}
	var sawServer bool
	for _, e := range cfg.WorkerEnv {
		sawServer = sawServer || e == "MULTICA_SERVER_URL=http://server.example"
	}
	if !sawServer {
		t.Errorf("WorkerEnv = %q, want the resolved server URL", cfg.WorkerEnv)
	}
	if cfg.OnExit == nil {
		t.Error("OnExit must record the shutdown result")
	}
}

// The shutdown result is what `daemon stop` reads to confirm cleanup, so a
// clean stop confirms it and any worker cleanup failure does not.
func TestDaemonSupervisorShutdownResult(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	const profile = "supervisor-result"
	mkProfiles(t, profile)

	exit := daemonSupervisorOnExit(profile)
	exit(context.Canceled)
	got, err := readDaemonShutdownResult(profile)
	if err != nil || !got.CleanupConfirmed || got.PID <= 1 {
		t.Fatalf("clean stop result = %+v, %v; want confirmed with this pid", got, err)
	}
	exit(context.DeadlineExceeded)
	got, err = readDaemonShutdownResult(profile)
	if err != nil || got.CleanupConfirmed {
		t.Fatalf("failed stop result = %+v, %v; want unconfirmed", got, err)
	}
	exit(nil)
	if got, _ = readDaemonShutdownResult(profile); !got.CleanupConfirmed {
		t.Fatalf("nil run error = %+v; want confirmed", got)
	}
}

func TestPrintDaemonStatusReportShowsSupervisorGenerations(t *testing.T) {
	health := map[string]any{
		"status": "running", "pid": float64(10), "uptime": "5s", "supervisor_mode": true,
		"generations": []any{
			map[string]any{"generation_id": "g1", "role": "active", "process": map[string]any{"pid": float64(11)}},
			map[string]any{"generation_id": "g0", "role": "drainer", "process": map[string]any{"pid": float64(9)}},
		},
		"generation_count": float64(2),
		"drain_stalled":    true,
	}
	var out bytes.Buffer
	printDaemonStatusReport(&out, "Daemon", health)
	text := out.String()
	for _, want := range []string{"Mode:", "supervisor", "Generations:", "active (pid 11)", "drainer (pid 9)", "stalled"} {
		if !strings.Contains(text, want) {
			t.Errorf("status report missing %q:\n%s", want, text)
		}
	}
	// A single-process daemon's report is unchanged.
	out.Reset()
	printDaemonStatusReport(&out, "Daemon", map[string]any{"status": "running", "pid": float64(10), "uptime": "5s"})
	if strings.Contains(out.String(), "Mode:") || strings.Contains(out.String(), "Generations:") {
		t.Errorf("single-process report gained supervisor rows:\n%s", out.String())
	}
}

// The reload target is the stable install path, followed per request. After an
// upgrade the captured path is gone and the stable path names the new version.
func TestDaemonSupervisorReloadBinaryFollowsTheStableInstallPath(t *testing.T) {
	dir := t.TempDir()
	oldKeg := filepath.Join(dir, "keg-1", "multica")
	newKeg := filepath.Join(dir, "keg-2", "multica")
	stable := filepath.Join(dir, "bin", "multica")
	for _, p := range []string{oldKeg, newKeg} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(stable), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(oldKeg, stable); err != nil {
		t.Fatal(err)
	}
	orig := daemonStableExecutable
	daemonStableExecutable = func(captured string) string {
		if captured != oldKeg {
			t.Errorf("stable path derived from %q, want the captured executable %q", captured, oldKeg)
		}
		return stable
	}
	t.Cleanup(func() { daemonStableExecutable = orig })

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg, err := daemonSupervisorConfig("reload", daemonSupervisorOptions{Executable: oldKeg, ServerURL: "http://localhost", Version: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerBinary != oldKeg {
		t.Fatalf("start binary = %q, want the captured executable", cfg.WorkerBinary)
	}
	if cfg.ResolveWorkerBinary == nil {
		t.Fatal("supervisor config has no reload resolver")
	}
	if got, err := cfg.ResolveWorkerBinary(); err != nil || got != oldKeg {
		t.Fatalf("before the upgrade resolved %q, %v; want %q", got, err, oldKeg)
	}

	// Upgrade: retarget the stable path and remove the previous install.
	if err := os.Remove(stable); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(newKeg, stable); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(oldKeg)); err != nil {
		t.Fatal(err)
	}
	if got, err := cfg.ResolveWorkerBinary(); err != nil || got != newKeg {
		t.Fatalf("after the upgrade resolved %q, %v; want %q", got, err, newKeg)
	}
}

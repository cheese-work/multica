//go:build linux

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Isolated systemd user-unit proof for CHE-11841 slice 8.3: under a
// Type=simple unit with the default control-group semantics, a worker reload
// leaves the unit's MainPID and cgroup alone. It needs a host with a systemd
// user manager, so it skips elsewhere, and says why. Set
// MULTICA_REQUIRE_SYSTEMD_USER=1 on the host that runs it to turn a skip into a
// failure, so a qualification run cannot pass without having run.
//
// The unit is transient, named per test process and removed by the test; it
// never touches an installed multica unit.

const (
	sdHomeEnv    = "MULTICA_TEST_SYSTEMD_HOME"
	sdRequireEnv = "MULTICA_REQUIRE_SYSTEMD_USER"
	sdCgroupRoot = "/sys/fs/cgroup"
)

// TestSystemdSupervisorHostMain is the unit's main process: a supervisor over
// helper workers. It does nothing unless the unit sets sdHomeEnv.
func TestSystemdSupervisorHostMain(t *testing.T) {
	home := os.Getenv(sdHomeEnv)
	if home == "" {
		return
	}
	code, err := runSystemdSupervisorHost(home)
	if err != nil {
		t.Fatal(err)
	}
	os.Exit(code)
}

// runSystemdSupervisorHost runs the supervisor until SIGTERM and returns the
// process exit code. It returns, not exits, so its deferred stop runs.
func runSystemdSupervisorHost(home string) (int, error) {
	bin := filepath.Join(home, "multica")
	id, err := VerifyBinaryFile(bin, "")
	if err != nil {
		return 1, err
	}
	sup, err := New(Config{
		Profile:            "sd",
		StateDir:           filepath.Join(home, "state"),
		WorkerBinary:       bin,
		ExpectedHash:       id.Digest,
		WorkerArgs:         []string{"-test.run=^TestHandoverHelperMain$"},
		WorkerEnv:          []string{hoModeEnv + "=worker", hoLabelEnv + "=W", hoEventsEnv + "=" + filepath.Join(home, "events.log"), hoReloadEnv + "=" + filepath.Join(home, "reload-now"), testSupervisorHomeEnv + "=" + home},
		CLIVersion:         "sd-test",
		PrepareTimeout:     10 * time.Second,
		ShutdownTimeout:    10 * time.Second,
		AttemptTimeout:     4 * time.Second,
		MaxConcurrentTasks: 2,
	})
	if err != nil {
		return 1, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- sup.Run(ctx) }()
	for ctx.Err() == nil {
		if s := sup.Snapshot(); s.State == StateActive && s.HealthPort > 0 {
			if err := os.WriteFile(filepath.Join(home, "port"), []byte(strconv.Itoa(s.HealthPort)), 0o600); err != nil {
				return 1, err
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A supervisor that fails, or stops for any reason but the unit's own
	// SIGTERM, must make the unit fail instead of ending in a clean exit.
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		return 1, fmt.Errorf("supervisor run: %w", err)
	}
	if ctx.Err() == nil {
		return 1, errors.New("supervisor stopped before the unit was asked to stop")
	}
	return 0, nil
}

func systemctlUser(args ...string) (string, error) {
	out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func sdShow(t *testing.T, unit, prop string) string {
	t.Helper()
	out, err := systemctlUser("show", "-p", prop, "--value", unit)
	if err != nil {
		t.Fatalf("systemctl --user show -p %s %s: %v: %s", prop, unit, err, out)
	}
	return out
}

func sdCgroupPIDs(t *testing.T, controlGroup string) map[int]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(sdCgroupRoot, controlGroup, "cgroup.procs"))
	if err != nil {
		t.Fatalf("read cgroup.procs of %s: %v", controlGroup, err)
	}
	pids := map[int]bool{}
	for _, f := range strings.Fields(string(raw)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids[pid] = true
		}
	}
	return pids
}

func TestSystemdTypeSimpleUnitSurvivesWorkerReload(t *testing.T) {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		sdSkip(t, "systemd-run not found")
	}
	if out, err := systemctlUser("show-environment"); err != nil {
		sdSkip(t, fmt.Sprintf("no systemd user manager on this host (%v: %s)", err, out))
	}

	e := newReloadEnv(t)
	unit := fmt.Sprintf("multica-reload-test-%d.service", os.Getpid())
	t.Cleanup(func() {
		_, _ = systemctlUser("stop", unit)
		_, _ = systemctlUser("reset-failed", unit)
	})
	out, err := exec.Command("systemd-run", "--user", "--unit="+unit, "--collect",
		"--property=Type=simple",
		"--setenv="+sdHomeEnv+"="+e.home,
		"--", e.bin, "-test.run=^TestSystemdSupervisorHostMain$").CombinedOutput()
	if err != nil {
		t.Fatalf("systemd-run: %v: %s", err, out)
	}

	if got := sdShow(t, unit, "Type"); got != "simple" {
		t.Fatalf("unit Type = %q, want simple", got)
	}
	if got := sdShow(t, unit, "KillMode"); got != "control-group" {
		t.Fatalf("unit KillMode = %q, want the default control-group", got)
	}

	var port int
	hoWait(t, 30*time.Second, "supervisor under systemd to be active", func() bool {
		raw, err := os.ReadFile(filepath.Join(e.home, "port"))
		if err != nil {
			return false
		}
		port, _ = strconv.Atoi(string(raw))
		return port > 0
	})
	mainPID := sdShow(t, unit, "MainPID")
	cgroup := sdShow(t, unit, "ControlGroup")
	if mainPID == "" || mainPID == "0" || cgroup == "" {
		t.Fatalf("MainPID=%q ControlGroup=%q", mainPID, cgroup)
	}
	before := getHealth(t, port)
	if pid, _ := before["pid"].(float64); strconv.Itoa(int(pid)) != mainPID {
		t.Fatalf("health pid = %v, want the unit's MainPID %s", before["pid"], mainPID)
	}
	oldWorker := int(before["worker_pid"].(float64))
	if !sdCgroupPIDs(t, cgroup)[oldWorker] {
		t.Fatalf("worker %d is outside the unit's cgroup %s", oldWorker, cgroup)
	}

	// Replace the binary on disk and let the worker ask for a reload.
	e.install(t, 13)
	e.fire(t)
	hoWait(t, 30*time.Second, "worker handover under systemd", func() bool {
		h := getHealth(t, port)
		return h["active_generation"] != before["active_generation"] && h["drainer_generation"] != nil
	})

	if got := sdShow(t, unit, "MainPID"); got != mainPID {
		t.Fatalf("MainPID changed across the reload: %s -> %s", mainPID, got)
	}
	if got := sdShow(t, unit, "ControlGroup"); got != cgroup {
		t.Fatalf("ControlGroup changed across the reload: %s -> %s", cgroup, got)
	}
	if got := sdShow(t, unit, "ActiveState"); got != "active" {
		t.Fatalf("unit ActiveState = %q after the reload, want active", got)
	}
	after := getHealth(t, port)
	newWorker := int(after["worker_pid"].(float64))
	pids := sdCgroupPIDs(t, cgroup)
	for name, pid := range map[string]int{"supervisor": mustAtoi(t, mainPID), "old worker": oldWorker, "new worker": newWorker} {
		if !pids[pid] {
			t.Errorf("%s (pid %d) is not in the unit's cgroup: %v", name, pid, pids)
		}
	}
	if syscall.Kill(oldWorker, 0) != nil && !pids[oldWorker] {
		t.Errorf("old worker %d died during the reload", oldWorker)
	}

	// Stopping the unit takes every generation with it.
	if out, err := systemctlUser("stop", unit); err != nil {
		t.Fatalf("stop %s: %v: %s", unit, err, out)
	}
	hoWait(t, 15*time.Second, "unit cgroup to empty", func() bool {
		for _, pid := range []int{mustAtoi(t, mainPID), oldWorker, newWorker} {
			if syscall.Kill(pid, 0) == nil {
				return false
			}
		}
		return true
	})
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func sdSkip(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(sdRequireEnv) != "" {
		t.Fatalf("%s is set but the test cannot run: %s", sdRequireEnv, reason)
	}
	t.Skipf("NOT RUN: %s; run it on a host with a systemd user manager", reason)
}

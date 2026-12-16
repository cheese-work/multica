//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type supervisorCLI struct {
	t       *testing.T
	bin     string
	env     []string
	profile string
	home    string
}

func (c *supervisorCLI) run(args ...string) (string, error) {
	c.t.Helper()
	cmd := exec.Command(c.bin, append(args, "--profile", c.profile)...)
	cmd.Env = c.env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return out.String(), err
	case <-time.After(90 * time.Second):
		_ = cmd.Process.Kill()
		c.t.Fatalf("%v timed out:\n%s", args, out.String())
		return "", nil
	}
}

func (c *supervisorCLI) status() map[string]any {
	c.t.Helper()
	cmd := exec.Command(c.bin, "daemon", "status", "--output", "json", "--profile", c.profile)
	cmd.Env = c.env
	out, err := cmd.Output()
	if err != nil {
		c.t.Fatalf("daemon status: %v", err)
	}
	var health map[string]any
	if err := json.Unmarshal(out, &health); err != nil {
		c.t.Fatalf("status json: %v\n%s", err, out)
	}
	return health
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitGone(t *testing.T, what string, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d) is still alive after the daemon stopped", what, pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The real compiled CLI, started with the opt-in flag, hosts a supervisor and
// a real worker; status reports every generation; stop (graceful and forced)
// removes them all and confirms cleanup.
func TestBuiltCLISupervisorStartStatusStop(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux supervisor host")
	}
	bin := filepath.Join(t.TempDir(), "multica-test-bin")
	_, self, _, _ := runtime.Caller(0)
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = filepath.Dir(self)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	home := t.TempDir()
	const profile = "sup-cli-e2e"
	profileDir := filepath.Join(home, ".multica", "profiles", profile)
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "config.json"), []byte(`{"token":"pat_sup_e2e"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "claude"), []byte("#!/bin/sh\necho '2.1.100 (Claude Code)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/daemon/workspaces":
			_, _ = w.Write([]byte(`[{"id":"ws-1","name":"ws"}]`))
		case "/api/daemon/register":
			_, _ = w.Write([]byte(`{"runtimes":[{"id":"rt-1","name":"claude","provider":"claude","status":"online"}]}`))
		case "/api/daemon/tasks/claim":
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer control.Close()

	c := &supervisorCLI{t: t, bin: bin, profile: profile, home: home, env: []string{
		"HOME=" + home, "USERPROFILE=" + home,
		"PATH=" + agentDir + ":/usr/bin:/bin",
		"MULTICA_SERVER_URL=" + control.URL,
		"MULTICA_WORKSPACES_ROOT=" + filepath.Join(home, "workspaces"),
	}}
	t.Cleanup(func() {
		if data, err := os.ReadFile(filepath.Join(profileDir, "daemon.pid")); err == nil {
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(profileDir, "daemon.log"))
			t.Logf("daemon.log:\n%s", log)
		}
	})

	for _, stopArgs := range [][]string{{"daemon", "stop"}, {"daemon", "stop", "--force"}} {
		if out, err := c.run("daemon", "start", "--supervisor"); err != nil {
			t.Fatalf("daemon start --supervisor: %v\n%s", err, out)
		}
		health := c.status()
		if health["status"] != "running" || health["supervisor_mode"] != true {
			t.Fatalf("status = %v, want a running supervisor", health)
		}
		supPID := int(health["pid"].(float64))
		pidData, err := os.ReadFile(filepath.Join(profileDir, "daemon.pid"))
		if err != nil || strings.TrimSpace(string(pidData)) != strconv.Itoa(supPID) {
			t.Fatalf("daemon.pid = %q (%v), want the supervisor pid %d", pidData, err, supPID)
		}
		// The legacy totals are present as numbers and proven once the worker
		// has published its facts.
		deadline := time.Now().Add(15 * time.Second)
		for health["task_totals_complete"] != true && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			health = c.status()
		}
		for _, key := range []string{"active_task_count", "running_task_count", "resource_wait_task_count"} {
			if n, ok := health[key].(float64); !ok || n != 0 {
				t.Fatalf("status %s = %v, want the number 0 for an idle supervised daemon (totals complete: %v)", key, health[key], health["task_totals_complete"])
			}
		}
		gens, _ := health["generations"].([]any)
		if len(gens) != 1 {
			t.Fatalf("generations = %v, want exactly the active worker", health["generations"])
		}
		gen := gens[0].(map[string]any)
		workerPID := int(gen["process"].(map[string]any)["pid"].(float64))
		if gen["role"] != "active" || workerPID == supPID || !pidAlive(workerPID) {
			t.Fatalf("generation = %v, want a live active worker apart from the supervisor", gen)
		}
		if text, err := c.run("daemon", "status"); err != nil || !strings.Contains(text, "supervisor") || !strings.Contains(text, "active (pid "+strconv.Itoa(workerPID)+")") {
			t.Fatalf("status text = %q (%v), want the supervisor mode and the worker", text, err)
		}

		// A second start, with or without the flag, must refuse.
		for _, args := range [][]string{{"daemon", "start", "--supervisor"}, {"daemon", "start"}} {
			if out, err := c.run(args...); err == nil || !strings.Contains(out, "already running") {
				t.Fatalf("%v while running = %v\n%s, want an already-running refusal", args, err, out)
			}
		}

		if out, err := c.run(stopArgs...); err != nil {
			t.Fatalf("%v: %v\n%s", stopArgs, err, out)
		}
		waitGone(t, "supervisor", supPID)
		waitGone(t, "worker", workerPID)
		if st := c.status(); st["status"] != "stopped" {
			t.Fatalf("status after stop = %v", st)
		}
		data, err := os.ReadFile(filepath.Join(profileDir, "daemon.shutdown.json"))
		if err != nil {
			t.Fatal(err)
		}
		var result daemonShutdownResult
		if err := json.Unmarshal(data, &result); err != nil || result.PID != supPID || !result.CleanupConfirmed {
			t.Fatalf("shutdown result = %s (%v), want cleanup confirmed for pid %d", data, err, supPID)
		}
		for _, name := range []string{"daemon.pid", "daemon.port"} {
			if _, err := os.Stat(filepath.Join(profileDir, name)); err == nil {
				t.Errorf("%s left behind after stop", name)
			}
		}
	}
}

// Desktop's quit and update paths run `daemon stop --force`. After a worker
// asked for a reload, with a task on each generation, that command must still
// stop everything, confirm cleanup and leave no worker behind.
//
// The binary under test is this test binary run as the CLI (see
// runTestCLIHelper): the supervisor, `daemon start`, `daemon status` and
// `daemon stop` are the real commands; only the workers are stand-ins, because
// a real worker's own reload is off by default.
func TestBuiltCLIForceStopAfterWorkerRequestedReload(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	install := func(path string, extra int) {
		t.Helper()
		tmp := path + ".new"
		if err := os.WriteFile(tmp, append(append([]byte(nil), data...), make([]byte, extra)...), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	bin := filepath.Join(home, "bin", "multica")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	install(bin, 0)
	// The real supervisor resolves the profile before starting the stand-in workers.
	if err := os.WriteFile(filepath.Join(home, "bin", "claude"), []byte("#!/bin/sh\necho '2.1.100 (Claude Code)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	const profile = "sup-cli-reload"
	profileDir := filepath.Join(home, ".multica", "profiles", profile)
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "config.json"), []byte(`{"token":"pat_sup_reload"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	trigger := filepath.Join(home, "reload-now")
	events := filepath.Join(home, "worker-events.log")
	c := &supervisorCLI{t: t, bin: bin, profile: profile, home: home, env: []string{
		"HOME=" + home, "USERPROFILE=" + home,
		"PATH=" + filepath.Dir(bin) + ":/usr/bin:/bin",
		"MULTICA_SERVER_URL=http://127.0.0.1:1",
		"MULTICA_WORKSPACES_ROOT=" + filepath.Join(home, "workspaces"),
		testCLIHelperEnv + "=1",
		testReloadTriggerEnv + "=" + trigger,
		testWorkerEventsEnv + "=" + events,
	}}
	t.Cleanup(func() {
		if data, err := os.ReadFile(filepath.Join(profileDir, "daemon.pid")); err == nil {
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(profileDir, "daemon.log"))
			ev, _ := os.ReadFile(events)
			t.Logf("daemon.log:\n%s\nworker events:\n%s", log, ev)
		}
	})

	if out, err := c.run("daemon", "start", "--supervisor"); err != nil {
		t.Fatalf("daemon start --supervisor: %v\n%s", err, out)
	}
	generations := func(want int) (health map[string]any, gens []map[string]any) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			health = c.status()
			gens = nil
			raw, _ := health["generations"].([]any)
			// A candidate appears before the new worker commits its activation.
			preparing := false
			for _, g := range raw {
				gen := g.(map[string]any)
				preparing = preparing || gen["role"] == "candidate"
				gens = append(gens, gen)
			}
			if !preparing && len(gens) == want && health["task_totals_complete"] == true {
				return health, gens
			}
			if time.Now().After(deadline) {
				t.Fatalf("status = %v, want %d generations with complete totals", health, want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	workerPID := func(g map[string]any) int { return int(g["process"].(map[string]any)["pid"].(float64)) }

	health, gens := generations(1)
	supPID := int(health["pid"].(float64))
	oldWorker := workerPID(gens[0])
	if health["cli_version"] != version {
		t.Fatalf("status cli_version = %v, want the supervisor's %q", health["cli_version"], version)
	}

	// The binary on disk changes, and the worker asks for a reload.
	install(bin, 23)
	if err := os.WriteFile(trigger, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	health, gens = generations(2)
	roles := map[string]int{}
	for _, g := range gens {
		roles[g["role"].(string)] = workerPID(g)
	}
	if roles["drainer"] != oldWorker || roles["active"] == 0 || roles["active"] == oldWorker {
		t.Fatalf("generations after the reload = %v, want the old worker draining beside a new active one", gens)
	}
	if int(health["pid"].(float64)) != supPID {
		t.Fatalf("supervisor pid changed across the reload: %d -> %v", supPID, health["pid"])
	}
	if health["cli_version"] != version {
		t.Fatalf("status cli_version after the reload = %v, want %q", health["cli_version"], version)
	}
	if n, _ := health["active_task_count"].(float64); n != 2 {
		t.Fatalf("active_task_count = %v, want the tasks of both generations (2)", health["active_task_count"])
	}
	newWorker := roles["active"]
	if !pidAlive(oldWorker) || !pidAlive(newWorker) {
		t.Fatalf("a worker is not alive before the stop: old=%v new=%v", pidAlive(oldWorker), pidAlive(newWorker))
	}

	if out, err := c.run("daemon", "stop", "--force"); err != nil {
		t.Fatalf("daemon stop --force after a reload: %v\n%s", err, out)
	}
	waitGone(t, "supervisor", supPID)
	waitGone(t, "old worker", oldWorker)
	waitGone(t, "new worker", newWorker)
	if st := c.status(); st["status"] != "stopped" {
		t.Fatalf("status after stop = %v", st)
	}
	raw, err := os.ReadFile(filepath.Join(profileDir, "daemon.shutdown.json"))
	if err != nil {
		t.Fatal(err)
	}
	var result daemonShutdownResult
	if err := json.Unmarshal(raw, &result); err != nil || result.PID != supPID || !result.CleanupConfirmed {
		t.Fatalf("shutdown result = %s (%v), want cleanup confirmed for pid %d", raw, err, supPID)
	}
	evs, _ := os.ReadFile(events)
	if got := strings.Count(string(evs), " shutdown\n"); got != 2 {
		t.Fatalf("worker cleanups = %d, want one per generation:\n%s", got, evs)
	}
	for _, name := range []string{"daemon.pid", "daemon.port"} {
		if _, err := os.Stat(filepath.Join(profileDir, name)); err == nil {
			t.Errorf("%s left behind after stop", name)
		}
	}
}

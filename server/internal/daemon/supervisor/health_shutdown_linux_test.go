//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startHelperSupervisor runs a supervisor over the real helper worker and
// waits until it is active. It returns the supervisor, its Run result channel
// and the state directory.
func startHelperSupervisor(t *testing.T, cfg Config) (*Supervisor, chan error, context.CancelFunc) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	id, err := VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cfg.StateDir = filepath.Join(home, "state")
	cfg.WorkerBinary = exe
	cfg.ExpectedHash = id.Digest
	cfg.WorkerArgs = []string{"-test.run=^TestSupervisorHelperMain$"}
	cfg.WorkerEnv = append(cfg.WorkerEnv,
		testSupervisorHelperModeEnv+"=worker",
		testSupervisorHomeEnv+"="+home,
	)
	sup, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	errCh := make(chan error, 1)
	go func() { errCh <- sup.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snap := sup.Snapshot()
		if snap.State == StateActive && snap.HealthPort > 0 && snap.ActiveWorker != nil {
			return sup, errCh, cancel
		}
		select {
		case err := <-errCh:
			t.Fatalf("supervisor exited early: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("supervisor not active: %+v", sup.Snapshot())
	return nil, nil, nil
}

func getHealth(t *testing.T, port int) map[string]any {
	t.Helper()
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The health response keeps every field a client of the single-process daemon
// reads, and adds one entry per worker generation.
func TestSupervisorHealthIsAdditiveAndListsGenerations(t *testing.T) {
	sup, errCh, cancel := startHelperSupervisor(t, Config{Profile: "p", CLIVersion: "v-test", CLICommit: strings.Repeat("a", 40)})
	snap := sup.Snapshot()
	health := getHealth(t, snap.HealthPort)

	for key, want := range map[string]any{
		"status":          "running",
		"pid":             float64(os.Getpid()),
		"os":              "linux",
		"profile":         "p",
		"cli_version":     "v-test",
		"supervisor_mode": true,
	} {
		if health[key] != want {
			t.Errorf("health[%q] = %v, want %v (existing field must not change)", key, health[key], want)
		}
	}
	if _, ok := health["uptime"].(string); !ok {
		t.Errorf("health[uptime] missing: %v", health)
	}
	if health["active_generation"] != snap.ActiveWorker.GenerationID {
		t.Errorf("active_generation = %v, want %s", health["active_generation"], snap.ActiveWorker.GenerationID)
	}

	gens, ok := health["generations"].([]any)
	if !ok || len(gens) != 1 {
		t.Fatalf("generations = %v, want one entry", health["generations"])
	}
	g := gens[0].(map[string]any)
	if g["role"] != RoleActive || g["generation_id"] != snap.ActiveWorker.GenerationID {
		t.Errorf("generation entry = %v, want the active worker", g)
	}
	if health["generation_count"] != float64(1) {
		t.Errorf("generation_count = %v, want 1", health["generation_count"])
	}
	cancel()
	<-errCh
}

// POST /shutdown stops every generation and reports the outcome to OnExit
// while the profile lock is still held, so a waiting `daemon stop` reads a
// final result.
func TestSupervisorShutdownEndpointStopsAllGenerations(t *testing.T) {
	var lockHeldAtExit bool
	var exitErr error
	exited := make(chan struct{})
	var stateDir string
	sup, errCh, _ := startHelperSupervisor(t, Config{
		OnExit: func(err error) {
			exitErr = err
			lock, lerr := acquireExclusiveLock(filepath.Join(stateDir, "daemon.lock"))
			if lerr == nil {
				lock.Close()
			} else {
				lockHeldAtExit = errors.Is(lerr, os.ErrExist) || strings.Contains(lerr.Error(), "already held")
			}
			close(exited)
		},
	})
	stateDir = sup.cfg.StateDir
	port := sup.Snapshot().HealthPort

	// Only POST is accepted.
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/shutdown")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /shutdown = %d, want 405", resp.StatusCode)
	}
	if sup.Snapshot().State != StateActive {
		t.Fatalf("GET /shutdown changed state to %s", sup.Snapshot().State)
	}

	resp, err = http.Post("http://127.0.0.1:"+strconv.Itoa(port)+"/shutdown", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || body["status"] != "shutting down" {
		t.Fatalf("POST /shutdown = %d %v, want 200 shutting down", resp.StatusCode, body)
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run after shutdown = %v, want clean stop", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor did not stop after POST /shutdown")
	}
	<-exited
	if exitErr != context.Canceled { //nolint:errorlint // exactly Canceled means every worker stopped cleanly
		t.Errorf("OnExit err = %v, want exactly context.Canceled for a clean stop", exitErr)
	}
	if !lockHeldAtExit {
		t.Error("profile lock was released before OnExit ran")
	}
	if sup.Snapshot().State != StateStopped {
		t.Errorf("state = %s, want stopped", sup.Snapshot().State)
	}
	// Lock is free once Run returned.
	lock, err := acquireExclusiveLock(filepath.Join(stateDir, "daemon.lock"))
	if err != nil {
		t.Fatalf("lock still held after Run: %v", err)
	}
	lock.Close()
}

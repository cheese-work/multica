//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

func healthNumber(t *testing.T, health map[string]any, key string) float64 {
	t.Helper()
	v, ok := health[key].(float64)
	if !ok {
		t.Fatalf("health[%q] = %v (%T), want a number", key, health[key], health[key])
	}
	return v
}

// During an overlap the totals cover the active worker and the drainer: every
// claimed task, and the tasks parked behind a directory lock. What the
// supervisor cannot observe (provider sessions) is reported as unknown, never
// as zero.
func TestSupervisorHealthTotalsCoverOverlapGenerations(t *testing.T) {
	e := newHoEnv(t)
	cfg := e.config("A", hoHoldTaskEnv+"=task-A", hoParkTaskEnv+"=1", hoPublishEnv+"=1")
	cfg.ReservedChatSlots = 1
	r := startHo(t, cfg)
	cfg2 := e.target("B", hoHoldTaskEnv+"=task-B", hoPublishEnv+"=1")
	hoWaitEvent(t, e.events, "A", "task-parked")

	if err := r.sup.RequestHandover(cfg2); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("handover = %q (%s)", rec.Outcome, rec.Reason)
	}
	hoWaitEvent(t, e.events, "B", "task-start")

	var health map[string]any
	hoWait(t, 10*time.Second, "overlap totals", func() bool {
		health = getHealth(t, r.sup.Snapshot().HealthPort)
		return health["active_task_count"] == float64(2)
	})
	if got := healthNumber(t, health, "resource_wait_task_count"); got != 1 {
		t.Errorf("resource_wait_task_count = %v, want the one parked task of the drainer", got)
	}
	if v, present := health["running_task_count"]; !present || v != nil {
		t.Errorf("running_task_count = %v (present %v), want null: the supervisor cannot observe provider sessions", v, present)
	}
	if health["task_totals_complete"] != true {
		t.Errorf("task_totals_complete = %v, want true with every generation's facts published", health["task_totals_complete"])
	}
	if got := healthNumber(t, health, "reserved_chat_slots"); got != 1 {
		t.Errorf("reserved_chat_slots = %v, want 1", got)
	}
	gens, _ := health["generations"].([]any)
	roles := map[string]bool{}
	for _, g := range gens {
		roles[g.(map[string]any)["role"].(string)] = true
	}
	if len(gens) != 2 || !roles[RoleActive] || !roles[RoleDrainer] {
		t.Errorf("generations = %v, want an active worker and a drainer", gens)
	}
	if health["drainer_generation"] == nil {
		t.Error("drainer_generation missing during overlap")
	}
}

// An unproven total is never reported as no work: a generation that cannot
// vouch for what it owns keeps the active count above zero and flags it.
func TestSupervisorHealthTotalsAreNeverZeroWhenUnproven(t *testing.T) {
	sup, errCh, cancel := startHelperSupervisor(t, Config{Profile: "p", MaxConcurrentTasks: 2})
	defer func() { cancel(); <-errCh }()
	genID := sup.Snapshot().ActiveWorker.GenerationID
	if err := sup.Ownership().Publish(genID, OwnershipFacts{Seq: 1 << 40, Complete: false}); err != nil {
		t.Fatalf("publish incomplete facts: %v", err)
	}
	health := getHealth(t, sup.Snapshot().HealthPort)
	if health["task_totals_complete"] != false {
		t.Errorf("task_totals_complete = %v, want false", health["task_totals_complete"])
	}
	if got := healthNumber(t, health, "active_task_count"); got < 1 {
		t.Errorf("active_task_count = %v, want at least 1 while unproven", got)
	}
	if v := health["resource_wait_task_count"]; v != nil {
		t.Errorf("resource_wait_task_count = %v, want null while unproven", v)
	}
}

type orderRecorder struct {
	*httptest.ResponseRecorder
	flushedAtStop bool
}

// The shutdown reply is on the wire before the stop begins.
func TestSupervisorShutdownHandlerFlushesBeforeStop(t *testing.T) {
	rec := &orderRecorder{ResponseRecorder: httptest.NewRecorder()}
	s := &Supervisor{}
	s.stopRun = func() { rec.flushedAtStop = rec.Flushed }
	s.healthMux().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", nil))
	if !rec.flushedAtStop {
		t.Fatal("stop began before the shutdown response was flushed")
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "shutting down") {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
}

// POST /shutdown during an overlap: the client reads the whole 200 reply, both
// generations run cleanup, both processes are gone, and the exit hook runs
// with the profile lock still held.
func TestSupervisorShutdownEndpointCleansOverlapGenerations(t *testing.T) {
	e := newHoEnv(t)
	var exitErr error
	var lockHeldAtExit bool
	exited := make(chan struct{})
	cfg := e.config("A", hoHoldTaskEnv+"=task-A")
	cfg.OnExit = func(err error) {
		exitErr = err
		lock, lerr := acquireExclusiveLock(filepath.Join(e.state, "daemon.lock"))
		if lerr == nil {
			lock.Close()
		}
		lockHeldAtExit = lerr != nil
		close(exited)
	}
	r := startHo(t, cfg)
	hoWaitEvent(t, e.events, "A", "task-start")
	old := r.sup.Snapshot().ActiveWorker
	if err := r.sup.RequestHandover(e.target("B", hoHoldTaskEnv+"=task-B")); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("handover = %q (%s)", rec.Outcome, rec.Reason)
	}
	snap := r.sup.Snapshot()
	if snap.Drainer == nil {
		t.Fatal("no drainer during overlap")
	}
	active := snap.ActiveWorker

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Post("http://127.0.0.1:"+strconv.Itoa(snap.HealthPort)+"/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /shutdown: %v", err)
	}
	var body map[string]string
	derr := json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || derr != nil || body["status"] != "shutting down" {
		t.Fatalf("shutdown reply = %d %v (decode %v), want the full 200 reply", resp.StatusCode, body, derr)
	}

	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatal("supervisor did not stop")
	}
	if exitErr != context.Canceled { //nolint:errorlint // exactly Canceled means every generation stopped cleanly
		t.Errorf("exit receipt = %v, want a clean stop", exitErr)
	}
	if !lockHeldAtExit {
		t.Error("profile lock released before the exit receipt")
	}
	for _, label := range []string{"A", "B"} {
		if _, err := os.Stat(filepath.Join(e.markers, label+"-shutdown")); err != nil {
			t.Errorf("generation %s did not run cleanup: %v", label, err)
		}
	}
	hoWait(t, 10*time.Second, "worker processes gone", func() bool { return len(hoWorkerPIDs(t)) == 0 })
	if hoAlive(old.Process) || hoAlive(active.Process) {
		t.Error("a worker process outlived the shutdown")
	}
}

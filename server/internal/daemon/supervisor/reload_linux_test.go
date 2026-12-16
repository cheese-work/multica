//go:build linux

package supervisor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Real-process proof for CHE-11841 slice 8.3: a worker that finds a new binary
// on disk asks the supervisor for a handover, and the supervisor, not the
// worker, picks the target.

// reloadEnv is a supervisor over a copy of the test binary, so the test can
// replace "the binary on disk" without touching the real one.
type reloadEnv struct {
	*hoEnvT
	bin     string
	trigger string
}

func newReloadEnv(t *testing.T) *reloadEnv {
	t.Helper()
	e := &reloadEnv{hoEnvT: newHoEnv(t)}
	e.bin = filepath.Join(e.home, "multica")
	e.install(t, 0)
	e.trigger = filepath.Join(e.home, "reload-now")
	return e
}

// install atomically replaces the binary at e.bin with a copy of the test
// binary carrying n trailing bytes, which changes its digest but not its code.
func (e *reloadEnv) install(t *testing.T, n int) {
	t.Helper()
	data, err := os.ReadFile(e.exe)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte(strings.Repeat("\x00", n))...)
	tmp := e.bin + ".new"
	if err := os.WriteFile(tmp, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, e.bin); err != nil {
		t.Fatal(err)
	}
}

func (e *reloadEnv) config(t *testing.T, extra ...string) Config {
	t.Helper()
	id, err := VerifyBinaryFile(e.bin, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.hoEnvT.config("W", append([]string{hoReloadEnv + "=" + e.trigger}, extra...)...)
	cfg.WorkerBinary = e.bin
	cfg.ExpectedHash = id.Digest
	return cfg
}

func (e *reloadEnv) fire(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(e.trigger, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *reloadEnv) reset(t *testing.T) {
	t.Helper()
	_ = os.Remove(e.trigger)
}

func TestWorkerReloadRequestHandsOverToTheBinaryOnDisk(t *testing.T) {
	e := newReloadEnv(t)
	r := startHo(t, e.config(t))
	before := r.sup.Snapshot()
	oldDigest := before.ActiveWorker.BinaryDigest

	e.install(t, 7)
	e.fire(t)

	rec := r.waitReceipt(1, 20*time.Second)
	if rec.Outcome != HandoverCompleted {
		t.Fatalf("outcome = %q (%s), want completed", rec.Outcome, rec.Reason)
	}
	want, err := VerifyBinaryFile(e.bin, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Target.WorkerBinary != e.bin || rec.Target.ExpectedHash != want.Digest {
		t.Fatalf("target = %+v, want the binary on disk %s@%s", rec.Target, e.bin, want.Digest)
	}
	snap := r.sup.Snapshot()
	if snap.ActiveWorker.GenerationID == before.ActiveWorker.GenerationID {
		t.Fatal("active worker did not change")
	}
	if snap.ActiveWorker.BinaryDigest == oldDigest || snap.ActiveWorker.BinaryDigest != want.Digest {
		t.Fatalf("active digest = %s, want the new binary %s", snap.ActiveWorker.BinaryDigest, want.Digest)
	}
	evs := hoReadEvents(t, e.events)
	if got := hoCount(evs, "W", "reload-requested"); got != 1 {
		t.Fatalf("reload requested %d times, want 1: %v", got, evs)
	}
}

// Nothing to hand over to: the binary on disk is what is running.
func TestWorkerReloadRequestIsANoopWhenTheBinaryIsUnchanged(t *testing.T) {
	e := newReloadEnv(t)
	r := startHo(t, e.config(t))
	e.fire(t)

	hoWait(t, 10*time.Second, "worker's request answered", func() bool {
		return hoHas(hoReadEvents(t, e.events), "W", "reload-declined unchanged")
	})
	time.Sleep(300 * time.Millisecond)
	snap := r.sup.Snapshot()
	if len(snap.Handovers) != 0 || snap.Candidate != nil || snap.PendingTarget != nil {
		t.Fatalf("an unchanged binary started a handover: %+v", snap)
	}
}

// A request repeated while its target is already pending or starting does not
// start a second attempt.
func TestWorkerReloadRequestCoalescesWithTheSameTarget(t *testing.T) {
	e := newReloadEnv(t)
	r := startHo(t, e.config(t, hoReloadRepeatEnv+"=3"))
	e.install(t, 3)
	e.fire(t)

	r.waitReceipt(1, 20*time.Second)
	hoWait(t, 10*time.Second, "all requests answered", func() bool {
		return hoCount(hoReadEvents(t, e.events), "W", "reload-requested")+hoCount(hoReadEvents(t, e.events), "W", "reload-declined") >= 3
	})
	time.Sleep(300 * time.Millisecond)
	if n := len(r.sup.Snapshot().Handovers); n != 1 {
		t.Fatalf("receipts = %d, want exactly 1 for one target", n)
	}
	if n := hoCount(hoReadEvents(t, e.events), "W", "reload-requested"); n != 1 {
		t.Fatalf("accepted requests = %d, want 1; the repeats must be declined", n)
	}
}

// A worker that is not the active one cannot move the profile: a drainer and a
// candidate would otherwise race the real incumbent.
func TestReloadRequestFromANonActiveWorkerIsRefused(t *testing.T) {
	e := newReloadEnv(t)
	r := startHo(t, e.config(t, hoHoldTaskEnv+"=task-W", hoPublishEnv+"=1"))
	hoWaitEvent(t, e.events, "W", "task-start")
	incumbent := r.sup.Snapshot().ActiveWorker

	// Hand over by hand so the incumbent becomes a drainer with its task alive.
	e.install(t, 5)
	id, err := VerifyBinaryFile(e.bin, "")
	if err != nil {
		t.Fatal(err)
	}
	tgt := Target{WorkerBinary: e.bin, ExpectedHash: id.Digest, WorkerEnv: e.hoEnvT.workerEnv("W2", hoHoldTaskEnv+"=", hoPublishEnv+"=", hoReloadEnv+"=")}
	if err := r.sup.RequestHandover(tgt); err != nil {
		t.Fatal(err)
	}
	r.waitReceipt(1, 20*time.Second)
	if d := r.sup.Snapshot().Drainer; d == nil || d.GenerationID != incumbent.GenerationID {
		t.Fatalf("incumbent is not the drainer: %+v", r.sup.Snapshot().Drainer)
	}

	e.install(t, 9)
	e.fire(t) // the drainer polls the trigger too
	hoWait(t, 10*time.Second, "drainer's request refused", func() bool {
		return hoHas(hoReadEvents(t, e.events), "W", "reload-declined not the active worker")
	})
	time.Sleep(300 * time.Millisecond)
	if n := len(r.sup.Snapshot().Handovers); n != 1 {
		t.Fatalf("receipts = %d, want 1: a drainer started a handover", n)
	}
}

func TestReloadRequestRefusedWhileStopping(t *testing.T) {
	e := newReloadEnv(t)
	r := startHo(t, e.config(t))
	gen := r.sup.Snapshot().ActiveWorker.GenerationID
	r.sup.Stop()
	if res, err := r.sup.requestReload(gen); err == nil && res.Requested {
		t.Fatalf("stopping supervisor accepted a reload: %+v", res)
	}
}

// Desktop and `daemon status` read /health and POST /shutdown on the profile's
// port. A worker reload must not change who answers there: same pid, same
// port, same version fields and the same totals, with the new generation
// listed.
func TestHealthContractUnchangedAcrossWorkerReload(t *testing.T) {
	e := newReloadEnv(t)
	cfg := e.config(t, hoPublishEnv+"=1")
	cfg.Profile = "reload"
	cfg.CLIVersion = "v-reload"
	cfg.ReservedChatSlots = 1
	cfg.MaxConcurrentTasks = 3
	r := startHo(t, cfg)
	port := r.sup.Snapshot().HealthPort

	var before map[string]any
	hoWait(t, 10*time.Second, "complete totals", func() bool {
		before = getHealth(t, port)
		return before["task_totals_complete"] == true
	})

	e.install(t, 11)
	e.fire(t)
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("reload = %q (%s)", rec.Outcome, rec.Reason)
	}
	var after map[string]any
	hoWait(t, 10*time.Second, "complete totals after reload", func() bool {
		after = getHealth(t, port)
		return after["task_totals_complete"] == true
	})

	for _, key := range []string{
		"status", "pid", "os", "profile", "cli_version", "cli_commit", "supervisor_mode",
		"active_task_count", "running_task_count", "resource_wait_task_count",
		"task_totals_complete", "reserved_chat_slots", "reserved_chat_slots_free",
	} {
		if before[key] != after[key] {
			t.Errorf("health[%q] changed across the reload: %v -> %v", key, before[key], after[key])
		}
	}
	if after["pid"] != float64(os.Getpid()) {
		t.Errorf("health pid = %v, want the supervisor's %d", after["pid"], os.Getpid())
	}
	if after["active_generation"] == before["active_generation"] {
		t.Errorf("active_generation did not change: %v", after["active_generation"])
	}
	if after["worker_pid"] == before["worker_pid"] {
		t.Errorf("worker_pid did not change: %v", after["worker_pid"])
	}
	if after["drainer_generation"] == nil {
		t.Errorf("the old worker is not listed as a drainer: %v", after)
	}
}

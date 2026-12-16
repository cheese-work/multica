//go:build linux

package supervisor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Real-process proof for the CHE-11841 slice 7 handover transaction. Every
// worker below is a real child process that speaks the real socketpair
// protocol and the real admission-budget RPCs. Behaviour knobs travel in the
// environment, so one test binary plays the incumbent and each candidate.

const (
	hoModeEnv      = "MULTICA_TEST_HANDOVER_MODE"
	hoLabelEnv     = "H_LABEL"
	hoEventsEnv    = "H_EVENTS"
	hoMarkerDirEnv = "H_MARKERS"
	hoPrepareEnv   = "H_PREPARE"  // ok | crash | hang | notready
	hoQuiesceEnv   = "H_QUIESCE"  // ok | slow
	hoActivateEnv  = "H_ACTIVATE" // ok | hang
	hoHoldTaskEnv  = "H_HOLD_TASK"
	hoParkTaskEnv  = "H_PARK_TASK"
	hoPublishEnv   = "H_PUBLISH"
	hoReleaseEnv   = "H_RELEASE_FILE"
	hoFloodEnv     = "H_FLOOD"
	hoSyncCallEnv  = "H_SYNC_CALL"
	hoSlowForEnv   = "H_SLOW_FOR"
	// hoReloadEnv names a file; once it exists the worker asks its supervisor
	// for a handover to the binary on disk, hoReloadRepeatEnv times (default 1).
	hoReloadEnv       = "H_RELOAD_FILE"
	hoReloadRepeatEnv = "H_RELOAD_REPEAT"
	// hoHoldUniqueEnv makes every worker process hold its own task, named
	// <value>-<pid>, so an incumbent and its reload successor never share one.
	hoHoldUniqueEnv = "H_HOLD_UNIQUE"
)

func hoAppend(path, label, event string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", label, event)
}

func hoMarker(label, name string) {
	if dir := os.Getenv(hoMarkerDirEnv); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, label+"-"+name), []byte("1"), 0o600)
	}
}

// TestHandoverHelperMain is the worker entry point; it does nothing in a
// normal test run.
func TestHandoverHelperMain(t *testing.T) {
	if os.Getenv(hoModeEnv) != "worker" {
		return
	}
	os.Exit(runHandoverHelperWorker())
}

func runHandoverHelperWorker() int {
	label := os.Getenv(hoLabelEnv)
	events := os.Getenv(hoEventsEnv)
	ev := func(e string) { hoAppend(events, label, e) }

	switch os.Getenv(hoPrepareEnv) {
	case "crash":
		return 3
	case "hang":
		time.Sleep(time.Hour)
	}
	fmt.Fprintf(os.Stdout, "OUT %s boot\n", label)
	fmt.Fprintf(os.Stderr, "ERR %s boot\n", label)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := RunWorker(ctx, os.Getenv, WorkerCallbacks{
		OnPrepared: func() (PreparedInfo, error) {
			return PreparedInfo{
				CLIVersion: "handover-test",
				CLICommit:  strings.Repeat("d", 40),
				Ready:      os.Getenv(hoPrepareEnv) != "notready",
			}, nil
		},
		OnServiceClient: func(client *ServiceClient) {
			if os.Getenv(hoSyncCallEnv) != "" {
				// A worker may call the supervisor from this callback, as the
				// daemon adapter does to publish ownership before claiming.
				cctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_, err := client.OwnershipUnion(cctx)
				cancel()
				if err != nil {
					ev("sync-call-error " + err.Error())
				} else {
					ev("sync-call-ok")
				}
			}
			if os.Getenv(hoPublishEnv) != "" {
				cctx, cancel := context.WithTimeout(context.Background(), time.Second)
				// A worker that holds a task reports it as a provider session.
				var running int64
				if os.Getenv(hoHoldTaskEnv) != "" || os.Getenv(hoHoldUniqueEnv) != "" {
					running = 1
				}
				err := client.PublishOwnership(cctx, OwnershipFacts{Seq: 1, Complete: true, RunningTasks: &running})
				cancel()
				if err != nil {
					ev("publish-error " + err.Error())
				}
			}
			if os.Getenv(hoFloodEnv) != "" {
				go hoFlood(label)
			}
			if trigger := os.Getenv(hoReloadEnv); trigger != "" {
				go hoRequestReload(client, trigger, label, ev)
			}
			task := os.Getenv(hoHoldTaskEnv)
			if u := os.Getenv(hoHoldUniqueEnv); u != "" {
				task = u + "-" + strconv.Itoa(os.Getpid())
			}
			if task == "" {
				return
			}
			go func() {
				if err := client.ReserveLocal(context.Background(), task, false); err != nil {
					ev("task-error " + err.Error())
					return
				}
				ev("task-start " + task)
				if os.Getenv(hoParkTaskEnv) != "" {
					if err := client.ParkTask(context.Background(), task); err != nil {
						ev("task-error " + err.Error())
						return
					}
					ev("task-parked " + task)
				}
				release := os.Getenv(hoReleaseEnv)
				for {
					if _, err := os.Stat(release); err == nil {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if err := client.ReleaseTask(context.Background(), task); err != nil {
					ev("task-error " + err.Error())
					return
				}
				ev("task-end " + task)
			}()
		},
		OnActivate: func(ctx context.Context, epoch uint64) error {
			if os.Getenv(hoActivateEnv) == "hang" {
				ev("activate-hang")
				select {}
			}
			ev("claim-on " + strconv.FormatUint(epoch, 10))
			return nil
		},
		OnQuiesce: func(ctx context.Context) (QuiescedPayload, error) {
			ev("claim-off")
			if os.Getenv(hoQuiesceEnv) == "slow" {
				d, _ := time.ParseDuration(os.Getenv(hoSlowForEnv))
				time.Sleep(d)
			}
			return QuiescedPayload{Settled: true}, nil
		},
		OnResume: func(ctx context.Context, epoch uint64) error {
			ev("claim-on " + strconv.FormatUint(epoch, 10))
			return nil
		},
		OnRetire: func() {
			ev("retire")
		},
		OnShutdown: func(ctx context.Context) error {
			ev("shutdown")
			hoMarker(label, "shutdown")
			return nil
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// hoRequestReload waits for the trigger file, then asks the supervisor for a
// handover and records each answer.
func hoRequestReload(client *ServiceClient, trigger, label string, ev func(string)) {
	for {
		if _, err := os.Stat(trigger); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	repeat, _ := strconv.Atoi(os.Getenv(hoReloadRepeatEnv))
	if repeat < 1 {
		repeat = 1
	}
	for i := 0; i < repeat; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res, err := client.RequestHandover(ctx)
		cancel()
		switch {
		case err != nil:
			ev("reload-error " + err.Error())
		case res.Requested:
			ev("reload-requested")
		default:
			ev("reload-declined " + res.Reason)
		}
	}
}

// hoFlood writes far more than the log can retain, plus one oversized line.
func hoFlood(label string) {
	line := strings.Repeat("x", 1000)
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(os.Stdout, "OUT %s flood %d %s\n", label, i, line)
		fmt.Fprintf(os.Stderr, "ERR %s flood %d %s\n", label, i, line)
	}
	fmt.Fprintf(os.Stdout, "OUT %s hugeline %s\n", label, strings.Repeat("y", 1<<20))
	hoMarker(label, "flood-done")
}

type hoEnvT struct {
	t       *testing.T
	exe     string
	digest  string
	home    string
	state   string
	events  string
	markers string
	release string
}

func newHoEnv(t *testing.T) *hoEnvT {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	id, err := VerifyBinaryFile(exe, "")
	if err != nil {
		t.Fatalf("VerifyBinaryFile: %v", err)
	}
	home := t.TempDir()
	e := &hoEnvT{
		t:       t,
		exe:     exe,
		digest:  id.Digest,
		home:    home,
		state:   filepath.Join(home, ".multica", "profiles", "handover"),
		events:  filepath.Join(home, "events.log"),
		markers: filepath.Join(home, "markers"),
		release: filepath.Join(home, "release"),
	}
	if err := os.MkdirAll(e.markers, 0o700); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *hoEnvT) workerEnv(label string, extra ...string) []string {
	env := []string{
		hoModeEnv + "=worker",
		hoLabelEnv + "=" + label,
		hoEventsEnv + "=" + e.events,
		hoMarkerDirEnv + "=" + e.markers,
		hoReleaseEnv + "=" + e.release,
		testSupervisorHomeEnv + "=" + e.home,
	}
	return append(env, extra...)
}

// target resets every behaviour knob the incumbent was given, so a candidate
// only misbehaves when the test says so.
func (e *hoEnvT) target(label string, extra ...string) Target {
	reset := []string{hoParkTaskEnv + "=", hoPublishEnv + "=", hoPrepareEnv + "=", hoQuiesceEnv + "=", hoActivateEnv + "=", hoHoldTaskEnv + "=", hoFloodEnv + "=", hoSyncCallEnv + "=", hoReloadEnv + "=", hoReloadRepeatEnv + "=", hoHoldUniqueEnv + "="}
	return Target{WorkerBinary: e.exe, ExpectedHash: e.digest, WorkerEnv: e.workerEnv(label, append(reset, extra...)...)}
}

func (e *hoEnvT) config(label string, extra ...string) Config {
	return Config{
		Profile:            "handover",
		StateDir:           e.state,
		WorkerBinary:       e.exe,
		ExpectedHash:       e.digest,
		WorkerArgs:         []string{"-test.run=^TestHandoverHelperMain$"},
		WorkerEnv:          e.workerEnv(label, extra...),
		CLIVersion:         "handover-sup",
		CLICommit:          strings.Repeat("e", 40),
		PrepareTimeout:     5 * time.Second,
		ShutdownTimeout:    5 * time.Second,
		AttemptTimeout:     4 * time.Second,
		MaxConcurrentTasks: 2,
	}
}

type hoRun struct {
	t      *testing.T
	sup    *Supervisor
	cancel context.CancelFunc
	errCh  chan error
}

// startHo runs a supervisor and waits for its first worker to be active.
func startHo(t *testing.T, cfg Config) *hoRun {
	t.Helper()
	sup, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &hoRun{t: t, sup: sup, cancel: cancel, errCh: make(chan error, 1)}
	go func() { r.errCh <- sup.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.errCh:
		case <-time.After(15 * time.Second):
		}
		hoKillStrayWorkers(t)
	})
	hoWait(t, 15*time.Second, "first worker active", func() bool {
		s := sup.Snapshot()
		return s.State == StateActive && s.ActiveWorker != nil
	})
	return r
}

func (r *hoRun) stop() error {
	r.cancel()
	select {
	case err := <-r.errCh:
		r.errCh <- err
		return err
	case <-time.After(20 * time.Second):
		r.t.Fatal("supervisor did not stop")
	}
	return nil
}

func hoWait(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", d, what)
}

func (r *hoRun) waitReceipt(n int, d time.Duration) HandoverReceipt {
	r.t.Helper()
	var rec HandoverReceipt
	hoWait(r.t, d, fmt.Sprintf("handover receipt #%d", n), func() bool {
		hs := r.sup.Snapshot().Handovers
		if len(hs) >= n {
			rec = hs[n-1]
			return true
		}
		return false
	})
	return rec
}

// hoWorkerPIDs lists live helper workers that are children of this process.
func hoWorkerPIDs(t *testing.T) []int {
	t.Helper()
	ents, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	me := os.Getpid()
	var pids []int
	for _, ent := range ents {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + ent.Name() + "/stat")
		if err != nil {
			continue
		}
		s := string(stat)
		rp := strings.LastIndexByte(s, ')')
		if rp < 0 {
			continue
		}
		fields := strings.Fields(s[rp+1:])
		if len(fields) < 2 || fields[0] == "Z" {
			continue
		}
		if ppid, _ := strconv.Atoi(fields[1]); ppid != me {
			continue
		}
		cmd, _ := os.ReadFile("/proc/" + ent.Name() + "/cmdline")
		if strings.Contains(string(cmd), "TestHandoverHelperMain") {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	return pids
}

func hoKillStrayWorkers(t *testing.T) {
	for _, pid := range hoWorkerPIDs(t) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func hoAlive(id ProcessIdentity) bool {
	cur, err := ReadProcessIdentity(id.PID)
	return err == nil && id.Matches(cur)
}

type hoEvent struct{ label, event string }

func hoReadEvents(t *testing.T, path string) []hoEvent {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	defer f.Close()
	var out []hoEvent
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		label, ev, _ := strings.Cut(sc.Text(), " ")
		out = append(out, hoEvent{label, ev})
	}
	return out
}

func hoHas(evs []hoEvent, label, prefix string) bool {
	for _, e := range evs {
		if e.label == label && strings.HasPrefix(e.event, prefix) {
			return true
		}
	}
	return false
}

func hoCount(evs []hoEvent, label, prefix string) int {
	n := 0
	for _, e := range evs {
		if e.label == label && strings.HasPrefix(e.event, prefix) {
			n++
		}
	}
	return n
}

// hoNeverTwoClaimers fails when two workers were claiming at once.
func hoNeverTwoClaimers(t *testing.T, evs []hoEvent) {
	t.Helper()
	on := map[string]bool{}
	for i, e := range evs {
		switch {
		case strings.HasPrefix(e.event, "claim-on"):
			for other, v := range on {
				if v && other != e.label {
					t.Fatalf("event %d: %s started claiming while %s still claimed: %v", i, e.label, other, evs)
				}
			}
			on[e.label] = true
		case e.event == "claim-off":
			on[e.label] = false
		}
	}
}

func hoWaitEvent(t *testing.T, path, label, prefix string) {
	t.Helper()
	hoWait(t, 15*time.Second, label+" "+prefix, func() bool {
		return hoHas(hoReadEvents(t, path), label, prefix)
	})
}

func hoReleaseTasks(t *testing.T, e *hoEnvT) {
	t.Helper()
	if err := os.WriteFile(e.release, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A planned swap hands control to the candidate, keeps the old task and its
// budget charge alive in a drainer, never lets two workers claim at once, and
// retires the drainer only after its task ends.
func TestHandoverPromotesCandidateAndOldTaskSurvives(t *testing.T) {
	e := newHoEnv(t)
	r := startHo(t, e.config("A", hoHoldTaskEnv+"=task-A"))
	incumbent := r.sup.Snapshot().ActiveWorker
	hoWaitEvent(t, e.events, "A", "task-start")

	if err := r.sup.RequestHandover(e.target("B")); err != nil {
		t.Fatalf("RequestHandover: %v", err)
	}
	rec := r.waitReceipt(1, 20*time.Second)
	if rec.Outcome != HandoverCompleted {
		t.Fatalf("outcome = %q (%s), want completed", rec.Outcome, rec.Reason)
	}
	if rec.ActiveAfter <= 0 || rec.ActiveAfter >= 4*time.Second || rec.QuiescedAfter <= 0 || rec.QuiescedAfter > rec.ActiveAfter {
		t.Fatalf("handover timings quiesced=%s active=%s, want 0 < quiesced <= active < 4s", rec.QuiescedAfter, rec.ActiveAfter)
	}

	snap := r.sup.Snapshot()
	if snap.ActiveWorker == nil || snap.ActiveWorker.GenerationID == incumbent.GenerationID {
		t.Fatalf("active worker did not change: %+v", snap.ActiveWorker)
	}
	if snap.Drainer == nil || snap.Drainer.GenerationID != incumbent.GenerationID {
		t.Fatalf("incumbent is not the drainer: %+v", snap.Drainer)
	}
	if snap.Epoch != 2 || snap.ActiveWorker.Epoch != 2 {
		t.Fatalf("epoch = %d (worker %d), want 2", snap.Epoch, snap.ActiveWorker.Epoch)
	}
	if got := len(hoWorkerPIDs(t)); got != 2 {
		t.Fatalf("worker processes = %d, want exactly 2 while draining", got)
	}
	if !hoAlive(incumbent.Process) {
		t.Fatal("old worker died during planned swap")
	}
	if b := r.sup.Budget().Snapshot(); b.ActiveTotal != 1 {
		t.Fatalf("old task budget charge = %d, want 1 retained by the drainer", b.ActiveTotal)
	}
	evs := hoReadEvents(t, e.events)
	if hoHas(evs, "A", "task-end") || hoHas(evs, "A", "shutdown") {
		t.Fatalf("old task or old worker ended during the swap: %v", evs)
	}
	hoNeverTwoClaimers(t, evs)
	// The commit tells the old incumbent, and only it, that it is a drainer.
	hoWait(t, 5*time.Second, "old worker told to retire", func() bool { return hoHas(hoReadEvents(t, e.events), "A", "retire") })
	if hoHas(evs, "B", "retire") {
		t.Fatalf("the new active worker was told to retire: %v", evs)
	}

	hoReleaseTasks(t, e)
	hoWait(t, 15*time.Second, "drainer retirement", func() bool { return r.sup.Snapshot().Drainer == nil })
	if hoAlive(incumbent.Process) {
		t.Fatal("drainer process still alive after retirement")
	}
	evs = hoReadEvents(t, e.events)
	if !hoHas(evs, "A", "task-end") || !hoHas(evs, "A", "shutdown") {
		t.Fatalf("drainer must finish its task then run cleanup: %v", evs)
	}
	if got := hoCount(evs, "A", "shutdown"); got != 1 {
		t.Fatalf("drainer cleanup ran %d times, want once", got)
	}
	if got := len(hoWorkerPIDs(t)); got != 1 {
		t.Fatalf("worker processes after retirement = %d, want 1", got)
	}
	if r.sup.Budget().Snapshot().ActiveTotal != 0 {
		t.Fatal("budget still charged after drainer retired")
	}
	hoNeverTwoClaimers(t, evs)
}

// A candidate that cannot start, hangs, reports not-ready or fails the digest
// check is reaped alone. The incumbent never hears about it.
// A worker's reply reader must run before OnServiceClient: the callback may
// call the supervisor and wait for the answer, for the incumbent after the first
// activation and for a candidate after a handover.
func TestHandoverServiceCallInOnServiceClientIsAnswered(t *testing.T) {
	e := newHoEnv(t)
	r := startHo(t, e.config("A", hoSyncCallEnv+"=1"))
	hoWait(t, 5*time.Second, "incumbent service call", func() bool {
		evs := hoReadEvents(t, e.events)
		return hoHas(evs, "A", "sync-call-ok") || hoCount(evs, "A", "sync-call-error") > 0
	})
	if err := r.sup.RequestHandover(e.target("B", hoSyncCallEnv+"=1")); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("outcome = %q (%s), want completed", rec.Outcome, rec.Reason)
	}
	hoWait(t, 5*time.Second, "candidate service call", func() bool {
		evs := hoReadEvents(t, e.events)
		return hoHas(evs, "B", "sync-call-ok") || hoCount(evs, "B", "sync-call-error") > 0
	})
	evs := hoReadEvents(t, e.events)
	for _, label := range []string{"A", "B"} {
		if !hoHas(evs, label, "sync-call-ok") {
			t.Fatalf("worker %s's service call from OnServiceClient was not answered: %v", label, evs)
		}
	}
}

func TestHandoverAbortsUnusableCandidateWithoutTouchingIncumbent(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Target)
		reason string
	}{
		{"startup crash", func(tg *Target) { tg.WorkerEnv = append(tg.WorkerEnv, hoPrepareEnv+"=crash") }, "prepare"},
		{"prepare timeout", func(tg *Target) { tg.WorkerEnv = append(tg.WorkerEnv, hoPrepareEnv+"=hang") }, "prepare"},
		{"not ready", func(tg *Target) { tg.WorkerEnv = append(tg.WorkerEnv, hoPrepareEnv+"=notready") }, "ready"},
		{"bad digest", func(tg *Target) { tg.ExpectedHash = strings.Repeat("0", 64) }, "digest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newHoEnv(t)
			cfg := e.config("A")
			cfg.PrepareTimeout = 1500 * time.Millisecond
			r := startHo(t, cfg)
			incumbent := r.sup.Snapshot().ActiveWorker

			bad := e.target("B")
			tc.mutate(&bad)
			if err := r.sup.RequestHandover(bad); err != nil {
				t.Fatalf("RequestHandover: %v", err)
			}
			rec := r.waitReceipt(1, 15*time.Second)
			if rec.Outcome != HandoverAbortedPrepare || !strings.Contains(strings.ToLower(rec.Reason), tc.reason) {
				t.Fatalf("receipt = %q / %q, want aborted_prepare mentioning %q", rec.Outcome, rec.Reason, tc.reason)
			}
			snap := r.sup.Snapshot()
			if snap.State != StateActive || snap.Epoch != 1 || snap.ActiveWorker.GenerationID != incumbent.GenerationID {
				t.Fatalf("incumbent changed after aborted prepare: %+v", snap)
			}
			if snap.Candidate != nil || snap.Drainer != nil {
				t.Fatalf("leftover candidate/drainer: %+v / %+v", snap.Candidate, snap.Drainer)
			}
			if got := len(hoWorkerPIDs(t)); got != 1 {
				t.Fatalf("worker processes = %d, want only the incumbent", got)
			}
			evs := hoReadEvents(t, e.events)
			if hoHas(evs, "A", "claim-off") || hoHas(evs, "B", "claim-on") {
				t.Fatalf("incumbent was quiesced or candidate claimed: %v", evs)
			}

			// The failure must not wedge later handovers.
			if err := r.sup.RequestHandover(e.target("C")); err != nil {
				t.Fatalf("second RequestHandover: %v", err)
			}
			if rec := r.waitReceipt(2, 20*time.Second); rec.Outcome != HandoverCompleted {
				t.Fatalf("follow-up handover = %q (%s)", rec.Outcome, rec.Reason)
			}
			hoNeverTwoClaimers(t, hoReadEvents(t, e.events))
		})
	}
}

// An incumbent that answers Quiesce after the attempt deadline is not
// replaced. Once its late answer settles the claim boundary, it resumes.
func TestHandoverQuiesceTimeoutKeepsIncumbentAndResumesAfterSettlement(t *testing.T) {
	e := newHoEnv(t)
	cfg := e.config("A", hoQuiesceEnv+"=slow", hoSlowForEnv+"=2500ms")
	cfg.AttemptTimeout = 800 * time.Millisecond
	r := startHo(t, cfg)
	incumbent := r.sup.Snapshot().ActiveWorker

	if err := r.sup.RequestHandover(e.target("B")); err != nil {
		t.Fatal(err)
	}
	rec := r.waitReceipt(1, 20*time.Second)
	if rec.Outcome != HandoverRolledBack || !strings.Contains(strings.ToLower(rec.Reason), "quiesce") {
		t.Fatalf("receipt = %q / %q, want rolled_back citing quiesce", rec.Outcome, rec.Reason)
	}
	snap := r.sup.Snapshot()
	if snap.State != StateActive || snap.ActiveWorker.GenerationID != incumbent.GenerationID {
		t.Fatalf("incumbent not active after rollback: %+v", snap)
	}
	if snap.Epoch <= 1 {
		t.Fatalf("resume must run under a fresh epoch, got %d", snap.Epoch)
	}
	if snap.Candidate != nil || snap.Drainer != nil {
		t.Fatalf("leftover worker: %+v / %+v", snap.Candidate, snap.Drainer)
	}
	evs := hoReadEvents(t, e.events)
	if hoHas(evs, "B", "claim-on") {
		t.Fatalf("candidate claimed although quiescence was never proven: %v", evs)
	}
	if got := hoCount(evs, "A", "claim-on"); got != 2 {
		t.Fatalf("incumbent claim-on count = %d, want 2 (start, resume): %v", got, evs)
	}
	hoNeverTwoClaimers(t, evs)
	if got := len(hoWorkerPIDs(t)); got != 1 {
		t.Fatalf("worker processes = %d, want 1", got)
	}
}

// A candidate that never sends the Active ACK is revoked, reaped, and the
// incumbent resumes under a newer epoch; the swap is a failed attempt.
func TestHandoverMissingActiveAckRevokesCandidateAndResumesIncumbent(t *testing.T) {
	e := newHoEnv(t)
	cfg := e.config("A")
	cfg.AttemptTimeout = time.Second
	r := startHo(t, cfg)
	incumbent := r.sup.Snapshot().ActiveWorker

	if err := r.sup.RequestHandover(e.target("B", hoActivateEnv+"=hang")); err != nil {
		t.Fatal(err)
	}
	rec := r.waitReceipt(1, 20*time.Second)
	if rec.Outcome != HandoverRolledBack || !strings.Contains(strings.ToLower(rec.Reason), "active") {
		t.Fatalf("receipt = %q / %q, want rolled_back citing the missing active ack", rec.Outcome, rec.Reason)
	}
	snap := r.sup.Snapshot()
	if snap.State != StateActive || snap.ActiveWorker.GenerationID != incumbent.GenerationID {
		t.Fatalf("incumbent not active after rollback: %+v", snap)
	}
	if snap.Epoch < 3 || snap.ActiveWorker.Epoch != snap.Epoch {
		t.Fatalf("epoch = %d (worker %d): the candidate's epoch 2 must be revoked by a newer one", snap.Epoch, snap.ActiveWorker.Epoch)
	}
	if snap.Candidate != nil || snap.Drainer != nil {
		t.Fatalf("leftover worker: %+v / %+v", snap.Candidate, snap.Drainer)
	}
	evs := hoReadEvents(t, e.events)
	if hoHas(evs, "B", "claim-on") {
		t.Fatalf("revoked candidate claimed: %v", evs)
	}
	if hoHas(evs, "A", "retire") {
		t.Fatalf("a rolled-back incumbent was told to retire: %v", evs)
	}
	hoNeverTwoClaimers(t, evs)
	hoWait(t, 10*time.Second, "candidate reaped", func() bool { return len(hoWorkerPIDs(t)) == 1 })
}

// While one worker drains, any number of new targets collapse to the latest,
// and the process count never exceeds incumbent plus one.
func TestHandoverCoalescesRapidTargetsToLatestWithTwoWorkerCap(t *testing.T) {
	e := newHoEnv(t)
	r := startHo(t, e.config("A", hoHoldTaskEnv+"=task-A"))
	hoWaitEvent(t, e.events, "A", "task-start")

	var maxWorkers int
	var mu sync.Mutex
	stopSample := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stopSample:
				return
			case <-time.After(5 * time.Millisecond):
				n := len(hoWorkerPIDs(t))
				mu.Lock()
				if n > maxWorkers {
					maxWorkers = n
				}
				mu.Unlock()
			}
		}
	}()

	if err := r.sup.RequestHandover(e.target("B")); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("first handover = %q (%s)", rec.Outcome, rec.Reason)
	}
	for _, label := range []string{"C", "D", "E"} {
		if err := r.sup.RequestHandover(e.target(label)); err != nil {
			t.Fatal(err)
		}
	}
	snap := r.sup.Snapshot()
	if snap.PendingTarget == nil || !containsEnv(snap.PendingTarget.WorkerEnv, hoLabelEnv+"=E") {
		t.Fatalf("pending target = %+v, want the latest (E)", snap.PendingTarget)
	}
	time.Sleep(500 * time.Millisecond)
	if got := len(hoWorkerPIDs(t)); got != 2 {
		t.Fatalf("worker processes = %d while A drains, want 2 (no third worker)", got)
	}
	if hoHas(hoReadEvents(t, e.events), "C", "") || hoHas(hoReadEvents(t, e.events), "D", "") {
		t.Fatal("superseded targets were started")
	}

	hoReleaseTasks(t, e)
	hoWait(t, 20*time.Second, "latest target active", func() bool {
		s := r.sup.Snapshot()
		return s.PendingTarget == nil && s.Candidate == nil && s.ActiveWorker != nil && s.ActiveWorker.Epoch == 3
	})
	hoWait(t, 15*time.Second, "all drainers retired", func() bool { return r.sup.Snapshot().Drainer == nil })
	close(stopSample)
	<-sampled
	mu.Lock()
	defer mu.Unlock()
	if maxWorkers > 2 {
		t.Fatalf("observed %d worker processes at once, want at most 2", maxWorkers)
	}
	evs := hoReadEvents(t, e.events)
	if hoHas(evs, "C", "") || hoHas(evs, "D", "") {
		t.Fatalf("superseded targets ran: %v", evs)
	}
	if !hoHas(evs, "E", "claim-on 3") {
		t.Fatalf("latest target never claimed under epoch 3: %v", evs)
	}
	var superseded int
	for _, h := range r.sup.Snapshot().Handovers {
		if h.Outcome == HandoverSuperseded {
			superseded++
		}
	}
	if superseded != 2 {
		t.Fatalf("superseded receipts = %d, want 2 (C and D)", superseded)
	}
	hoNeverTwoClaimers(t, evs)
}

func containsEnv(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

// A maintenance hold forbids activation; the target waits and runs on release.
func TestHandoverWaitsForMaintenanceHold(t *testing.T) {
	e := newHoEnv(t)
	r := startHo(t, e.config("A"))
	r.sup.SetMaintenance(true)
	if err := r.sup.RequestHandover(e.target("B")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	snap := r.sup.Snapshot()
	if !snap.Maintenance || snap.PendingTarget == nil || snap.Candidate != nil || len(snap.Handovers) != 0 {
		t.Fatalf("maintenance hold did not park the target: %+v", snap)
	}
	if got := len(hoWorkerPIDs(t)); got != 1 {
		t.Fatalf("worker processes = %d during maintenance hold, want 1", got)
	}
	r.sup.SetMaintenance(false)
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("handover after release = %q (%s)", rec.Outcome, rec.Reason)
	}
	hoNeverTwoClaimers(t, hoReadEvents(t, e.events))
}

// Stop while a candidate is still preparing: the unused candidate is aborted,
// the incumbent runs its cleanup, nothing is left behind.
func TestHandoverStopDuringPrepareAbortsCandidateAndCleansIncumbent(t *testing.T) {
	e := newHoEnv(t)
	cfg := e.config("A")
	cfg.PrepareTimeout = 30 * time.Second
	r := startHo(t, cfg)
	if err := r.sup.RequestHandover(e.target("B", hoPrepareEnv+"=hang")); err != nil {
		t.Fatal(err)
	}
	hoWait(t, 10*time.Second, "candidate process", func() bool { return len(hoWorkerPIDs(t)) == 2 })

	if err := r.stop(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
	if got := len(hoWorkerPIDs(t)); got != 0 {
		t.Fatalf("worker processes after stop = %d, want 0", got)
	}
	if _, err := os.Stat(filepath.Join(e.markers, "A-shutdown")); err != nil {
		t.Fatalf("incumbent did not run cleanup: %v", err)
	}
	lock, err := acquireExclusiveLock(filepath.Join(e.state, "daemon.lock"))
	if err != nil {
		t.Fatalf("profile lock still held after stop: %v", err)
	}
	lock.Close()
}

// Stop while a drainer still holds a task: every worker gets its cleanup.
func TestHandoverStopCleansActiveWorkerAndTaskBearingDrainer(t *testing.T) {
	e := newHoEnv(t)
	r := startHo(t, e.config("A", hoHoldTaskEnv+"=task-A"))
	hoWaitEvent(t, e.events, "A", "task-start")
	if err := r.sup.RequestHandover(e.target("B")); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("handover = %q (%s)", rec.Outcome, rec.Reason)
	}
	if err := r.stop(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
	for _, label := range []string{"A", "B"} {
		if _, err := os.Stat(filepath.Join(e.markers, label+"-shutdown")); err != nil {
			t.Fatalf("worker %s did not run cleanup on stop: %v", label, err)
		}
	}
	if got := len(hoWorkerPIDs(t)); got != 0 {
		t.Fatalf("worker processes after stop = %d, want 0", got)
	}
}

func hoLogFiles(t *testing.T, logPath string) []string {
	t.Helper()
	// lumberjack names backups <name>-<timestamp><ext>.
	files, err := filepath.Glob(strings.TrimSuffix(logPath, filepath.Ext(logPath)) + "*")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return files
}

func hoReadLog(t *testing.T, logPath string) []string {
	t.Helper()
	var lines []string
	for _, f := range hoLogFiles(t, logPath) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.Split(string(b), "\n")...)
	}
	return lines
}

// Both generations' stdout and stderr reach one tagged log, and a flooding
// worker cannot grow it past its bound, wedge the supervisor or be blocked.
func TestHandoverLogFanInRetainsBothStreamsAndBoundsOverload(t *testing.T) {
	e := newHoEnv(t)
	logPath := filepath.Join(e.home, "daemon.log")
	cfg := e.config("A", hoHoldTaskEnv+"=task-A")
	cfg.LogPath = logPath
	cfg.LogMaxMegabytes = 1
	cfg.LogMaxBackups = 2
	cfg.LogMaxLineBytes = 4096
	r := startHo(t, cfg)
	incumbent := r.sup.Snapshot().ActiveWorker
	hoWaitEvent(t, e.events, "A", "task-start")

	if err := r.sup.RequestHandover(e.target("B")); err != nil {
		t.Fatal(err)
	}
	if rec := r.waitReceipt(1, 20*time.Second); rec.Outcome != HandoverCompleted {
		t.Fatalf("handover = %q (%s)", rec.Outcome, rec.Reason)
	}
	candidate := r.sup.Snapshot().ActiveWorker

	hoWait(t, 10*time.Second, "boot lines from both generations", func() bool {
		joined := strings.Join(hoReadLog(t, logPath), "\n")
		for _, want := range []struct{ gen, stream, text string }{
			{incumbent.GenerationID, "stdout", "OUT A boot"},
			{incumbent.GenerationID, "stderr", "ERR A boot"},
			{candidate.GenerationID, "stdout", "OUT B boot"},
			{candidate.GenerationID, "stderr", "ERR B boot"},
		} {
			found := false
			for _, line := range strings.Split(joined, "\n") {
				if strings.Contains(line, "gen="+want.gen) && strings.Contains(line, "stream="+want.stream) && strings.Contains(line, want.text) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	})

	// Overload: restart a flooding generation (C) and watch health meanwhile.
	hoReleaseTasks(t, e)
	hoWait(t, 15*time.Second, "A retired", func() bool { return r.sup.Snapshot().Drainer == nil })
	if err := r.sup.RequestHandover(e.target("C", hoFloodEnv+"=1")); err != nil {
		t.Fatal(err)
	}
	port := r.sup.Snapshot().HealthPort
	healthy := true
	client := &http.Client{Timeout: time.Second}
	floodDone := filepath.Join(e.markers, "C-flood-done")
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(floodDone); err == nil {
			break
		}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err != nil {
			healthy = false
			break
		}
		resp.Body.Close()
		time.Sleep(50 * time.Millisecond)
	}
	if !healthy {
		t.Fatal("supervisor health stopped answering during the flood")
	}
	if _, err := os.Stat(floodDone); err != nil {
		t.Fatal("flooding worker was blocked by log fan-in and never finished writing")
	}

	// lumberjack trims old backups asynchronously after each rotation, so the
	// bound holds once it settles.
	limit := int64(3<<20) + 64<<10
	var total int64
	hoWait(t, 15*time.Second, "retained log within its bound", func() bool {
		total = 0
		for _, f := range hoLogFiles(t, logPath) {
			if st, err := os.Stat(f); err == nil {
				total += st.Size()
			}
		}
		return total <= limit
	})
	for _, line := range hoReadLog(t, logPath) {
		if len(line) > 4096+512 {
			t.Fatalf("retained a %d byte line, want truncation near 4096", len(line))
		}
	}
	if len(hoLogFiles(t, logPath)) < 2 {
		t.Fatal("flood did not rotate the log; the bound was not exercised")
	}
}

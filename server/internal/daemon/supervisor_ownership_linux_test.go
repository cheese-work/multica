//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// overlapPair is two worker generations of one profile served by one real
// supervisor over real socketpairs: "active" is the generation that talks to
// the server, "old" is the draining one that still owns task-old.
type overlapPair struct {
	sup       *supervisor.Supervisor
	active    *Daemon
	old       *Daemon
	activeCli *supervisor.ServiceClient
	oldCli    *supervisor.ServiceClient
	server    *httptest.Server
	claims    *claimBodyRecorder
	status    *taskStatusServer
	orphans   *orphanRecorder
}

type taskStatusServer struct {
	mu     sync.Mutex
	status map[string]string
	polls  map[string]int
}

func (s *taskStatusServer) set(taskID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status[taskID] = status
}

type orphanRecorder struct {
	mu  sync.Mutex
	ids []string
}

func (o *orphanRecorder) record(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ids = append(o.ids, id)
}

func (o *orphanRecorder) calls() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.ids)
}

func newOverlapPair(t *testing.T) *overlapPair {
	t.Helper()
	p := &overlapPair{
		claims:  &claimBodyRecorder{},
		status:  &taskStatusServer{status: map[string]string{}, polls: map[string]int{}},
		orphans: &orphanRecorder{},
	}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/recover-orphans"):
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/daemon/runtimes/"), "/")
			p.orphans.record(parts[0])
			_, _ = io.WriteString(w, `{"orphaned":0,"retried":0}`)
		case r.URL.Path == "/api/daemon/register":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(RegisterResponse{
				Runtimes: []Runtime{{ID: "rt-1", Name: "Claude", Provider: "claude", Status: "online"}},
			})
		case strings.HasPrefix(r.URL.Path, "/api/daemon/tasks/") && strings.HasSuffix(r.URL.Path, "/status"):
			id := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/daemon/tasks/"), "/")[0]
			p.status.mu.Lock()
			p.status.polls[id]++
			st := p.status.status[id]
			p.status.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"status": st})
		case strings.HasSuffix(r.URL.Path, "/claim") || strings.Contains(r.URL.Path, "tasks/claim"):
			p.claims.handler(w, r)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(p.server.Close)
	p.startSupervisor(t, p.server.URL, p.server.URL)
	p.claims.failN.Store(0)
	return p
}

// startSupervisor starts one supervisor and the old and active generations,
// each talking to its own server URL.
func (p *overlapPair) startSupervisor(t *testing.T, oldURL, activeURL string) {
	t.Helper()
	var err error
	p.sup, err = supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 8})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p.old, p.oldCli = p.startGeneration(t, ctx, "gen-old", oldURL)
	p.active, p.activeCli = p.startGeneration(t, ctx, "gen-active", activeURL)
}

func (p *overlapPair) startGeneration(t *testing.T, ctx context.Context, gen, serverURL string) (*Daemon, *supervisor.ServiceClient) {
	t.Helper()
	workerSide, supervisorSide, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- p.sup.ServeWorkerBudget(ctx, gen, 1, supervisorSide) }()
	client := supervisor.NewServiceClient(workerSide, gen, 1)
	client.Start()
	t.Cleanup(func() {
		client.Close()
		<-served
		supervisorSide.Close()
	})
	d := New(Config{
		WorkerMode: true, BudgetClient: client, ServerBaseURL: serverURL,
		DaemonID: "overlap-test", MaxConcurrentTasks: 8, HeartbeatInterval: time.Hour,
	}, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: overlapLogLevel()})))
	return d, client
}

// own makes the generation hold taskID the way a claimed task does: the
// supervisor charges it and the worker tracks it.
func (p *overlapPair) own(t *testing.T, d *Daemon, c *supervisor.ServiceClient, taskID string) {
	t.Helper()
	res, ok, err := c.Reserve(context.Background(), 1)
	if err != nil || !ok {
		t.Fatalf("reserve: ok=%v err=%v", ok, err)
	}
	if _, err := c.CommitClaim(context.Background(), res.ID, []supervisor.BudgetTaskSpec{{TaskID: taskID}}); err != nil {
		t.Fatal(err)
	}
	d.holdTask(taskID)
}

func TestOverlapClaimRecoverySuppressedUntilPeerSnapshotArrives(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.old, p.oldCli, "task-old")

	// A claim whose response was lost: recovery is pending on the active worker.
	p.active.markClaimRecoveryPending()

	// The old generation has not published a snapshot. Its facts are unknown,
	// not empty, so the held list cannot be proven complete.
	if held, ok := p.active.claimRecoveryHeldTaskIDs(); ok {
		t.Fatalf("recovery must stay suppressed without the peer snapshot, got held=%v", held)
	}

	p.old.publishOwnership(context.Background())
	held, ok := p.active.claimRecoveryHeldTaskIDs()
	if !ok || !slices.Equal(held, []string{"task-old"}) {
		t.Fatalf("held list must carry the draining generation's task, got ok=%v held=%v", ok, held)
	}
}

func TestOverlapClaimNeverReachesServerWithIncompleteHeldList(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.old, p.oldCli, "task-old")
	p.claims.failN.Store(1) // the first claim fails after the server may have committed

	claim := func() {
		t.Helper()
		if _, err := p.active.claimTasksWSFirst(context.Background(), "overlap-test", []string{"rt-1"}, 1, nil); err != nil {
			// The injected failure is expected on the first call only.
			if !strings.Contains(err.Error(), "500") {
				t.Fatalf("claim: %v", err)
			}
		}
	}
	claim()
	claim() // recovery pending, peer silent: a plain claim, no held list
	if _, ok := heldTaskIDsOf(t, p.claims.body(t, 1)); ok {
		t.Fatal("claim sent a held list that omits the silent peer's tasks")
	}

	p.old.publishOwnership(context.Background())
	claim()
	held, ok := heldTaskIDsOf(t, p.claims.body(t, 2))
	if !ok || !slices.Equal(held, []string{"task-old"}) {
		t.Fatalf("recovery claim held_task_ids = %v (present=%v), want [task-old]", held, ok)
	}
}

func TestOverlapPeerClaimInFlightSuppressesRecovery(t *testing.T) {
	p := newOverlapPair(t)
	p.old.publishOwnership(context.Background())
	res, ok, err := p.oldCli.Reserve(context.Background(), 1)
	if err != nil || !ok {
		t.Fatalf("reserve: %v %v", ok, err)
	}
	p.active.markClaimRecoveryPending()
	if held, ok := p.active.claimRecoveryHeldTaskIDs(); ok {
		t.Fatalf("a peer claim in flight may own tasks nobody has seen; held=%v", held)
	}
	if err := p.oldCli.Abandon(context.Background(), res.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.active.claimRecoveryHeldTaskIDs(); !ok {
		t.Fatal("recovery must resume once the peer claim settles")
	}
}

func TestOverlapHeartbeatAdvertisesUnionLiveSet(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.old, p.oldCli, "task-old")

	// Unknown peer facts: the heartbeat must not vouch for what is missing.
	if req := p.active.heartbeatRequest("rt-1"); req.LiveTaskIDs != nil {
		t.Fatalf("heartbeat vouched for a live set while the peer is silent: %v", *req.LiveTaskIDs)
	}

	p.old.publishOwnership(context.Background())
	req := p.active.heartbeatRequest("rt-1")
	if req.LiveTaskIDs == nil || !slices.Contains(*req.LiveTaskIDs, "task-old") {
		t.Fatalf("heartbeat live set must include the draining generation's task, got %v", req.LiveTaskIDs)
	}
	if req.InFlightTasks == nil || *req.InFlightTasks != 1 {
		t.Fatalf("heartbeat in-flight must count the draining generation's task, got %v", req.InFlightTasks)
	}
}

func TestOverlapUncertainCleanupMakesPeerFactsIncomplete(t *testing.T) {
	p := newOverlapPair(t)
	p.old.publishOwnership(context.Background())
	p.active.markClaimRecoveryPending()
	if _, ok := p.active.claimRecoveryHeldTaskIDs(); !ok {
		t.Fatal("complete peer must not block recovery")
	}

	// The draining worker loses track of a process it cannot confirm dead.
	p.old.markCleanupUnconfirmed()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := p.active.claimRecoveryHeldTaskIDs(); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("uncertain peer cleanup must suppress recovery")
}

func TestOverlapRecoverOrphansSkippedWhileAnotherGenerationLives(t *testing.T) {
	p := newOverlapPair(t)
	ctx := context.Background()

	// Re-registration after the server deleted the runtime (runtimeGone) and a
	// workspace resync both end in recover-orphans, which hard-fails the old
	// generation's running task. Neither may call it during overlap.
	p.active.recoverOrphans(ctx, "rt-1")
	if got := p.orphans.calls(); len(got) != 0 {
		t.Fatalf("recover-orphans called during overlap: %v", got)
	}
}

func TestOverlapRunTimeGoneRegistrationDoesNotRecoverOrphans(t *testing.T) {
	t.Cleanup(stubAgentVersion(t))
	p := newOverlapPair(t)
	d := p.active
	d.cfg.Agents = map[string]AgentEntry{"claude": {Path: "/usr/bin/true"}}
	stubAgentProbe(t, d.cfg.Agents)
	agents := d.cfg.Agents
	d.agentsAvailable.Store(&agents)
	d.workspaces["ws-1"] = &workspaceState{workspaceID: "ws-1", runtimeIDs: []string{"rt-old"}}
	d.runtimeIndex["rt-old"] = Runtime{ID: "rt-old"}
	p.own(t, p.old, p.oldCli, "task-old")

	d.handleRuntimeGone("rt-old")

	if _, ok := d.runtimeIndex["rt-1"]; !ok {
		t.Fatal("runtime was not re-registered")
	}
	if got := p.orphans.calls(); len(got) != 0 {
		t.Fatalf("runtimeGone re-registration recovered orphans during overlap: %v", got)
	}
}

func TestOverlapRecoverOrphansRunsOnceNoOtherGenerationSurvives(t *testing.T) {
	p := newOverlapPair(t)
	// The old generation exits: its socket closes and the supervisor forgets it.
	p.oldCli.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if u := p.sup.Ownership().Union(p.sup.Budget(), "gen-active"); len(u.Generations) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.active.recoverOrphans(context.Background(), "rt-1")
	if got := p.orphans.calls(); !slices.Equal(got, []string{"rt-1"}) {
		t.Fatalf("cold recovery must run once the supervisor proves no survivor, got %v", got)
	}
}

func TestOverlapTerminalHintReachesOwnerNotRoutingGeneration(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.old, p.oldCli, "task-old")
	p.status.set("task-old", "running")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The owner's watcher polls only once a minute: a prompt answer proves the
	// hint, not the poll, woke it.
	cancelled := p.old.watchTaskCancellation(ctx, "task-old", time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// The active worker owns the WebSocket, so the server's hint lands here.
	activeWatch, unsub := p.active.taskTerminalSignals.subscribe("task-old")
	defer unsub()

	p.status.set("task-old", "cancelled")
	p.active.dispatchTaskSignal(supervisor.SignalTaskTerminal, "task-old")

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation hint was not routed to the generation that owns the task")
	}
	select {
	case <-activeWatch:
		t.Fatal("hint stayed with the generation that does not own the task")
	default:
	}
}

func TestOverlapSupplementHintRoutesToOwner(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.old, p.oldCli, "task-old")
	got := make(chan struct{}, 1)
	ch, unsub := p.old.taskSupplementSignals.subscribe("task-old")
	defer unsub()
	go func() {
		<-ch
		got <- struct{}{}
	}()
	p.active.dispatchTaskSignal(supervisor.SignalTaskSupplement, "task-old")
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("steering hint was not routed to the generation that owns the task")
	}
}

func TestOverlapHintForLocalTaskStaysLocal(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.active, p.activeCli, "task-active")
	ch, unsub := p.active.taskTerminalSignals.subscribe("task-active")
	defer unsub()
	p.active.dispatchTaskSignal(supervisor.SignalTaskTerminal, "task-active")
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("hint for a locally owned task was lost")
	}
}

// The server pushes hints over the active generation's WebSocket. A terminal
// hint for a task the draining generation owns must wake that generation's
// watcher, which polls only once a minute.
func TestOverlapWebSocketTerminalHintWakesDrainingOwner(t *testing.T) {
	p := newOverlapPair(t)
	p.own(t, p.old, p.oldCli, "task-old")
	p.status.set("task-old", "running")

	upgrader := websocket.Upgrader{}
	send := make(chan string)
	done := make(chan struct{})
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			select {
			case kind := <-send:
				payload, _ := json.Marshal(protocol.TaskAvailablePayload{RuntimeID: "rt-1", TaskID: "task-old"})
				_ = conn.WriteJSON(protocol.Message{Type: kind, Payload: payload})
			case <-done:
				return
			}
		}
	}))
	defer ws.Close()
	defer close(done)
	p.active.cfg.ServerBaseURL = ws.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := p.old.watchTaskCancellation(ctx, "task-old", time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go func() {
		_, _ = p.active.runTaskWakeupConnection(ctx, []string{"rt-1"}, make(chan taskWakeup, 2), make(chan struct{}))
	}()

	p.status.set("task-old", "cancelled")
	select {
	case send <- protocol.EventDaemonTaskTerminal:
	case <-time.After(3 * time.Second):
		t.Fatal("websocket never connected")
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("server cancellation did not reach the draining generation that owns the task")
	}
}

func overlapLogLevel() slog.Level {
	if os.Getenv("OVERLAP_DEBUG") != "" {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

// Each generation reports how many provider sessions it runs, so the
// supervisor's health can sum the legacy running_task_count across overlap.
func TestOverlapGenerationsPublishRunningTaskCount(t *testing.T) {
	p := newOverlapPair(t)
	p.old.runningTasks.Store(2)
	p.active.runningTasks.Store(3)
	p.old.noteRunningChanged()
	p.active.noteRunningChanged()

	want := map[string]int64{"gen-old": 2, "gen-active": 3}
	deadline := time.Now().Add(3 * time.Second)
	for {
		ok := true
		for gen, n := range want {
			facts, published := p.sup.Ownership().Facts(gen)
			if !published || facts.RunningTasks == nil || *facts.RunningTasks != n {
				ok = false
			}
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("running counts never reached the supervisor: %v", want)
		}
		time.Sleep(10 * time.Millisecond)
	}

	p.old.runningTasks.Store(0)
	p.old.noteRunningChanged()
	deadline = time.Now().Add(3 * time.Second)
	for {
		facts, _ := p.sup.Ownership().Facts("gen-old")
		if facts.RunningTasks != nil && *facts.RunningTasks == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a falling running count was not republished")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

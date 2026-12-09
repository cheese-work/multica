//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// Two overlapping Daemon pollers share one Supervisor AdmissionBudget over real
// socketpairs + one profile-scoped flock dir: DM reserve is shared across
// generations so Worker 2 cannot spend Worker 1's non-DM budget, yet can still
// run DM tasks in the reserved slots.
func TestTwoWorkersShareSupervisorDMReserveAndFlockOverIPC(t *testing.T) {
	t.Parallel()
	execDir := makeValidExecSlotDir(t)

	sup, err := supervisor.New(supervisor.Config{
		Profile:            "dm-reserve-overlap",
		StateDir:           t.TempDir(),
		WorkerBinary:       "/bin/true",
		MaxConcurrentTasks: 4,
		ReservedChatSlots:  2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Connect two real worker budget clients to the supervisor over socketpairs.
	connectClient := func(genID string) (*supervisor.ServiceClient, func()) {
		parentSock, childSock, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		srvDone := make(chan error, 1)
		go func() {
			srvDone <- sup.ServeWorkerBudget(ctx, genID, 1, parentSock)
		}()
		client := supervisor.NewServiceClient(childSock, genID, 1)
		client.Start()
		return client, func() {
			client.Close()
			cancel()
			<-srvDone
			_ = parentSock.Close()
		}
	}

	c1, stop1 := connectClient("gen-1")
	defer stop1()
	c2, stop2 := connectClient("gen-2")
	defer stop2()

	var (
		mu       sync.Mutex
		w2Bodies []claimBody
		started  = make(chan string, 16)
		release  = make(chan struct{})
	)
	var relOnce sync.Once
	defer relOnce.Do(func() { close(release) })

	var w1Calls, w2Calls atomic.Int64
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/daemon/tasks/claim") {
			if w1Calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"tasks":[` + taskJSON(reservedIssueTaskJSON, "w1-i1") + `,` + taskJSON(reservedIssueTaskJSON, "w1-i2") + `]}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"tasks":[]}`))
	}))
	t.Cleanup(srv1.Close)

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/daemon/tasks/claim") {
			var b claimBody
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			w2Bodies = append(w2Bodies, b)
			mu.Unlock()
			if w2Calls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"tasks":[` + taskJSON(reservedChatTaskJSON, "w2-dm1") + `]}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"tasks":[]}`))
	}))
	t.Cleanup(srv2.Close)

	makeWorker := func(url string, client *supervisor.ServiceClient) (*Daemon, func()) {
		d := New(Config{
			ServerBaseURL:      url,
			DaemonID:           "daemon-overlap",
			WorkerMode:         true,
			ExecutionSlotDir:   execDir,
			MaxConcurrentTasks: 4,
			ReservedChatSlots:  2,
			PollInterval:       20 * time.Millisecond,
			HeartbeatInterval:  time.Hour,
			BudgetClient:       client,
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.workspaces["ws-1"] = &workspaceState{workspaceID: "ws-1", runtimeIDs: []string{"rt-1"}}
		d.runtimeIndex["rt-1"] = Runtime{ID: "rt-1", Provider: "claude"}
		d.cancelPollInterval = time.Hour
		d.runner = taskRunnerFunc(func(ctx context.Context, task Task, _ string, _ int, _ *slog.Logger) (TaskResult, error) {
			started <- task.ID
			select {
			case <-release:
			case <-ctx.Done():
			}
			return TaskResult{Status: "completed"}, nil
		})
		if err := d.ensureTaskSlotPool(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		pollDone := make(chan error, 1)
		go func() {
			pollDone <- d.pollLoopWithTaskContext(ctx, ctx, make(chan taskWakeup, 4))
		}()
		return d, func() {
			cancel()
			<-pollDone
		}
	}

	_, stopD1 := makeWorker(srv1.URL, c1)
	defer stopD1()

	// Wait until Worker 1 has both non-DM issue tasks running.
	gotW1 := map[string]bool{}
	for len(gotW1) < 2 {
		select {
		case id := <-started:
			gotW1[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("worker 1 did not start both issue tasks; got %v", gotW1)
		}
	}

	// Start Worker 2 overlapping Worker 1: Worker 2 must see MaxNonDMTasks == 0!
	_, stopD2 := makeWorker(srv2.URL, c2)
	defer stopD2()

	select {
	case id := <-started:
		if id != "w2-dm1" {
			t.Fatalf("unexpected task started on worker 2: %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker 2 did not claim DM task into reserved chat slot")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(w2Bodies) == 0 {
		t.Fatal("worker 2 recorded no claim request")
	}
	first := w2Bodies[0]
	if first.MaxTasks != 2 || first.MaxNonDMTasks == nil || *first.MaxNonDMTasks != 0 {
		t.Fatalf("worker 2 claim body = %+v, want MaxTasks=2 and MaxNonDMTasks=0", first)
	}
}

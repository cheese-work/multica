//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

func TestSupervisorEnvironmentListDoesNotWakeTick(t *testing.T) {
	service, _ := newTestEnvironmentService(t)
	owner := newSupervisorEnvironmentService(service)
	data, err := json.Marshal(supervisorEnvironmentRequest{Action: "list", Task: localenv.Task{TaskID: "task", IssueID: "issue", WorkspaceID: "workspace", RootDir: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	response := owner.handle("gen", supervisor.ServiceRequestPayload{Data: data})
	if !response.OK {
		t.Fatalf("list failed: %+v", response)
	}
	select {
	case <-service.wake:
		t.Fatal("list woke the environment loop")
	default:
	}
}

func TestSupervisorEnvironmentStopWaitsBeyondDefaultTimeout(t *testing.T) {
	parent, child, err := supervisor.NewSocketPair()
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	client := supervisor.NewServiceClient(child, "gen", 1)
	client.Start()
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 1,
		ServiceHandler: func(_ string, req supervisor.ServiceRequestPayload) supervisor.ServiceResponsePayload {
			time.Sleep(6 * time.Second)
			data, _ := json.Marshal(supervisorEnvironmentResponse{Status: http.StatusOK})
			return supervisor.ServiceResponsePayload{RequestID: req.RequestID, OK: true, Data: data}
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.ServeWorkerBudget(ctx, "gen", 1, parent) }()
	defer func() { client.Close(); cancel(); <-done }()
	d := New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: t.TempDir()}, nil)
	result, err := d.supervisorEnvironmentCall(context.Background(), supervisorEnvironmentRequest{Action: "stop"})
	if err != nil || result.Status != http.StatusOK {
		t.Fatalf("stop: status=%d err=%v", result.Status, err)
	}
}

// A slow stop holds only the reader of the generation that sent it. Another generation's
// calls are answered at once; within one generation the delay is bounded by the stop call
// deadline the worker waits for (TestSupervisorEnvironmentStopWaitsBeyondDefaultTimeout).
func TestSupervisorEnvironmentSlowStopDoesNotDelayOtherGeneration(t *testing.T) {
	const stopDelay = 3 * time.Second
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2,
		ServiceHandler: func(gen string, req supervisor.ServiceRequestPayload) supervisor.ServiceResponsePayload {
			if gen == "slow" {
				time.Sleep(stopDelay)
			}
			data, _ := json.Marshal(supervisorEnvironmentResponse{Status: http.StatusOK})
			return supervisor.ServiceResponsePayload{RequestID: req.RequestID, OK: true, Data: data}
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var served []chan error
	callers := map[string]*Daemon{}
	for _, gen := range []string{"slow", "fast"} {
		parent, child, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		client := supervisor.NewServiceClient(child, gen, 1)
		client.Start()
		done := make(chan error, 1)
		served = append(served, done)
		go func() { done <- sup.ServeWorkerBudget(ctx, gen, 1, parent) }()
		t.Cleanup(func() { parent.Close() })
		t.Cleanup(func() { client.Close() })
		callers[gen] = New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: t.TempDir()}, nil)
	}
	defer func() {
		cancel()
		for _, done := range served {
			<-done
		}
	}()
	slowDone := make(chan error, 1)
	go func() {
		_, err := callers["slow"].supervisorEnvironmentCall(context.Background(), supervisorEnvironmentRequest{Action: "stop"})
		slowDone <- err
	}()
	time.Sleep(200 * time.Millisecond) // let the slow stop reach the supervisor first
	started := time.Now()
	if _, err := callers["fast"].supervisorEnvironmentCall(context.Background(), supervisorEnvironmentRequest{Action: "list"}); err != nil {
		t.Fatalf("other generation list: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= stopDelay/2 {
		t.Fatalf("other generation waited %s behind a slow stop", elapsed)
	}
	if err := <-slowDone; err != nil {
		t.Fatalf("slow stop: %v", err)
	}
}

package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

// The CLI harness for the supervisor runs this test binary as the CLI itself,
// so a test can replace "the binary on disk" and start a supervisor whose
// workers are small stand-ins that can ask for a reload and hold a task.
//
// MULTICA_TEST_CLI_HELPER=1 turns it on. Every command line then runs the real
// main(), except the worker argument, which runs the stand-in worker.
const (
	testCLIHelperEnv      = "MULTICA_TEST_CLI_HELPER"
	testReloadTriggerEnv  = "MULTICA_TEST_RELOAD_TRIGGER"
	testWorkerEventsEnv   = "MULTICA_TEST_WORKER_EVENTS"
	testHelperWorkerTasks = "task-"
)

// runTestCLIHelper reports whether this process is a helper and its exit code.
func runTestCLIHelper() (code int, ok bool) {
	if os.Getenv(testCLIHelperEnv) != "1" || len(os.Args) < 2 {
		return 0, false
	}
	if os.Args[1] != supervisor.WorkerHelperArg {
		main()
		return 0, true
	}
	return runTestHelperWorker(), true
}

func testWorkerEvent(event string) {
	path := os.Getenv(testWorkerEventsEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%d %s\n", os.Getpid(), event)
}

// runTestHelperWorker is a worker that holds one task for as long as it lives
// and, once the trigger file exists, asks its supervisor for a reload.
func runTestHelperWorker() int {
	err := supervisor.RunWorker(context.Background(), os.Getenv, supervisor.WorkerCallbacks{
		OnPrepared: func() (supervisor.PreparedInfo, error) {
			return supervisor.PreparedInfo{CLIVersion: version, CLICommit: buildCommit, Ready: true}, nil
		},
		OnServiceClient: func(client *supervisor.ServiceClient) {
			go func() {
				task := testHelperWorkerTasks + strconv.Itoa(os.Getpid())
				if err := client.ReserveLocal(context.Background(), task, false); err != nil {
					testWorkerEvent("task-error " + err.Error())
					return
				}
				running := int64(1)
				_ = client.PublishOwnership(context.Background(), supervisor.OwnershipFacts{Seq: 1, Complete: true, RunningTasks: &running})
				testWorkerEvent("task-start")
				trigger := os.Getenv(testReloadTriggerEnv)
				for trigger != "" {
					if _, err := os.Stat(trigger); err == nil {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if trigger == "" {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				res, err := client.RequestHandover(ctx)
				switch {
				case err != nil:
					testWorkerEvent("reload-error " + err.Error())
				case res.Requested:
					testWorkerEvent("reload-requested")
				default:
					testWorkerEvent("reload-declined " + res.Reason)
				}
			}()
		},
		OnActivate: func(context.Context, uint64) error { return nil },
		OnQuiesce: func(context.Context) (supervisor.QuiescedPayload, error) {
			return supervisor.QuiescedPayload{Settled: true}, nil
		},
		OnResume:   func(context.Context, uint64) error { return nil },
		OnRetire:   func() { testWorkerEvent("retire") },
		OnShutdown: func(context.Context) error { testWorkerEvent("shutdown"); return nil },
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

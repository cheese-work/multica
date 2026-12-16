//go:build linux

package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

func TestSupervisorServicesWorker(t *testing.T) {
	if os.Getenv("SINGLETON_SERVICE_WORKER") != "1" {
		return
	}
	err := supervisor.RunWorker(context.Background(), os.Getenv, supervisor.WorkerCallbacks{
		OnServiceClient: func(client *supervisor.ServiceClient) {
			go func() {
				d := New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: os.Getenv("SINGLETON_SERVICE_ROOT")}, slog.New(slog.NewTextHandler(io.Discard, nil)))
				err := d.enqueueSupervisorReport(context.Background(), terminalTaskReport{kind: terminalTaskReportComplete, taskID: "task-1", output: "result"})
				if err != nil {
					_ = os.WriteFile(os.Getenv("SINGLETON_SERVICE_ERROR"), []byte(err.Error()), 0o600)
				}
			}()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorServicesRealWorkerReport(t *testing.T) {
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	delivered := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tokens/current/renew":
			_, _ = io.WriteString(w, `{"renewed":false}`)
		case "/api/daemon/tasks/task-1/complete":
			delivered <- struct{}{}
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	errorFile := filepath.Join(t.TempDir(), "worker-error")
	sup, err := NewDataSupervisor(Config{WorkspacesRoot: root, ServerBaseURL: server.URL, DaemonID: "test"}, supervisor.Config{StateDir: t.TempDir(), WorkerBinary: exe,
		WorkerArgs: []string{"-test.run=^TestSupervisorServicesWorker$"},
		WorkerEnv:  []string{"SINGLETON_SERVICE_WORKER=1", "SINGLETON_SERVICE_ROOT=" + root, "SINGLETON_SERVICE_ERROR=" + errorFile}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("shutdown: %v", err)
		}
	}()
	select {
	case <-delivered:
	case err := <-done:
		done <- err
		t.Fatalf("supervisor exited before report: %v", err)
	case <-time.After(30 * time.Second):
		data, _ := os.ReadFile(errorFile)
		t.Fatalf("report not delivered; worker error: %s", data)
	}
}

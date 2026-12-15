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
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
)

type environmentWorkerResult struct {
	Status int                 `json:"status"`
	Body   environmentResponse `json:"body"`
}

func TestWorkerEnvironmentRemainsLocalWithoutSupervisor(t *testing.T) {
	root := t.TempDir()
	d := New(Config{WorkerMode: true, WorkspacesRoot: root}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.registerActiveRepoCheckoutTask("mat_valid", activeRepoCheckoutTask{TaskID: "task", IssueID: "issue", WorkspaceID: "workspace", WorkDir: root})
	rec := doEnvironmentRequest(d.environmentListHandler(), "/environments/list", "mat_valid", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("worker local environment list: status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSingletonEnvironmentWorker(t *testing.T) {
	if os.Getenv("SINGLETON_ENV_WORKER") != "1" {
		return
	}
	client := supervisor.NewServiceClient(os.NewFile(3, "supervisor"), os.Getenv("SINGLETON_ENV_GEN"), 1)
	client.Start()
	defer client.Close()
	root := os.Getenv("SINGLETON_ENV_ROOT")
	d := New(Config{WorkerMode: true, BudgetClient: client, WorkspacesRoot: root}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.registerActiveRepoCheckoutTask("mat_valid", activeRepoCheckoutTask{TaskID: "task-" + os.Getenv("SINGLETON_ENV_GEN"), IssueID: "issue", WorkspaceID: "workspace", WorkDir: root})
	d.registerActiveRepoCheckoutTask("mat_other", activeRepoCheckoutTask{TaskID: "other", IssueID: "other", WorkspaceID: "workspace", WorkDir: root})
	action := os.Getenv("SINGLETON_ENV_ACTION")
	handler := func(w http.ResponseWriter, r *http.Request) {
		task, ok := d.environmentTask(w, r)
		if !ok {
			return
		}
		call := supervisorEnvironmentRequest{Task: task, Action: action}
		switch action {
		case "start":
			if err := json.NewDecoder(r.Body).Decode(&call.Start); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		case "stop":
			if err := json.NewDecoder(r.Body).Decode(&call.Stop); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		d.serveSupervisorEnvironment(w, r, call)
	}
	body := `{}`
	if action == "start" {
		body = `{"name":"web","dir":"` + root + `","wait":true}`
	}
	if action == "stop" {
		body = `{"name":"web"}`
	}
	if os.Getenv("SINGLETON_ENV_PRODUCTION") == "1" {
		// Exercise the handlers a supervised worker serves to task CLIs.
		handler = map[string]http.HandlerFunc{
			"start": d.environmentStartHandler(), "stop": d.environmentStopHandler(), "list": d.environmentListHandler(),
		}[action]
	}
	rec := doEnvironmentRequest(handler, "/environments/"+action, os.Getenv("SINGLETON_ENV_TOKEN"), body)
	result := environmentWorkerResult{Status: rec.Code}
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &result.Body); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("SINGLETON_ENV_RESULT"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSingletonEnvironmentAcrossWorkerExit(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".multica"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[environments.web]\nstart = \"exec /bin/sleep 180\"\nurl = \"\"\nttl = \"1m\"\n"
	if err := os.WriteFile(filepath.Join(root, ".multica", "environments.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	if err := cli.SaveCLIConfig(cli.CLIConfig{Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer server.Close()
	owner := NewSupervisorDataServices(Config{WorkspacesRoot: root, ServerBaseURL: server.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service := owner.daemon.environments
	service.client = &recordingEnvironmentReporter{}
	stopService, err := owner.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer stopService()
	t.Cleanup(func() {
		_ = service.manager.Load()
		_, _ = service.manager.Stop(localenv.Task{TaskID: "task", IssueID: "issue", WorkspaceID: "workspace", RootDir: root}, "web")
	})
	sup, err := supervisor.New(supervisor.Config{StateDir: t.TempDir(), WorkerBinary: "/bin/true", MaxConcurrentTasks: 2, ServiceHandler: owner.Handle})
	if err != nil {
		t.Fatal(err)
	}
	call := func(gen, action, token string) environmentWorkerResult {
		t.Helper()
		parent, child, err := supervisor.NewSocketPair()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- sup.ServeWorkerBudget(ctx, gen, 1, parent) }()
		resultPath := filepath.Join(t.TempDir(), "result.json")
		workerCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		cmd := exec.CommandContext(workerCtx, os.Args[0], "-test.run=^TestSingletonEnvironmentWorker$")
		cmd.ExtraFiles = []*os.File{child}
		cmd.Env = append(os.Environ(), "SINGLETON_ENV_WORKER=1", "SINGLETON_ENV_GEN="+gen, "SINGLETON_ENV_ROOT="+root, "SINGLETON_ENV_ACTION="+action, "SINGLETON_ENV_TOKEN="+token, "SINGLETON_ENV_RESULT="+resultPath)
		output, runErr := cmd.CombinedOutput()
		child.Close()
		cancel()
		parent.Close()
		<-done
		if runErr != nil {
			t.Fatalf("worker %s: %v: %s", gen, runErr, output)
		}
		data, err := os.ReadFile(resultPath)
		if err != nil {
			t.Fatal(err)
		}
		var result environmentWorkerResult
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	started := call("old", "start", "mat_valid")
	if started.Status != http.StatusOK || started.Body.Environment == nil || started.Body.Environment.ExpiresAt == nil {
		t.Fatalf("start: %+v", started)
	}
	unauthorized := call("new", "list", "mat_unknown")
	if unauthorized.Status != http.StatusUnauthorized {
		t.Fatalf("unauthorized: %+v", unauthorized)
	}
	other := call("new", "list", "mat_other")
	if other.Status != http.StatusOK || len(other.Body.Environments) != 0 {
		t.Fatalf("another issue saw the environment: %+v", other)
	}
	listed := call("new", "list", "mat_valid")
	if listed.Status != http.StatusOK || len(listed.Body.Environments) != 1 {
		t.Fatalf("list after worker exit: %+v", listed)
	}
	got := listed.Body.Environments[0]
	if got.Key != started.Body.Environment.Key || got.ExpiresAt == nil || !got.ExpiresAt.Equal(*started.Body.Environment.ExpiresAt) {
		t.Fatalf("environment or expiry changed: start=%+v list=%+v", started.Body.Environment, got)
	}
	stopped := call("new", "stop", "mat_valid")
	if stopped.Status != http.StatusOK || stopped.Body.Environment == nil || stopped.Body.Environment.State != localenv.StateStopped {
		t.Fatalf("stop: %+v", stopped)
	}
	// A fresh environment must expire after its original worker has exited.
	restarted := call("old", "start", "mat_valid")
	if restarted.Status != http.StatusOK || restarted.Body.Environment == nil || restarted.Body.Environment.ExpiresAt == nil {
		t.Fatalf("restart: %+v", restarted)
	}
	// The production-handler variant stops here: the real-time expiry wait below runs once, in
	// TestSingletonEnvironmentAcrossWorkerExit, because expiry belongs to the supervisor service,
	// not to the worker handlers. Running it twice added about 77s to the package under -race.
	if os.Getenv("SINGLETON_ENV_PRODUCTION") == "1" {
		return
	}
	// Expiry must happen without a worker or the test driving the manager's Tick.
	if delay := time.Until(*restarted.Body.Environment.ExpiresAt) + 100*time.Millisecond; delay > 0 {
		time.Sleep(delay)
	}
	deadline := time.Now().Add(environmentTickInterval + 10*time.Second)
	for {
		expired := call("new", "list", "mat_valid")
		for _, env := range expired.Body.Environments {
			if expired.Status == http.StatusOK && env.Key == restarted.Body.Environment.Key && env.State == localenv.StateStopped {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expiry after worker exit: %+v", expired)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

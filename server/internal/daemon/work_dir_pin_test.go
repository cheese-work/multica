package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

var workDirPinSeq atomic.Int64

type workDirPinFixture struct {
	pool        *pgxpool.Pool
	q           *db.Queries
	h           *handler.Handler
	srv         *httptest.Server
	d           *Daemon
	fx          *testutil.Fixture
	ownerID     string
	workspaceID string
	runtimeID   string
	agentID     string
	issueID     string
	daemonID    string
	patRaw      string
	wsRoot      string
	fakeCodex   string

	mu            sync.Mutex
	pinHook       func(next http.HandlerFunc) http.HandlerFunc
	startHook     func(next http.HandlerFunc) http.HandlerFunc
	eventOrder    []string
	leaseCalls    atomic.Int64
	sessionCalls  atomic.Int64
	startCalls    atomic.Int64
	completeCalls atomic.Int64
	failCalls     atomic.Int64
}

func openWorkDirPinTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://multica:multica@localhost:5432/multica_test?sslmode=disable"
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		if ci := os.Getenv("CI"); ci == "true" || ci == "1" {
			t.Fatalf("database unavailable in CI: %v", err)
		}
		t.Skipf("database unavailable: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		if ci := os.Getenv("CI"); ci == "true" || ci == "1" {
			t.Fatalf("database ping failed in CI: %v", err)
		}
		t.Skipf("database unavailable: %v", err)
	}
	return pool
}

func newWorkDirPinFixture(t *testing.T, codexScript string) *workDirPinFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script codex fixture is POSIX-only")
	}

	mc := guardMulticaBin(t)
	origResolve, origExe := resolveSelfExecutable, multicaExe
	resolveSelfExecutable = func() (string, error) { return mc, nil }
	multicaExe = func() (string, error) { return mc, nil }
	t.Cleanup(func() { resolveSelfExecutable, multicaExe = origResolve, origExe })

	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), ".codex"))

	pool := openWorkDirPinTestDB(t)
	n := workDirPinSeq.Add(1)
	fx := testutil.New(pool, "", "")
	ownerID := fx.User(t, "wdpin owner", fmt.Sprintf("wdpin-owner-%d-%d@multica.test", os.Getpid(), n))
	workspaceID := fx.Workspace(t, "wdpin ws", fmt.Sprintf("wdpin-ws-%d-%d", os.Getpid(), n))
	fx.Member(t, workspaceID, ownerID, "owner")
	fx.WorkspaceID, fx.UserID = workspaceID, ownerID

	daemonID := fmt.Sprintf("wdpin-daemon-%d-%d", os.Getpid(), n)
	sandboxState := protocol.DaemonSandboxState{Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{}}
	rtMeta, _ := json.Marshal(map[string]any{"daemon_sandbox": sandboxState})
	runtimeID := fx.Runtime(t, "wdpin-rt", testutil.Cols{
		"daemon_id": daemonID, "runtime_mode": "local", "provider": "codex",
		"metadata": testutil.Raw("'" + string(rtMeta) + "'::jsonb"), "owner_id": ownerID,
	})
	agentID := fx.Agent(t, "wdpin-agent", runtimeID, testutil.Cols{"runtime_mode": "local", "owner_id": ownerID})
	issueID := fx.Issue(t, "wdpin issue", testutil.Cols{"creator_id": ownerID, "creator_type": "member"})

	patRaw, err := auth.GeneratePATToken()
	if err != nil {
		t.Fatal(err)
	}
	fx.Exec(t, `INSERT INTO personal_access_token (user_id, name, token_hash, token_prefix, scopes) VALUES ($1, 'wdpin-test', $2, $3, ARRAY[]::text[])`,
		ownerID, auth.HashToken(patRaw), patRaw[:12])
	fx.Cleanup(t, `DELETE FROM personal_access_token WHERE user_id = $1`, ownerID)
	fx.Cleanup(t, `DELETE FROM daemon_token WHERE daemon_id = $1`, daemonID)

	q := db.New(pool)
	hub := realtime.NewHub()
	go hub.Run()
	bus := events.New()
	h := handler.New(q, pool, hub, bus, service.NewEmailService(), nil, nil, analytics.NoopClient{}, handler.Config{})

	f := &workDirPinFixture{
		pool:        pool,
		q:           q,
		h:           h,
		fx:          fx,
		ownerID:     ownerID,
		workspaceID: workspaceID,
		runtimeID:   runtimeID,
		agentID:     agentID,
		issueID:     issueID,
		daemonID:    daemonID,
		patRaw:      patRaw,
	}

	r := chi.NewRouter()
	r.Route("/api/daemon", func(r chi.Router) {
		r.Use(middleware.DaemonAuth(q, nil, nil))
		r.Post("/runtimes/{runtimeId}/tasks/claim", h.ClaimTaskByRuntime)
		r.Post("/runtimes/{runtimeId}/tasks/{taskId}/prepare-lease", func(w http.ResponseWriter, req *http.Request) {
			f.leaseCalls.Add(1)
			h.ExtendTaskPrepareLease(w, req)
		})
		r.Post("/runtimes/{runtimeId}/tasks/{taskId}/skill-bundles/resolve", h.ResolveTaskSkillBundles)
		r.Get("/tasks/{taskId}/status", h.GetTaskStatus)
		r.Post("/tasks/{taskId}/start", func(w http.ResponseWriter, req *http.Request) {
			f.startCalls.Add(1)
			f.recordEvent("start")
			f.mu.Lock()
			hook := f.startHook
			f.mu.Unlock()
			if hook != nil {
				hook(h.StartTask)(w, req)
				return
			}
			h.StartTask(w, req)
		})
		r.Post("/tasks/{taskId}/session", func(w http.ResponseWriter, req *http.Request) {
			f.sessionCalls.Add(1)
			f.recordEvent("session")
			f.mu.Lock()
			hook := f.pinHook
			f.mu.Unlock()
			if hook != nil {
				hook(h.PinTaskSession)(w, req)
				return
			}
			h.PinTaskSession(w, req)
		})
		r.Post("/tasks/{taskId}/supplements/claim", h.ClaimTaskSupplement)
		r.Post("/tasks/{taskId}/pr-events/claim", h.ClaimTaskPREvent)
		r.Post("/tasks/{taskId}/context-receipt", h.ReportTaskContextReceipt)
		r.Post("/tasks/{taskId}/guard-decisions", h.ReportGuardDecisions)
		r.Post("/tasks/{taskId}/rate-limits", h.ReportTaskRateLimits)
		r.Post("/tasks/{taskId}/progress", h.ReportTaskProgress)
		r.Post("/tasks/{taskId}/applied-settings", h.ReportAppliedSettings)
		r.Post("/tasks/{taskId}/complete", func(w http.ResponseWriter, req *http.Request) {
			f.completeCalls.Add(1)
			f.recordEvent("complete")
			h.CompleteTask(w, req)
		})
		r.Post("/tasks/{taskId}/fail", func(w http.ResponseWriter, req *http.Request) {
			f.failCalls.Add(1)
			f.recordEvent("fail")
			h.FailTask(w, req)
		})
		r.Post("/tasks/{taskId}/cancel-ack", h.AckTaskCancelled)
		r.Post("/tasks/{taskId}/usage", h.ReportTaskUsage)
		r.Post("/tasks/{taskId}/messages", h.ReportTaskMessages)
		r.Post("/tasks/{taskId}/github/token", h.RequestDaemonGitHubToken)
	})

	f.srv = httptest.NewServer(r)
	t.Cleanup(f.srv.Close)

	f.fakeCodex = filepath.Join(t.TempDir(), "codex")
	writeTestExecutable(t, f.fakeCodex, []byte(codexScript))

	f.wsRoot = t.TempDir()
	cfg := Config{
		DaemonID:       daemonID,
		WorkspacesRoot: f.wsRoot,
		AgentTimeout:   15 * time.Second,
		ServerBaseURL:  f.srv.URL,
		SandboxMode:    sandbox.ModeOff,
		Agents:         map[string]AgentEntry{"codex": {Path: f.fakeCodex}},
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.client.token = patRaw
	d.client.client = f.srv.Client()
	d.client.bundleClient = f.srv.Client()
	d.cancelPollInterval = time.Hour
	d.runtimeIndex[runtimeID] = Runtime{ID: runtimeID, Provider: "codex"}
	d.workspaces[workspaceID] = newWorkspaceState(workspaceID, nil, "v1", nil, nil)
	f.d = d
	return f
}

func (f *workDirPinFixture) recordEvent(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.eventOrder = append(f.eventOrder, ev)
}

func (f *workDirPinFixture) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.eventOrder))
	copy(out, f.eventOrder)
	return out
}

func (f *workDirPinFixture) createAndClaimTask(t *testing.T, customEnv map[string]string) *Task {
	t.Helper()
	ctx := context.Background()
	taskID := f.fx.Task(t, f.agentID, testutil.Cols{"runtime_id": f.runtimeID, "issue_id": f.issueID, "status": "queued"})
	f.fx.Cleanup(t, `DELETE FROM task_token WHERE task_id = $1`, taskID)

	task, err := f.d.client.ClaimTask(ctx, f.runtimeID)
	if err != nil || task == nil {
		t.Fatalf("ClaimTask: task=%v err=%v", task, err)
	}
	if task.ID != taskID {
		t.Fatalf("claimed task %s, want %s", task.ID, taskID)
	}
	if task.Agent != nil && len(customEnv) > 0 {
		if task.Agent.CustomEnv == nil {
			task.Agent.CustomEnv = make(map[string]string)
		}
		for k, v := range customEnv {
			task.Agent.CustomEnv[k] = v
		}
	}
	return task
}

func (f *workDirPinFixture) readTaskRow(t *testing.T, taskID string) (status, workDir, sessionID, errText, failureReason string) {
	t.Helper()
	var wd, sid, e, fr *string
	err := f.pool.QueryRow(context.Background(), `
		SELECT status, work_dir, session_id, error, failure_reason
		FROM agent_task_queue
		WHERE id = $1
	`, taskID).Scan(&status, &wd, &sid, &e, &fr)
	if err != nil {
		t.Fatalf("query task %s: %v", taskID, err)
	}
	if wd != nil {
		workDir = *wd
	}
	if sid != nil {
		sessionID = *sid
	}
	if e != nil {
		errText = *e
	}
	if fr != nil {
		failureReason = *fr
	}
	return
}

// fakeCodexAppServerScript returns a minimal codex app-server script that:
//   - handles `--version` and `debug models`
//   - signals $TOOL_ENTERED before its first scripted commandExecution tool
//   - waits for $TOOL_ALLOW (or times out) so the test can inspect DB state mid-tool
//   - optionally writes a rollout file when $WRITE_ROLLOUT_AFTER_ALLOW=1
func fakeCodexAppServerScript() string {
	return `#!/bin/sh
case "$1" in
  --version)
    echo "codex-cli 0.166.0"
    exit 0
    ;;
  debug)
    echo '{"models":[]}'
    exit 0
    ;;
esac

[ -n "$LAUNCHED_FILE" ] && printf 'launched\n' > "$LAUNCHED_FILE"

thread_id="${FAKE_THREAD_ID:-thr-no-rollout-1}"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"userAgent":"fake-codex"}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"%s"}}}\n' "$id" "$thread_id"
      ;;
    *'"method":"thread/name/set"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-1"}}}\n' "$id"
      printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"%s","turn":{"id":"turn-1"}}}\n' "$thread_id"
      if [ -n "$TOOL_ENTERED" ]; then
        printf 'entered\n' > "$TOOL_ENTERED"
      fi
      if [ -n "$TOOL_ALLOW" ]; then
        i=0
        while [ ! -f "$TOOL_ALLOW" ] && [ "$i" -lt 200 ]; do
          sleep 0.05
          i=$((i + 1))
        done
      fi
      printf '{"jsonrpc":"2.0","method":"item/started","params":{"threadId":"%s","turnId":"turn-1","item":{"type":"commandExecution","id":"call-1","command":"echo hi"}}}\n' "$thread_id"
      printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-1","item":{"type":"commandExecution","id":"call-1","command":"echo hi","exitCode":0,"aggregatedOutput":"hi"}}}\n' "$thread_id"
      if [ "$WRITE_ROLLOUT_AFTER_ALLOW" = "1" ] && [ -n "$CODEX_HOME" ]; then
        rollout_dir="$CODEX_HOME/sessions/2026/12/09"
        mkdir -p "$rollout_dir"
        printf '{"id":"%s"}\n' "$thread_id" > "$rollout_dir/rollout-2026-12-09T00-00-00-$thread_id.jsonl"
        if [ -n "$WAIT_AFTER_ROLLOUT" ]; then
          j=0
          while [ ! -f "$WAIT_AFTER_ROLLOUT" ] && [ "$j" -lt 200 ]; do
            sleep 0.05
            j=$((j + 1))
          done
        fi
      fi
      printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"%s","turnId":"turn-1","item":{"type":"agentMessage","id":"msg-1","phase":"final_answer","text":"done"}}}\n' "$thread_id"
      printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"%s","turn":{"id":"turn-1","status":"completed"}}}\n' "$thread_id"
      ;;
  esac
done
`
}

func TestRunTask_PersistsWorkDirBeforeFirstScriptedToolWithoutRollout(t *testing.T) {
	f := newWorkDirPinFixture(t, fakeCodexAppServerScript())
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")

	signalDir := t.TempDir()
	toolEntered := filepath.Join(signalDir, "tool-entered")
	toolAllow := filepath.Join(signalDir, "tool-allow")
	launchedFile := filepath.Join(signalDir, "launched")

	task := f.createAndClaimTask(t, map[string]string{
		"TOOL_ENTERED":  toolEntered,
		"TOOL_ALLOW":    toolAllow,
		"LAUNCHED_FILE": launchedFile,
	})
	expectedEnvRoot := execenv.PredictRootDir(taskRootDirParams(f.wsRoot, *task))
	expectedWorkDir := filepath.Join(expectedEnvRoot, "workdir")

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.d.handleTask(context.Background(), *task, newTestTaskSlot(0))
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(toolEntered); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatalf("handleTask finished before provider reached first scripted tool; task=%+v", task.ID)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(toolEntered); err != nil {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		<-done
		t.Fatalf("timed out waiting for provider tool entry")
	}

	// At the exact moment before the provider's first scripted tool runs (and with
	// zero rollout files created), Postgres must already hold work_dir while
	// keeping session_id NULL.
	status, workDir, sessionID, _, _ := f.readTaskRow(t, task.ID)
	if status != "running" {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		<-done
		t.Fatalf("task status before first tool = %q, want running", status)
	}
	if workDir != expectedWorkDir {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		<-done
		t.Fatalf("task work_dir before first tool = %q, want %q", workDir, expectedWorkDir)
	}
	if sessionID != "" {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		<-done
		t.Fatalf("task session_id before rollout = %q, want empty (work_dir pin must not invent a session)", sessionID)
	}

	// Verify RequestDaemonGitHubToken passes the launch_path routing guard
	// (fails later on missing workspace repo config rather than "task is not
	// running on this routed launch path").
	tokBody, _ := json.Marshal(map[string]any{
		"task_id":     task.ID,
		"launch_path": filepath.Join(expectedWorkDir, "repo"),
		"repo_id":     42,
		"permissions": map[string]string{"contents": "read"},
		"daemon_sandbox": protocol.DaemonSandboxState{
			Mode: "on", Isolated: true, Broker: "ready", UnsandboxedPaths: []string{},
		},
	})
	tokReq, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/api/daemon/tasks/"+task.ID+"/github/token", bytes.NewReader(tokBody))
	tokReq.Header.Set("Authorization", "Bearer "+task.RemoteMCPDaemonToken)
	tokReq.Header.Set("Content-Type", "application/json")
	tokResp, err := f.srv.Client().Do(tokReq)
	if err != nil {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		<-done
		t.Fatalf("github token probe: %v", err)
	}
	tokRespBytes, _ := io.ReadAll(tokResp.Body)
	tokResp.Body.Close()
	if strings.Contains(string(tokRespBytes), "not running on this routed launch path") {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		<-done
		t.Fatalf("RequestDaemonGitHubToken rejected launch_path even after synchronous work_dir pin: %s", tokRespBytes)
	}

	if err := os.WriteFile(toolAllow, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	<-done

	if _, err := os.Stat(launchedFile); err != nil {
		t.Fatalf("expected fake codex to launch: %v", err)
	}

	status, workDir, sessionID, errText, _ := f.readTaskRow(t, task.ID)
	if status != "completed" {
		t.Fatalf("final status = %q (err=%q), want completed", status, errText)
	}
	if workDir != expectedWorkDir {
		t.Fatalf("final work_dir = %q, want %q", workDir, expectedWorkDir)
	}
	if sessionID != "" {
		t.Fatalf("final session_id without rollout = %q, want empty", sessionID)
	}

	evs := f.events()
	if len(evs) < 3 || evs[0] != "start" || evs[1] != "session" {
		t.Fatalf("unexpected lifecycle order %v, want [start session ...]", evs)
	}
}

func TestRunTask_CodexSessionPinStillWaitsForRollout(t *testing.T) {
	f := newWorkDirPinFixture(t, fakeCodexAppServerScript())

	signalDir := t.TempDir()
	toolEntered := filepath.Join(signalDir, "tool-entered")
	toolAllow := filepath.Join(signalDir, "tool-allow")
	waitAfterRollout := filepath.Join(signalDir, "wait-after-rollout")

	task := f.createAndClaimTask(t, map[string]string{
		"TOOL_ENTERED":              toolEntered,
		"TOOL_ALLOW":                toolAllow,
		"WRITE_ROLLOUT_AFTER_ALLOW": "1",
		"WAIT_AFTER_ROLLOUT":        waitAfterRollout,
		"FAKE_THREAD_ID":            "thr-rollout-present",
	})
	expectedWorkDir := filepath.Join(execenv.PredictRootDir(taskRootDirParams(f.wsRoot, *task)), "workdir")

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.d.handleTask(context.Background(), *task, newTestTaskSlot(0))
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(toolEntered); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(toolEntered); err != nil {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		_ = os.WriteFile(waitAfterRollout, []byte("ok"), 0o644)
		<-done
		t.Fatalf("timed out waiting for tool entry")
	}

	// Give the background session-pin goroutine a moment while rollout is still absent.
	time.Sleep(150 * time.Millisecond)
	_, workDir, sessionID, _, _ := f.readTaskRow(t, task.ID)
	if workDir != expectedWorkDir || sessionID != "" {
		_ = os.WriteFile(toolAllow, []byte("ok"), 0o644)
		_ = os.WriteFile(waitAfterRollout, []byte("ok"), 0o644)
		<-done
		t.Fatalf("before rollout: work_dir=%q (want %q), session_id=%q (want empty)", workDir, expectedWorkDir, sessionID)
	}

	// Allow fake codex to create the rollout file, then wait for PinTaskSession to
	// record session_id mid-run before letting the turn finish.
	if err := os.WriteFile(toolAllow, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	pinDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(pinDeadline) {
		_, wd, sid, _, _ := f.readTaskRow(t, task.ID)
		if sid == "thr-rollout-present" && wd == expectedWorkDir {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	_, workDir, sessionID, _, _ = f.readTaskRow(t, task.ID)
	_ = os.WriteFile(waitAfterRollout, []byte("ok"), 0o644)
	<-done

	if sessionID != "thr-rollout-present" {
		t.Fatalf("mid-flight session_id after rollout = %q, want thr-rollout-present", sessionID)
	}
	if workDir != expectedWorkDir {
		t.Fatalf("work_dir after session pin = %q, want %q", workDir, expectedWorkDir)
	}
}

func TestRunTask_WorkDirPinFailureAbortsBeforeProviderLaunch(t *testing.T) {
	f := newWorkDirPinFixture(t, fakeCodexAppServerScript())
	f.mu.Lock()
	f.pinHook = func(_ http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"injected session pin outage"}`, http.StatusInternalServerError)
		}
	}
	f.mu.Unlock()

	launchedFile := filepath.Join(t.TempDir(), "launched")
	task := f.createAndClaimTask(t, map[string]string{"LAUNCHED_FILE": launchedFile})
	expectedEnvRoot := execenv.PredictRootDir(taskRootDirParams(f.wsRoot, *task))

	f.d.handleTask(context.Background(), *task, newTestTaskSlot(0))

	if _, err := os.Stat(launchedFile); err == nil {
		t.Fatal("provider launched despite synchronous PinTaskSession failure")
	}
	status, workDir, sessionID, errText, _ := f.readTaskRow(t, task.ID)
	if status != "failed" {
		t.Fatalf("status = %q, want failed", status)
	}
	if !strings.Contains(errText, "pin task work_dir") {
		t.Fatalf("error = %q, want pin task work_dir failure", errText)
	}
	if workDir != "" || sessionID != "" {
		t.Fatalf("expected empty work_dir/session_id after failed pin, got work_dir=%q session_id=%q", workDir, sessionID)
	}
	if f.d.isActiveEnvRoot(expectedEnvRoot) {
		t.Fatal("env root remained active after PinTaskSession failure cleanup")
	}
}

func TestRunTask_WorkDirPinTimeoutAbortsBeforeProviderLaunch(t *testing.T) {
	f := newWorkDirPinFixture(t, fakeCodexAppServerScript())
	f.d.pinWorkDirTimeout = 150 * time.Millisecond
	f.d.prepareLeaseRefresh = 30 * time.Millisecond

	stopPin := make(chan struct{})
	t.Cleanup(func() { close(stopPin) })

	var pinStartedAt atomic.Int64
	f.mu.Lock()
	f.pinHook = func(_ http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			pinStartedAt.CompareAndSwap(0, time.Now().UnixNano())
			select {
			case <-req.Context().Done():
			case <-stopPin:
			}
		}
	}
	f.mu.Unlock()

	launchedFile := filepath.Join(t.TempDir(), "launched")
	task := f.createAndClaimTask(t, map[string]string{"LAUNCHED_FILE": launchedFile})

	_, err := f.d.runTask(context.Background(), *task, "codex", 0, quietLog())
	if !errors.Is(err, errTaskPrepareTimeout) {
		t.Fatalf("runTask error = %v, want errTaskPrepareTimeout", err)
	}
	startedNano := pinStartedAt.Load()
	if startedNano == 0 {
		t.Fatal("PinTaskSession was never called")
	}
	if elapsed := time.Since(time.Unix(0, startedNano)); elapsed > 2*time.Second {
		t.Fatalf("PinTaskSession took %s, want bounded pin timeout", elapsed)
	}
	if got := taskRunFailureReason(err); got != "timeout" {
		t.Fatalf("taskRunFailureReason = %q, want timeout", got)
	}
	if _, statErr := os.Stat(launchedFile); statErr == nil {
		t.Fatal("provider launched despite PinTaskSession prepare timeout")
	}
	if f.sessionCalls.Load() == 0 {
		t.Fatal("PinTaskSession was never called")
	}
}

func TestRunTask_WorkDirPinCancelAbortsBeforeProviderLaunch(t *testing.T) {
	f := newWorkDirPinFixture(t, fakeCodexAppServerScript())

	pinStarted := make(chan struct{})
	stopPin := make(chan struct{})
	t.Cleanup(func() { close(stopPin) })
	var closeOnce sync.Once
	f.mu.Lock()
	f.pinHook = func(_ http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			closeOnce.Do(func() { close(pinStarted) })
			select {
			case <-req.Context().Done():
			case <-stopPin:
			}
		}
	}
	f.mu.Unlock()

	launchedFile := filepath.Join(t.TempDir(), "launched")
	task := f.createAndClaimTask(t, map[string]string{"LAUNCHED_FILE": launchedFile})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.d.handleTask(ctx, *task, newTestTaskSlot(0))
	}()

	select {
	case <-pinStarted:
		cancel()
	case <-time.After(10 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for PinTaskSession call")
	}
	<-done

	if _, err := os.Stat(launchedFile); err == nil {
		t.Fatal("provider launched despite context cancellation during PinTaskSession")
	}
}

func TestPinTaskSession_PreservesExistingValidSessionAndTerminalGuards(t *testing.T) {
	f := newWorkDirPinFixture(t, fakeCodexAppServerScript())

	postPin := func(taskID, sessionID, workDir string) {
		t.Helper()
		if err := f.d.client.PinTaskSession(context.Background(), taskID, sessionID, workDir); err != nil {
			t.Fatalf("PinTaskSession(%s): %v", taskID, err)
		}
	}

	// 1. Running task with an existing valid session preserves session_id when work_dir-only pin runs.
	runningWithSession := f.fx.Task(t, f.agentID, testutil.Cols{
		"runtime_id": f.runtimeID,
		"issue_id":   f.issueID,
		"status":     "running",
		"started_at": testutil.Raw("now()"),
		"session_id": "existing-valid-sess",
	})
	postPin(runningWithSession, "", "/tmp/updated-wd")
	_, wd, sid, _, _ := f.readTaskRow(t, runningWithSession)
	if sid != "existing-valid-sess" || wd != "/tmp/updated-wd" {
		t.Fatalf("running existing session: got sid=%q wd=%q, want sid=existing-valid-sess wd=/tmp/updated-wd", sid, wd)
	}

	// 2. Terminal tasks (completed, failed) and cancelled tasks that already own a session ignore late work_dir pins.
	for _, tc := range []struct {
		name      string
		status    string
		sessionID string
		workDir   string
	}{
		{name: "completed", status: "completed", sessionID: "done-sess", workDir: "/tmp/done-wd"},
		{name: "failed", status: "failed", sessionID: "fail-sess", workDir: "/tmp/fail-wd"},
		{name: "cancelled_with_session", status: "cancelled", sessionID: "cancel-sess", workDir: "/tmp/cancel-wd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tid := f.fx.Task(t, f.agentID, testutil.Cols{
				"runtime_id":   f.runtimeID,
				"issue_id":     f.issueID,
				"status":       tc.status,
				"started_at":   testutil.Raw("now()"),
				"completed_at": testutil.Raw("now()"),
				"session_id":   tc.sessionID,
				"work_dir":     tc.workDir,
			})
			postPin(tid, "", "/tmp/straggler-wd")
			_, gotWD, gotSID, _, _ := f.readTaskRow(t, tid)
			if gotWD != tc.workDir || gotSID != tc.sessionID {
				t.Fatalf("%s modified by late work_dir pin: got wd=%q sid=%q, want wd=%q sid=%q",
					tc.name, gotWD, gotSID, tc.workDir, tc.sessionID)
			}
		})
	}
}

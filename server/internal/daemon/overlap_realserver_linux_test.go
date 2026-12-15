//go:build linux

package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

// These tests run the daemon's overlap logic against the real server binary
// and a real Postgres. They need DATABASE_URL (a migrated database) and a Go
// toolchain to build the server; without a database they skip.
//
// The overlap is two worker generations of one daemon under one supervisor:
// "old" is the draining generation that already runs tasks, "active" is the
// one that claims, heartbeats and holds the WebSocket.

type realServer struct {
	jwtKey    string
	url       string
	pool      *pgxpool.Pool
	userJWT   string
	userID    string
	workspace string
	runtimeID string
	agentID   string
	daemonID  string
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// serverBuildTimeout bounds the one-time cmd/server build.
const serverBuildTimeout = 5 * time.Minute

var (
	serverBinOnce sync.Once
	serverBinPath string
	serverBinErr  error
)

// buildServerBinary builds cmd/server once per test binary, or uses the binary
// named by OVERLAP_SERVER_BIN.
func buildServerBinary(t *testing.T) string {
	t.Helper()
	serverBinOnce.Do(func() {
		if prebuilt := os.Getenv("OVERLAP_SERVER_BIN"); prebuilt != "" {
			serverBinPath = prebuilt
			return
		}
		dir, err := os.MkdirTemp("", "overlap-server-bin-")
		if err != nil {
			serverBinErr = err
			return
		}
		serverBinPath = filepath.Join(dir, "server")
		// Bound the build: on a loaded CI runner it was the 157 s part of this
		// test, and an unbounded hang would stall the whole package.
		buildCtx, cancel := context.WithTimeout(context.Background(), serverBuildTimeout)
		defer cancel()
		cmd := exec.CommandContext(buildCtx, "go", "build", "-o", serverBinPath, "github.com/multica-ai/multica/server/cmd/server")
		if out, err := cmd.CombinedOutput(); err != nil {
			serverBinErr = fmt.Errorf("build server: %w\n%s", err, out)
		}
	})
	if serverBinErr != nil {
		t.Fatal(serverBinErr)
	}
	return serverBinPath
}

func newRealServer(t *testing.T) *realServer {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set: real-server overlap proof needs a migrated Postgres")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil || pool.Ping(ctx) != nil {
		t.Skipf("database unavailable: %v", err)
	}
	t.Cleanup(pool.Close)

	bin := buildServerBinary(t)
	keyBytes := make([]byte, 24)
	if _, err := rand.Read(keyBytes); err != nil {
		t.Fatal(err)
	}
	jwtKey := hex.EncodeToString(keyBytes)
	port := freePort(t)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"DATABASE_URL="+dbURL, "APP_ENV=test", "JWT_SECRET="+jwtKey,
		fmt.Sprintf("PORT=%d", port),
		fmt.Sprintf("MAINTENANCE_PORT=%d", freePort(t)),
		fmt.Sprintf("COLLAB_CALLBACK_ADDR=127.0.0.1:%d", freePort(t)),
		"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost",
	)
	var logBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logBuf, &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			tail := logBuf.String()
			if len(tail) > 4000 {
				tail = tail[len(tail)-4000:]
			}
			t.Logf("server log tail:\n%s", tail)
		}
	})
	rs := &realServer{url: fmt.Sprintf("http://127.0.0.1:%d", port), pool: pool, jwtKey: jwtKey}
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get(rs.url + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not become healthy: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	rs.seed(t)
	return rs
}

func (rs *realServer) seed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	email := "overlap-" + suffix + "@multica.test"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(rs.pool.QueryRow(ctx, `INSERT INTO "user" (name, email) VALUES ('Overlap Tester', $1) RETURNING id`, email).Scan(&rs.userID))
	slug := "overlap-" + suffix
	must(rs.pool.QueryRow(ctx, `INSERT INTO workspace (name, slug, description) VALUES ('Overlap', $1, '') RETURNING id`, slug).Scan(&rs.workspace))
	_, err := rs.pool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, rs.workspace, rs.userID)
	must(err)
	t.Cleanup(func() {
		_, _ = rs.pool.Exec(context.Background(), `DELETE FROM workspace WHERE id = $1`, rs.workspace)
		_, _ = rs.pool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, rs.userID)
	})
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": rs.userID, "email": email, "name": "Overlap Tester",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	})
	rs.userJWT, err = tok.SignedString([]byte(rs.jwtKey))
	must(err)

	// Register the runtime exactly as the daemon does, over the real route.
	rs.daemonID = "overlap-daemon-" + suffix
	c := NewClient(rs.url)
	c.SetToken(rs.userJWT)
	resp, err := c.Register(ctx, map[string]any{
		"workspace_id": rs.workspace, "daemon_id": rs.daemonID, "device_name": "overlap",
		"cli_version": "test", "launched_by": "test",
		"runtimes": []map[string]any{{"name": "Claude", "type": "claude", "version": "9.9.9", "status": "online"}},
	})
	must(err)
	if len(resp.Runtimes) != 1 {
		t.Fatalf("register returned %d runtimes", len(resp.Runtimes))
	}
	rs.runtimeID = resp.Runtimes[0].ID
	must(rs.pool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, name, description, runtime_mode, runtime_config, runtime_id, visibility, max_concurrent_tasks, owner_id)
		SELECT $1, 'Overlap Agent', '', runtime_mode, '{}'::jsonb, id, 'workspace', 8, $3 FROM agent_runtime WHERE id = $2
		RETURNING id`, rs.workspace, rs.runtimeID, rs.userID).Scan(&rs.agentID))
}

func (rs *realServer) api(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, rs.url+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rs.userJWT)
	req.Header.Set("X-Workspace-ID", rs.workspace)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s: decode %q: %v", method, path, raw, err)
		}
	}
	return resp.StatusCode
}

// newQueuedTask assigns a fresh issue to the agent, which queues one task on the
// registered runtime, and returns that task's ID.
func (rs *realServer) newQueuedTask(t *testing.T, title string) string {
	t.Helper()
	var issue struct {
		ID string `json:"id"`
	}
	if code := rs.api(t, "POST", "/api/issues", map[string]any{
		"title": title, "assignee_type": "agent", "assignee_id": rs.agentID, "status": "todo",
	}, &issue); code/100 != 2 || issue.ID == "" {
		t.Fatalf("create issue: status %d id %q", code, issue.ID)
	}
	var taskID string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		err := rs.pool.QueryRow(context.Background(),
			`SELECT id FROM agent_task_queue WHERE issue_id = $1 ORDER BY created_at LIMIT 1`, issue.ID).Scan(&taskID)
		if err == nil {
			return taskID
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no task queued for issue %s", issue.ID)
	return ""
}

func (rs *realServer) taskStatus(t *testing.T, taskID string) string {
	t.Helper()
	var st string
	if err := rs.pool.QueryRow(context.Background(), `SELECT status FROM agent_task_queue WHERE id = $1`, taskID).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// dropFirstClaimResponse proxies to the real server but, for the first batch
// claim, discards the response after the server has committed the claim.
type dropFirstClaimResponse struct {
	target  string
	dropped atomic.Bool
}

// tunnel splices an upgraded (WebSocket) request straight to the real server.
func (p *dropFirstClaimResponse) tunnel(w http.ResponseWriter, r *http.Request) {
	target, err := net.Dial("tcp", strings.TrimPrefix(p.target, "http://"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	client, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		target.Close()
		return
	}
	if err := r.Write(target); err != nil {
		client.Close()
		target.Close()
		return
	}
	go func() {
		_, _ = io.Copy(target, buf)
		target.Close()
	}()
	_, _ = io.Copy(client, target)
	client.Close()
}

func (p *dropFirstClaimResponse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		p.tunnel(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, _ := http.NewRequestWithContext(r.Context(), r.Method, p.target+r.URL.RequestURI(), bytes.NewReader(body))
	req.Header = r.Header.Clone()
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if r.URL.Path == "/api/daemon/tasks/claim" && p.dropped.CompareAndSwap(false, true) {
		_, _ = io.Copy(io.Discard, resp.Body)
		panic(http.ErrAbortHandler) // the committed claim's reply never arrives
	}
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// realOverlap is the overlap fixture over the real server: the active
// generation reaches the server through a proxy that can lose a claim reply.
type realOverlap struct {
	*overlapPair
	rs    *realServer
	proxy *dropFirstClaimResponse
}

func newRealOverlap(t *testing.T) *realOverlap {
	t.Helper()
	rs := newRealServer(t)
	proxy := &dropFirstClaimResponse{target: rs.url}
	proxySrv := httptest.NewServer(proxy)
	t.Cleanup(proxySrv.Close)
	p := &overlapPair{}
	p.startSupervisor(t, rs.url, proxySrv.URL)
	for _, d := range []*Daemon{p.old, p.active} {
		d.cfg.DaemonID = rs.daemonID
		d.client.SetToken(rs.userJWT)
	}
	return &realOverlap{overlapPair: p, rs: rs, proxy: proxy}
}

func taskIDs(tasks []*Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	slices.Sort(ids)
	return ids
}

// The old generation runs T1. The active generation claims T2 and loses the
// reply. Its recovery claim must not hand T1 back to the server's redelivery,
// and must not run at all while the old generation's facts are unknown.
func TestRealServerOverlapLostClaimRecoversOnlyUnheldTask(t *testing.T) {
	o := newRealOverlap(t)
	ctx := context.Background()
	t1 := o.rs.newQueuedTask(t, "overlap old task")
	t2 := o.rs.newQueuedTask(t, "overlap lost-claim task")

	// Old generation claims exactly one task and runs it.
	oldTasks, _, err := o.old.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 1)
	if err != nil || len(oldTasks) != 1 {
		t.Fatalf("old claim = %v, %v", taskIDs(oldTasks), err)
	}
	lost := t1
	if oldTasks[0].ID == t1 {
		lost = t2
	}
	o.own(t, o.old, o.oldCli, oldTasks[0].ID)

	// Active generation claims the other task; the server commits it, the reply is lost.
	if _, _, err := o.active.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 1); err == nil {
		t.Fatal("expected the lost claim reply to surface as an error")
	}
	if st := o.rs.taskStatus(t, lost); st != "dispatched" {
		t.Fatalf("server did not commit the lost claim: task %s is %q", lost, st)
	}

	// The old generation has not published: recovery must stay suppressed, so the
	// next claim is a plain claim that the server answers with nothing.
	got, _, err := o.active.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 4)
	if err != nil || len(got) != 0 {
		t.Fatalf("claim without peer snapshot = %v, %v; want none", taskIDs(got), err)
	}

	// Once the old generation publishes, recovery runs with the union: the server
	// redelivers only the lost task and leaves the running one alone.
	o.old.publishOwnership(ctx)
	got, _, err = o.active.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if ids := taskIDs(got); !slices.Equal(ids, []string{lost}) {
		t.Fatalf("recovery redelivered %v, want only the lost task %s (running task %s must be left alone)", ids, lost, oldTasks[0].ID)
	}
}

// Workspace resync and runtimeGone re-registration end in recover-orphans,
// which on the real server fails every dispatched or running task of the
// runtime. While the old generation lives it must not run.
func TestRealServerOverlapResyncAndRuntimeGoneDoNotFailOldTask(t *testing.T) {
	o := newRealOverlap(t)
	ctx := context.Background()
	t.Cleanup(stubAgentVersion(t))
	agents := map[string]AgentEntry{"claude": {Path: "/usr/bin/true"}}
	stubAgentProbe(t, agents)
	o.active.cfg.Agents = agents
	o.active.agentsAvailable.Store(&agents)

	task := o.rs.newQueuedTask(t, "overlap resync task")
	tasks, _, err := o.old.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 1)
	if err != nil || len(tasks) != 1 || tasks[0].ID != task {
		t.Fatalf("old claim = %v, %v", taskIDs(tasks), err)
	}
	o.own(t, o.old, o.oldCli, task)
	o.old.publishOwnership(ctx)

	if err := o.active.syncWorkspacesFromAPI(ctx, false); err != nil {
		t.Fatalf("workspace resync: %v", err)
	}
	if st := o.rs.taskStatus(t, task); st != "dispatched" {
		t.Fatalf("workspace resync failed the old generation's task: status %q", st)
	}
	var wsID string
	o.active.mu.Lock()
	for id := range o.active.workspaces {
		wsID = id
	}
	o.active.mu.Unlock()
	if wsID == "" {
		t.Fatal("resync registered no workspace")
	}
	if err := o.active.reregisterWorkspaceAfterRuntimeGone(ctx, wsID); err != nil {
		t.Fatalf("runtimeGone re-registration: %v", err)
	}
	if st := o.rs.taskStatus(t, task); st != "dispatched" {
		t.Fatalf("runtimeGone recovery failed the old generation's task: status %q", st)
	}

	// With the old generation gone nothing can own the task: cold recovery runs.
	o.oldCli.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if u := o.sup.Ownership().Union(o.sup.Budget(), "gen-active"); len(u.Generations) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := o.active.reregisterWorkspaceAfterRuntimeGone(ctx, wsID); err != nil {
		t.Fatal(err)
	}
	if st := o.rs.taskStatus(t, task); st == "dispatched" || st == "running" {
		t.Fatalf("cold recovery must fail the orphan once no generation survives, status %q", st)
	}
}

// A user cancels the old generation's task. The server pushes the terminal
// hint over the active generation's WebSocket; it must reach the owner.
func TestRealServerOverlapCancelHintReachesOwningGeneration(t *testing.T) {
	o := newRealOverlap(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task := o.rs.newQueuedTask(t, "overlap cancel task")
	tasks, _, err := o.old.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 1)
	if err != nil || len(tasks) != 1 || tasks[0].ID != task {
		t.Fatalf("old claim = %v, %v", taskIDs(tasks), err)
	}
	o.own(t, o.old, o.oldCli, task)

	// The owner's watcher polls once a minute: only a hint can wake it in time.
	cancelled := o.old.watchTaskCancellation(ctx, task, time.Minute, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: overlapLogLevel()})))
	wsErr := make(chan error, 1)
	go func() {
		_, err := o.active.runTaskWakeupConnection(ctx, []string{o.rs.runtimeID}, make(chan taskWakeup, 8), make(chan struct{}))
		wsErr <- err
	}()
	time.Sleep(500 * time.Millisecond) // let the WebSocket attach

	if code := o.rs.api(t, "POST", "/api/tasks/"+task+"/cancel", nil, nil); code/100 != 2 {
		t.Fatalf("cancel task: status %d", code)
	}
	select {
	case <-cancelled:
	case err := <-wsErr:
		t.Fatalf("websocket ended before the hint arrived: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("cancellation did not reach the generation that owns the task")
	}
	if st := o.rs.taskStatus(t, task); st != "cancelled" {
		t.Fatalf("server status = %q, want cancelled", st)
	}
}

// A user steers the old generation's running task. The server pushes the
// supplement hint over the active generation's WebSocket; it must reach the
// owner, which then claims the supplement from the real server.
func TestRealServerOverlapSteerHintReachesOwningGeneration(t *testing.T) {
	o := newRealOverlap(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task := o.rs.newQueuedTask(t, "overlap steer task")
	tasks, _, err := o.old.ClaimTasksWSFirst(ctx, o.rs.daemonID, []string{o.rs.runtimeID}, 1)
	if err != nil || len(tasks) != 1 || tasks[0].ID != task {
		t.Fatalf("old claim = %v, %v", taskIDs(tasks), err)
	}
	o.own(t, o.old, o.oldCli, task)
	// The run must be running and have negotiated steering for the server to accept it.
	if _, err := o.old.client.StartTask(ctx, *tasks[0], protocol.DaemonCapabilityTaskSupplementV1); err != nil {
		t.Fatalf("start task: %v", err)
	}

	hint, unsubscribe := o.old.taskSupplementSignals.subscribe(task)
	defer unsubscribe()
	activeHint, unsubscribeActive := o.active.taskSupplementSignals.subscribe(task)
	defer unsubscribeActive()
	wsErr := make(chan error, 1)
	go func() {
		_, err := o.active.runTaskWakeupConnection(ctx, []string{o.rs.runtimeID}, make(chan taskWakeup, 8), make(chan struct{}))
		wsErr <- err
	}()
	time.Sleep(500 * time.Millisecond) // let the WebSocket attach

	const text = "please also update the changelog"
	var issueID string
	if err := o.rs.pool.QueryRow(ctx, `SELECT issue_id FROM agent_task_queue WHERE id = $1`, task).Scan(&issueID); err != nil {
		t.Fatal(err)
	}
	var created struct {
		ID string `json:"id"`
	}
	if code := o.rs.api(t, "POST", "/api/issues/"+issueID+"/tasks/"+task+"/supplements",
		map[string]any{"content": text, "client_request_id": uuidForTest(t)}, &created); code/100 != 2 {
		t.Fatalf("steer task: status %d", code)
	}
	select {
	case <-hint:
	case err := <-wsErr:
		t.Fatalf("websocket ended before the hint arrived: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("steering hint did not reach the generation that owns the task")
	}
	select {
	case <-activeHint:
		t.Fatal("steering hint stayed with the generation that does not own the task")
	default:
	}
	// The owner acts on the hint: the real server hands it the steered message.
	got, err := o.old.client.ClaimTaskSupplement(ctx, task)
	if err != nil || got == nil || got.Content != text {
		t.Fatalf("owner claimed supplement %+v, %v; want content %q", got, err, text)
	}
}

func uuidForTest(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

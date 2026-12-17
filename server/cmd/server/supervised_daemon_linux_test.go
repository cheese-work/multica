//go:build linux

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/supervisor"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// Exercise the CLI host, inherited worker channel, server router and database.
// The local provider deliberately fails so no external account is required.
func TestSupervisedDaemonReportsTaskAndConfirmsShutdown(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "multica")
	if out, err := exec.Command("go", "build", "-o", bin, "../multica").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	const profile = "reporttest"
	dir := filepath.Join(home, ".multica", "profiles", profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]string{"token": testToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	const provider = `#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.100 (Claude Code)'; exit 0; fi
"$MULTICA_CLI_PATH" env list --output json >/dev/null || exit 2
echo 'deliberate provider failure' >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(home, "claude"), []byte(provider), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "daemon", "start", "--foreground", "--supervisor", "--profile", profile)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + home + ":/usr/bin:/bin",
		"MULTICA_SERVER_URL=" + testServer.URL,
		"MULTICA_WORKSPACES_ROOT=" + filepath.Join(home, "workspaces"),
		"MULTICA_DAEMON_ID=reporttest",
		"MULTICA_DAEMON_POLL_INTERVAL=250ms",
		"MULTICA_DAEMON_WS_CLAIM_POLL_INTERVAL=250ms",
	}
	cmd.Dir = home
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
		}
		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(dir, "daemon.log"))
			t.Logf("%s", log)
			elog, _ := os.ReadFile(filepath.Join(dir, "daemon.err.log"))
			t.Logf("%s", elog)
		}
	}()
	f := testutil.New(testPool, testWorkspaceID, testUserID)
	var runtimeID string
	for runtimeID == "" {
		if ctx.Err() != nil {
			t.Fatal("runtime did not register")
		}
		time.Sleep(100 * time.Millisecond)
		f.QueryRow(t, `SELECT COALESCE((SELECT id::text FROM agent_runtime WHERE workspace_id=$1 AND daemon_id='reporttest' AND provider='claude' AND status='online'),'')`, testWorkspaceID).Scan(&runtimeID)
	}
	agentID := f.Agent(t, "report test", runtimeID, testutil.Cols{"runtime_mode": "local"})
	issueID := f.Issue(t, "report test")
	taskID := f.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "max_attempts": 1})
	var status, failure string
	var finished bool
	for deadline := time.Now().Add(35 * time.Second); time.Now().Before(deadline); {
		f.QueryRow(t, `SELECT status, completed_at IS NOT NULL, COALESCE(error,'') FROM agent_task_queue WHERE id=$1`, taskID).Scan(&status, &finished, &failure)
		if finished {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status != "failed" || !finished || !strings.Contains(failure, "deliberate provider failure") {
		t.Errorf("server task status=%s finished=%t failure=%q, want the provider failure after env list", status, finished, failure)
	}
	log, err := os.ReadFile(filepath.Join(dir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"environment", "enqueue_report"} {
		if strings.Contains(string(log), `unknown service op "`+op+`"`) || strings.Contains(string(log), `unknown service op \"`+op+`\"`) {
			t.Errorf("supervisor rejected %s", op)
		}
	}
	// A systemd control-group stop sends SIGTERM to the worker as well as its parent.
	statusCmd := exec.CommandContext(ctx, bin, "daemon", "status", "--profile", profile, "--output", "json")
	statusCmd.Dir = home
	statusCmd.Env = cmd.Env
	out, err := statusCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var health struct {
		PID         int
		Generations []supervisor.WorkerInfo
	}
	if err := json.Unmarshal(out, &health); err != nil || health.PID != cmd.Process.Pid || len(health.Generations) != 1 {
		t.Fatalf("unexpected status %s (%v)", out, err)
	}
	workerPID := health.Generations[0].Process.PID
	current, err := supervisor.ReadProcessIdentity(workerPID)
	if workerPID <= 1 || err != nil || !health.Generations[0].Process.Matches(current) {
		t.Fatal("worker identity mismatch")
	}
	if err := syscall.Kill(workerPID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("supervisor shutdown: %v", err)
	}
	if err := syscall.Kill(workerPID, 0); err != syscall.ESRCH {
		t.Errorf("worker still present: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "daemon.shutdown.json"))
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		PID   int
		Clean bool `json:"cleanup_confirmed"`
	}
	if err := json.Unmarshal(data, &result); err != nil || !result.Clean || result.PID != cmd.Process.Pid {
		t.Errorf("shutdown result = %s (%v)", data, err)
	}
}

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const wakeupGuardIssue = "a57c0511-1ebc-471d-a314-438ca16cc75d"

// runWakeupGuarded runs the real `issue wakeup` command (the one agents reach
// through MULTICA_CLI_PATH, no shim in front) under a signed policy that routes
// status checks to cheap-agent. It returns the exit the guard asked for, stderr,
// the decision log and how many API calls reached the server.
func runWakeupGuarded(t *testing.T, action, policyJSON, agent string, args ...string) (code int, errs, log string, apiCalls int32) {
	t.Helper()
	t.Chdir(t.TempDir())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"wake","enabled":true}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test")
	t.Setenv("MULTICA_AGENT_ID", agent)
	dir := t.TempDir()
	policy := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policy, []byte(policyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(policyJSON))
	logFile := filepath.Join(dir, "log.jsonl")
	t.Setenv("MULTICA_GUARD_POLICY", policy)
	t.Setenv("MULTICA_GUARD_POLICY_SHA256", hex.EncodeToString(sum[:]))
	t.Setenv("MULTICA_GUARD_LOG", logFile)
	// A decision list read must never be needed here; point it at nothing.
	t.Setenv("MULTICA_GUARD_REAL_MULTICA", filepath.Join(dir, "none"))

	exit := 0
	guardExit = func(c int) { exit = c }
	t.Cleanup(func() { guardExit = os.Exit })

	var e bytes.Buffer
	cmd := newIssueWakeupCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&e)
	cmd.SetArgs(append([]string{action}, args...))
	_ = cmd.Execute()
	b, _ := os.ReadFile(logFile)
	return exit, e.String(), string(b), calls.Load()
}

func routePolicy(action string) string {
	return `{"version":1,"plugins":[` +
		`{"name":"wakeup-create","match":{"tool":"multica","subcommand":["issue","wakeup","create"]},"action":"` + action + `","builtin":"wakeup-route","targets":["cheap-agent"]},` +
		`{"name":"wakeup-update","match":{"tool":"multica","subcommand":["issue","wakeup","update"]},"action":"` + action + `","builtin":"wakeup-route","targets":["cheap-agent"]}]}`
}

func TestIssueWakeupCreateDeniedBeforeAnyAPIWrite(t *testing.T) {
	code, errs, log, calls := runWakeupGuarded(t, "create", routePolicy("deny"), "strong-agent",
		wakeupGuardIssue, "--kind", "at", "--after", "10m", "--instruction", "check CI")
	if code != 2 || !strings.Contains(errs, "status-check wakeups run on a cheap agent") {
		t.Errorf("exit %d errs %q", code, errs)
	}
	if calls != 0 {
		t.Errorf("a denied wakeup reached the API %d times", calls)
	}
	if !strings.Contains(log, `"action":"refused"`) {
		t.Errorf("log %q", log)
	}
}

func TestIssueWakeupUpdateDeniedBeforeAnyAPIWrite(t *testing.T) {
	code, errs, _, calls := runWakeupGuarded(t, "update", routePolicy("deny"), "strong-agent",
		wakeupGuardIssue, "wake-1", "--agent-id", "strong-agent", "--kind", "at", "--after", "10m", "--instruction", "check CI")
	if code != 2 || !strings.Contains(errs, "status-check wakeups run on a cheap agent") || calls != 0 {
		t.Errorf("exit %d errs %q api calls %d", code, errs, calls)
	}
}

func TestIssueWakeupPassesTargetsAndJudgment(t *testing.T) {
	base := []string{wakeupGuardIssue, "--kind", "at", "--after", "10m"}
	for _, tc := range []struct {
		name, agent string
		extra       []string
	}{
		{"creator is a target", "cheap-agent", []string{"--instruction", "check CI"}},
		{"--agent-id is a target", "strong-agent", []string{"--agent-id", "cheap-agent", "--instruction", "check CI"}},
		{"Judgment line", "strong-agent", []string{"--instruction", "Judgment: needs the author's plan\ncheck CI"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, errs, _, calls := runWakeupGuarded(t, "create", routePolicy("deny"), tc.agent, append(append([]string{}, base...), tc.extra...)...)
			if code != 0 || errs != "" || calls != 1 {
				t.Errorf("exit %d errs %q api calls %d", code, errs, calls)
			}
		})
	}
}

func TestIssueWakeupShadowHitRunsTheCall(t *testing.T) {
	code, errs, log, calls := runWakeupGuarded(t, "create", routePolicy("shadow"), "strong-agent",
		wakeupGuardIssue, "--kind", "at", "--after", "10m", "--instruction", "check CI")
	if code != 0 || errs != "" || calls != 1 || !strings.Contains(log, `"action":"shadow-hit"`) {
		t.Errorf("exit %d errs %q api calls %d log %q", code, errs, calls, log)
	}
}

func TestIssueWakeupWithoutRouteTargetsIsNotChecked(t *testing.T) {
	policy := `{"version":1,"plugins":[{"name":"wakeup-create","match":{"tool":"multica","subcommand":["issue","wakeup","create"]},"action":"deny","builtin":"wakeup-route"}]}`
	code, _, log, calls := runWakeupGuarded(t, "create", policy, "strong-agent",
		wakeupGuardIssue, "--kind", "at", "--after", "10m", "--instruction", "check CI")
	if code != 0 || calls != 1 || log != "" {
		t.Errorf("exit %d api calls %d log %q", code, calls, log)
	}
}

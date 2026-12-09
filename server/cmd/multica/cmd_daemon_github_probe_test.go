package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
)

func resetGitHubTokenProbeFlags() {
	_ = daemonGitHubTokenProbeCmd.Flags().Set("task-id", "")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("repo-id", "0")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("launch-path", "")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("permissions", "contents=read,metadata=read")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("daemon-sandbox", "")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("omit-daemon-sandbox", "false")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("daemon-id", "")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("github-api-base", "")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("output", "text")
}

func TestDaemonGitHubTokenProbeHelpAndTaskGuard(t *testing.T) {
	var helpOut bytes.Buffer
	daemonCmd.SetOut(&helpOut)
	t.Cleanup(func() { daemonCmd.SetOut(nil) })
	if err := daemonCmd.Help(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(helpOut.String(), "github-token-probe") {
		t.Fatalf("daemon --help missing github-token-probe:\n%s", helpOut.String())
	}

	t.Setenv("MULTICA_TASK_ID", "task-inside")
	t.Setenv("MULTICA_AGENT_ID", "agent-inside")
	resetGitHubTokenProbeFlags()
	_ = daemonGitHubTokenProbeCmd.Flags().Set("task-id", "task-1")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("repo-id", "42")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("launch-path", "/runs/task-1/repo")
	err := runDaemonGitHubTokenProbe(daemonGitHubTokenProbeCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "daemon-managed task") {
		t.Fatalf("expected daemon-managed task refusal, got: %v", err)
	}
}

func TestDaemonGitHubTokenProbeRequiresDaemonCredentialNeverUsesOwnerPAT(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")

	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	if err := cli.SaveCLIConfig(cli.CLIConfig{
		ServerURL:   srv.URL,
		WorkspaceID: "ws-1",
		Token:       "mul_owner_pat_must_never_be_sent",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".multica", "daemon.id"), []byte("11111111-1111-7111-8111-111111111111\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	resetGitHubTokenProbeFlags()
	_ = daemonGitHubTokenProbeCmd.Flags().Set("task-id", "task-1")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("repo-id", "42")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("launch-path", "/runs/task-1/repo")
	err := runDaemonGitHubTokenProbe(daemonGitHubTokenProbeCmd, nil)
	if err == nil {
		t.Fatal("expected error when no daemon credential (mdt_) exists")
	}
	if called {
		t.Fatal("probe contacted server with owner PAT when no mdt_ daemon credential existed")
	}
}

func TestDaemonGitHubTokenProbeMintsRevokesAndHidesSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")

	const mintedSecret = "ghs_minted_probe_secret_never_print"
	const daemonSecret = "mdt_host_daemon_secret_never_print"
	const daemonID = "11111111-1111-7111-8111-111111111111"

	var revokedToken string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
			revokedToken = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ghSrv.Close()

	var gotAuth, gotPath string
	var gotBody map[string]any
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      mintedSecret,
			"expires_at": "2026-12-09T08:00:00Z",
			"bot_login":  "probe-app[bot]",
		})
	}))
	defer apiSrv.Close()

	if err := cli.SaveCLIConfig(cli.CLIConfig{
		ServerURL:   apiSrv.URL,
		WorkspaceID: "ws-1",
		Token:       "mul_owner_pat_must_not_be_used",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".multica", "daemon.id"), []byte(daemonID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveDaemonCredential("", daemon.DaemonCredential{
		Token:       daemonSecret,
		ExpiresAt:   time.Now().Add(time.Hour),
		WorkspaceID: "ws-1",
		DaemonID:    daemonID,
		ServerURL:   apiSrv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	daemonGitHubTokenProbeCmd.SetOut(&stdout)
	daemonGitHubTokenProbeCmd.SetErr(&stderr)
	t.Cleanup(func() {
		daemonGitHubTokenProbeCmd.SetOut(nil)
		daemonGitHubTokenProbeCmd.SetErr(nil)
	})

	resetGitHubTokenProbeFlags()
	_ = daemonGitHubTokenProbeCmd.Flags().Set("task-id", "task-123")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("repo-id", "42")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("launch-path", "/runs/task-123/repo")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("github-api-base", ghSrv.URL)

	if err := runDaemonGitHubTokenProbe(daemonGitHubTokenProbeCmd, nil); err != nil {
		t.Fatalf("runDaemonGitHubTokenProbe: %v", err)
	}

	if gotAuth != "Bearer "+daemonSecret {
		t.Fatalf("Authorization = %q, want Bearer %s", gotAuth, daemonSecret)
	}
	if gotPath != "/api/daemon/tasks/task-123/github/token" {
		t.Fatalf("path = %q, want /api/daemon/tasks/task-123/github/token", gotPath)
	}
	if revokedToken != mintedSecret {
		t.Fatalf("revoked token = %q, want %q", revokedToken, mintedSecret)
	}
	out := stdout.String() + stderr.String()
	if strings.Contains(out, mintedSecret) || strings.Contains(out, daemonSecret) {
		t.Fatalf("probe output leaked secret:\n%s", out)
	}
	for _, want := range []string{"outcome=minted", "bot_login=probe-app[bot]", "expires_at=2026-12-09T08:00:00Z", "task_id=task-123", "repo_id=42"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout missing %q:\n%s", want, stdout.String())
		}
	}

	// JSON output mode also never leaks secrets.
	stdout.Reset()
	stderr.Reset()
	revokedToken = ""
	_ = daemonGitHubTokenProbeCmd.Flags().Set("output", "json")
	if err := runDaemonGitHubTokenProbe(daemonGitHubTokenProbeCmd, nil); err != nil {
		t.Fatalf("runDaemonGitHubTokenProbe(--output json): %v", err)
	}
	if revokedToken != mintedSecret {
		t.Fatalf("json mode revoked token = %q, want %q", revokedToken, mintedSecret)
	}
	var jsonOut map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &jsonOut); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if jsonOut["outcome"] != "minted" || jsonOut["revoked"] != true || jsonOut["bot_login"] != "probe-app[bot]" {
		t.Fatalf("unexpected jsonOut: %#v", jsonOut)
	}
	if strings.Contains(stdout.String()+stderr.String(), mintedSecret) || strings.Contains(stdout.String()+stderr.String(), daemonSecret) {
		t.Fatalf("json output leaked secret:\n%s", stdout.String()+stderr.String())
	}
}

func TestDaemonGitHubTokenProbeRevokeFailureStillHidesSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")

	const mintedSecret = "ghs_minted_revoke_fail_secret"
	const daemonSecret = "mdt_daemon_revoke_fail_secret"
	const daemonID = "11111111-1111-7111-8111-111111111111"

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ghSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      mintedSecret,
			"expires_at": "2026-12-09T08:00:00Z",
			"bot_login":  "probe-app[bot]",
		})
	}))
	defer apiSrv.Close()

	if err := cli.SaveCLIConfig(cli.CLIConfig{ServerURL: apiSrv.URL, WorkspaceID: "ws-1"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".multica", "daemon.id"), []byte(daemonID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveDaemonCredential("", daemon.DaemonCredential{
		Token:       daemonSecret,
		ExpiresAt:   time.Now().Add(time.Hour),
		WorkspaceID: "ws-1",
		DaemonID:    daemonID,
		ServerURL:   apiSrv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	daemonGitHubTokenProbeCmd.SetOut(&stdout)
	daemonGitHubTokenProbeCmd.SetErr(&stderr)
	t.Cleanup(func() {
		daemonGitHubTokenProbeCmd.SetOut(nil)
		daemonGitHubTokenProbeCmd.SetErr(nil)
	})

	resetGitHubTokenProbeFlags()
	_ = daemonGitHubTokenProbeCmd.Flags().Set("task-id", "task-rev-fail")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("repo-id", "42")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("launch-path", "/runs/task-rev-fail/repo")
	_ = daemonGitHubTokenProbeCmd.Flags().Set("github-api-base", ghSrv.URL)

	err := runDaemonGitHubTokenProbe(daemonGitHubTokenProbeCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "revocation failed") {
		t.Fatalf("expected revocation failure error, got: %v", err)
	}
	if strings.Contains(stdout.String()+stderr.String()+err.Error(), mintedSecret) {
		t.Fatalf("secret leaked on revoke failure: out=%s err=%v", stdout.String(), err)
	}
	if !strings.Contains(stdout.String(), "revoked=false") {
		t.Fatalf("expected revoked=false in stdout, got: %s", stdout.String())
	}
}

func TestDaemonGitHubTokenProbeRefusalsAndSandboxFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")

	const daemonID = "11111111-1111-7111-8111-111111111111"
	const daemonSecret = "mdt_host_daemon_secret_nc"

	var lastBody map[string]any
	var nextMsg string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": nextMsg})
	}))
	defer apiSrv.Close()

	if err := cli.SaveCLIConfig(cli.CLIConfig{ServerURL: apiSrv.URL, WorkspaceID: "ws-1"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".multica", "daemon.id"), []byte(daemonID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveDaemonCredential("", daemon.DaemonCredential{
		Token:       daemonSecret,
		ExpiresAt:   time.Now().Add(time.Hour),
		WorkspaceID: "ws-1",
		DaemonID:    daemonID,
		ServerURL:   apiSrv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		omitSandbox  bool
		sandboxJSON  string
		taskID       string
		serverMsg    string
		checkPayload func(t *testing.T, body map[string]any)
	}{
		{
			name:        "NC1 omit daemon_sandbox",
			omitSandbox: true,
			taskID:      "task-nc1",
			serverMsg:   "stored daemon_sandbox is missing, unsafe or differs from the request; update daemon registration and retry",
			checkPayload: func(t *testing.T, body map[string]any) {
				if _, exists := body["daemon_sandbox"]; exists {
					t.Fatalf("expected daemon_sandbox omitted, got %v", body["daemon_sandbox"])
				}
			},
		},
		{
			name:      "NC2 heartbeat stale",
			taskID:    "task-nc2",
			serverMsg: "runtime heartbeat is older than 90 seconds; wait for a fresh heartbeat and retry",
		},
		{
			name:        "NC3 unsandboxed_paths",
			sandboxJSON: `{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["/tmp"]}`,
			taskID:      "task-nc3",
			serverMsg:   "stored daemon_sandbox is missing, unsafe or differs from the request; update daemon registration and retry",
			checkPayload: func(t *testing.T, body map[string]any) {
				sb, _ := body["daemon_sandbox"].(map[string]any)
				paths, _ := sb["unsandboxed_paths"].([]any)
				if len(paths) != 1 || paths[0] != "/tmp" {
					t.Fatalf("unexpected daemon_sandbox payload: %#v", body["daemon_sandbox"])
				}
			},
		},
		{
			name:      "NC4 other runtime/daemon",
			taskID:    "task-nc4",
			serverMsg: "task is not assigned to a runtime owned by this daemon; retry after runtime dispatch",
		},
		{
			name:      "NC5 task not running",
			taskID:    "task-nc5",
			serverMsg: "task is not running on this routed launch path; retry after the task is dispatched to this runtime",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nextMsg = tc.serverMsg
			resetGitHubTokenProbeFlags()
			_ = daemonGitHubTokenProbeCmd.Flags().Set("task-id", tc.taskID)
			_ = daemonGitHubTokenProbeCmd.Flags().Set("repo-id", "42")
			_ = daemonGitHubTokenProbeCmd.Flags().Set("launch-path", "/runs/"+tc.taskID+"/repo")
			if tc.omitSandbox {
				_ = daemonGitHubTokenProbeCmd.Flags().Set("omit-daemon-sandbox", "true")
			}
			if tc.sandboxJSON != "" {
				_ = daemonGitHubTokenProbeCmd.Flags().Set("daemon-sandbox", tc.sandboxJSON)
			}
			err := runDaemonGitHubTokenProbe(daemonGitHubTokenProbeCmd, nil)
			if err == nil {
				t.Fatal("expected non-nil error on HTTP 403 refusal")
			}
			if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), tc.serverMsg) {
				t.Fatalf("err = %q, want status 403 and %q", err.Error(), tc.serverMsg)
			}
			if strings.Contains(err.Error(), daemonSecret) {
				t.Fatalf("error leaked daemon token: %v", err)
			}
			if tc.checkPayload != nil {
				tc.checkPayload(t, lastBody)
			}
		})
	}
}

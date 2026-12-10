package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDaemonCredentialStoreSaveAndResolve(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")

	cred := DaemonCredential{
		Token:       "mdt_host_secret_1234",
		ExpiresAt:   time.Now().Add(time.Hour).UTC(),
		WorkspaceID: "ws-1",
		DaemonID:    "daemon-1",
		ServerURL:   "https://multica.example:19444",
	}
	if err := SaveDaemonCredential("", cred); err != nil {
		t.Fatalf("SaveDaemonCredential: %v", err)
	}

	path := filepath.Join(home, ".multica", daemonCredentialsFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credential file perm = %o, want 0600", perm)
	}

	got, err := ResolveDaemonCredential("", "wss://multica.example:19444/ws", "", "daemon-1")
	if err != nil {
		t.Fatalf("ResolveDaemonCredential(single): %v", err)
	}
	if got.Token != cred.Token || got.WorkspaceID != "ws-1" {
		t.Fatalf("got = %+v, want %+v", got, cred)
	}

	// Reject non-mdt_ tokens.
	if err := SaveDaemonCredential("", DaemonCredential{
		Token:       "mul_owner_pat",
		ExpiresAt:   time.Now().Add(time.Hour),
		WorkspaceID: "ws-1",
		DaemonID:    "daemon-1",
		ServerURL:   "https://multica.example:19444",
	}); err == nil {
		t.Fatal("expected error saving non-mdt_ token")
	}

	// Second workspace triggers ambiguity without --workspace-id.
	if err := SaveDaemonCredential("", DaemonCredential{
		Token:       "mdt_host_secret_5678",
		ExpiresAt:   time.Now().Add(time.Hour).UTC(),
		WorkspaceID: "ws-2",
		DaemonID:    "daemon-1",
		ServerURL:   "https://multica.example:19444",
	}); err != nil {
		t.Fatalf("SaveDaemonCredential(ws-2): %v", err)
	}
	if _, err := ResolveDaemonCredential("", "https://multica.example:19444", "", "daemon-1"); err == nil {
		t.Fatal("expected ambiguous workspace error when multiple credentials match")
	}
	got2, err := ResolveDaemonCredential("", "https://multica.example:19444", "ws-2", "daemon-1")
	if err != nil || got2.Token != "mdt_host_secret_5678" {
		t.Fatalf("ResolveDaemonCredential(ws-2): got=%+v err=%v", got2, err)
	}

	// Expired credentials are never returned.
	if err := SaveDaemonCredential("", DaemonCredential{
		Token:       "mdt_expired",
		ExpiresAt:   time.Now().Add(-time.Minute).UTC(),
		WorkspaceID: "ws-expired",
		DaemonID:    "daemon-1",
		ServerURL:   "https://multica.example:19444",
	}); err != nil {
		t.Fatalf("SaveDaemonCredential(expired): %v", err)
	}
	if _, err := ResolveDaemonCredential("", "https://multica.example:19444", "ws-expired", "daemon-1"); err == nil {
		t.Fatal("expected error for expired daemon credential")
	}
	if !DaemonCredentialExpiringSoon("", "https://multica.example:19444", "ws-expired", "daemon-1", 6*time.Hour) {
		t.Fatal("expected expired credential to report expiring soon")
	}
	if DaemonCredentialExpiringSoon("", "https://multica.example:19444", "ws-2", "daemon-1", 30*time.Minute) {
		t.Fatal("expected 1h credential not to report expiring within 30m")
	}
	if DaemonCredentialExpiringSoon("", "https://multica.example:19444", "ws-missing", "daemon-1", 6*time.Hour) {
		t.Fatal("expected missing credential not to report expiring soon")
	}
}

func TestDaemonRegisterPersistsDaemonTokenWithoutLoggingIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")

	const secretDaemonToken = "mdt_register_secret_9999"
	var sawIssueFlag bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/register" {
			w.WriteHeader(http.StatusOK)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if v, ok := body["issue_daemon_token"].(bool); ok && v {
			sawIssueFlag = true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RegisterResponse{
			Runtimes:             []Runtime{{ID: "rt-1", Name: "Claude", Provider: "claude", Status: "online"}},
			Repos:                []RepoData{},
			DaemonToken:          secretDaemonToken,
			DaemonTokenExpiresAt: ptrTime(time.Now().Add(24 * time.Hour).UTC()),
		})
	}))
	defer srv.Close()

	logger, logBuf := egressTestLog()
	d := New(Config{
		ServerBaseURL:  srv.URL,
		DaemonID:       "daemon-reg-test",
		WorkspacesRoot: t.TempDir(),
		Agents:         map[string]AgentEntry{"claude": {Path: "/usr/bin/true"}},
	}, logger)
	t.Cleanup(stubAgentVersion(t))

	var (
		resp *RegisterResponse
		err  error
	)
	if lockErr := d.withWorkspaceRegisterLock("ws-reg", func() error {
		resp, _, _, err = d.registerRuntimesForWorkspaceLocked(context.Background(), "ws-reg")
		return err
	}); lockErr != nil {
		t.Fatalf("registerRuntimesForWorkspaceLocked: %v", lockErr)
	}
	if !sawIssueFlag {
		t.Fatal("register payload did not request issue_daemon_token=true")
	}
	if resp.DaemonToken != secretDaemonToken {
		t.Fatalf("resp.DaemonToken = %q, want %q", resp.DaemonToken, secretDaemonToken)
	}
	if strings.Contains(logBuf.String(), secretDaemonToken) {
		t.Fatalf("daemon logs exposed daemon token:\n%s", logBuf.String())
	}

	got, err := ResolveDaemonCredential("", srv.URL, "ws-reg", "daemon-reg-test")
	if err != nil {
		t.Fatalf("ResolveDaemonCredential: %v", err)
	}
	if got.Token != secretDaemonToken {
		t.Fatalf("stored token = %q, want %q", got.Token, secretDaemonToken)
	}
}

func TestSyncWorkspacesRefreshesExpiringDaemonCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")

	const (
		workspaceID   = "ws-sync"
		daemonID      = "daemon-sync-test"
		freshToken    = "mdt_fresh_secret_1111"
		expiringToken = "mdt_expiring_secret_2222"
		newToken      = "mdt_refreshed_secret_3333"
	)

	var (
		registerCalls atomic.Int32
		sawIssueFlag  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/daemon/workspaces":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]WorkspaceInfo{{ID: workspaceID, Name: "ws"}})
		case "/api/daemon/register":
			registerCalls.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if v, ok := body["issue_daemon_token"].(bool); ok && v {
				sawIssueFlag.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(RegisterResponse{
				Runtimes:             []Runtime{{ID: "rt-1", Name: "Claude", Provider: "claude", Status: "online"}},
				Repos:                []RepoData{},
				DaemonToken:          newToken,
				DaemonTokenExpiresAt: ptrTime(time.Now().Add(24 * time.Hour).UTC()),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	logger, logBuf := egressTestLog()
	d := New(Config{
		ServerBaseURL:  srv.URL,
		DaemonID:       daemonID,
		WorkspacesRoot: t.TempDir(),
		Agents:         map[string]AgentEntry{"claude": {Path: "/usr/bin/true"}},
	}, logger)
	t.Cleanup(stubAgentVersion(t))
	d.workspaces[workspaceID] = newWorkspaceState(workspaceID, []string{"rt-1"}, "v1", nil, nil)

	// Credential with >6h remaining must not trigger a re-registration.
	if err := SaveDaemonCredential("", DaemonCredential{
		Token:       freshToken,
		ExpiresAt:   time.Now().Add(12 * time.Hour).UTC(),
		WorkspaceID: workspaceID,
		DaemonID:    daemonID,
		ServerURL:   srv.URL,
	}); err != nil {
		t.Fatalf("SaveDaemonCredential(fresh): %v", err)
	}
	if err := d.syncWorkspacesFromAPI(context.Background(), false); err != nil {
		t.Fatalf("syncWorkspacesFromAPI(fresh): %v", err)
	}
	if got := registerCalls.Load(); got != 0 {
		t.Fatalf("syncWorkspacesFromAPI(fresh) called register %d times, want 0", got)
	}
	cred, err := ResolveDaemonCredential("", srv.URL, workspaceID, daemonID)
	if err != nil || cred.Token != freshToken {
		t.Fatalf("ResolveDaemonCredential(fresh) = %+v, err=%v; want token %q", cred, err, freshToken)
	}

	// Credential expiring within 6h must re-register builtins with issue_daemon_token=true and persist the new token.
	if err := SaveDaemonCredential("", DaemonCredential{
		Token:       expiringToken,
		ExpiresAt:   time.Now().Add(2 * time.Hour).UTC(),
		WorkspaceID: workspaceID,
		DaemonID:    daemonID,
		ServerURL:   srv.URL,
	}); err != nil {
		t.Fatalf("SaveDaemonCredential(expiring): %v", err)
	}
	if err := d.syncWorkspacesFromAPI(context.Background(), false); err != nil {
		t.Fatalf("syncWorkspacesFromAPI(expiring): %v", err)
	}
	if got := registerCalls.Load(); got != 1 {
		t.Fatalf("syncWorkspacesFromAPI(expiring) called register %d times, want 1", got)
	}
	if !sawIssueFlag.Load() {
		t.Fatal("refresh register payload did not request issue_daemon_token=true")
	}
	cred, err = ResolveDaemonCredential("", srv.URL, workspaceID, daemonID)
	if err != nil || cred.Token != newToken {
		t.Fatalf("ResolveDaemonCredential(refreshed) = %+v, err=%v; want token %q", cred, err, newToken)
	}
	if strings.Contains(logBuf.String(), newToken) {
		t.Fatalf("daemon logs exposed refreshed daemon token:\n%s", logBuf.String())
	}
}

func ptrTime(tm time.Time) *time.Time { return &tm }

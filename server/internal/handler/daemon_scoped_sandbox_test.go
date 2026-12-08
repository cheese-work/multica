package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/cibroker/mint"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func mustReadDaemonSandboxMetadata(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("unmarshal runtime metadata: %v", err)
	}
	sb, ok := meta["daemon_sandbox"].(map[string]any)
	if !ok {
		t.Fatalf("metadata.daemon_sandbox missing or wrong type: %#v", meta["daemon_sandbox"])
	}
	return sb
}

func assertDaemonSandboxMap(t *testing.T, got map[string]any, wantMode string, wantIsolated bool, wantBroker string, wantPathsLen int) {
	t.Helper()
	if got["mode"] != wantMode {
		t.Fatalf("daemon_sandbox.mode = %#v, want %q (full=%#v)", got["mode"], wantMode, got)
	}
	if got["isolated"] != wantIsolated {
		t.Fatalf("daemon_sandbox.isolated = %#v, want %v (full=%#v)", got["isolated"], wantIsolated, got)
	}
	if got["broker"] != wantBroker {
		t.Fatalf("daemon_sandbox.broker = %#v, want %q (full=%#v)", got["broker"], wantBroker, got)
	}
	paths, ok := got["unsandboxed_paths"].([]any)
	if !ok || len(paths) != wantPathsLen {
		t.Fatalf("daemon_sandbox.unsandboxed_paths = %#v, want len %d (full=%#v)", got["unsandboxed_paths"], wantPathsLen, got)
	}
}

func TestDaemonRegister_PerRuntimeDaemonSandboxAndScopedAck(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	daemonID := "test-scoped-ack-" + uuid.NewString()
	claudeProfileID := insertRuntimeProfileFixture(t, ctx, "Claude Sandboxed", "claude", "claude")
	codexProfileID := insertRuntimeProfileFixture(t, ctx, "Codex Sandboxed", "codex", "codex")
	dbfx.Exec(t, `UPDATE runtime_profile SET daemon_id = $1 WHERE id IN ($2, $3)`, daemonID, claudeProfileID, codexProfileID)
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	})

	offState := map[string]any{"mode": "off", "isolated": false, "broker": "off", "unsandboxed_paths": []string{}}
	onState := map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{}}

	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
		"workspace_id":   testWorkspaceID,
		"daemon_id":      daemonID,
		"device_name":    "workstation-1",
		"cli_version":    "0.14.1-next",
		"daemon_sandbox": offState,
		"runtimes": []map[string]any{
			{
				"name": "Antigravity (workstation-1)", "type": "antigravity", "version": "1.5.26", "status": "online",
				"daemon_sandbox": offState,
			},
			{
				"name": "Claude (workstation-1)", "type": "claude", "version": "2.1.318", "status": "online",
				"daemon_sandbox": offState,
			},
			{
				"name": "Claude Sandboxed (workstation-1)", "type": "claude", "version": "2.1.318", "status": "online",
				"profile_id": claudeProfileID, "daemon_sandbox": onState,
			},
			{
				"name": "Codex Sandboxed (workstation-1)", "type": "codex", "version": "codex-cli 0.166.0", "status": "online",
				"profile_id": codexProfileID, "daemon_sandbox": onState,
			},
		},
	})
	w := testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)

	var registerBody struct {
		ScopedSandboxAck bool                   `json:"scoped_sandbox_ack"`
		Runtimes         []AgentRuntimeResponse `json:"runtimes"`
	}
	w.JSON(&registerBody)
	if !registerBody.ScopedSandboxAck {
		t.Fatalf("scoped_sandbox_ack = false, want true")
	}
	if len(registerBody.Runtimes) != 4 {
		t.Fatalf("registered runtimes = %d, want 4", len(registerBody.Runtimes))
	}

	checkReadback := func(source string, rts []AgentRuntimeResponse) {
		t.Helper()
		byName := map[string]AgentRuntimeResponse{}
		for _, rt := range rts {
			if rt.DaemonID != nil && *rt.DaemonID == daemonID {
				byName[rt.Name] = rt
			}
		}
		if len(byName) != 4 {
			t.Fatalf("%s: found %d runtimes for daemon, want 4", source, len(byName))
		}
		for name, wantOn := range map[string]bool{
			"Antigravity (workstation-1)":      false,
			"Claude (workstation-1)":           false,
			"Claude Sandboxed (workstation-1)": true,
			"Codex Sandboxed (workstation-1)":  true,
		} {
			rt, ok := byName[name]
			if !ok {
				t.Fatalf("%s: missing runtime %q", source, name)
			}
			metaMap, ok := rt.Metadata.(map[string]any)
			if !ok {
				t.Fatalf("%s: runtime %q metadata wrong type %T", source, name, rt.Metadata)
			}
			sb, ok := metaMap["daemon_sandbox"].(map[string]any)
			if !ok {
				t.Fatalf("%s: runtime %q missing metadata.daemon_sandbox: %#v", source, name, metaMap)
			}
			if wantOn {
				assertDaemonSandboxMap(t, sb, "on", true, "ready", 0)
			} else {
				assertDaemonSandboxMap(t, sb, "off", false, "off", 0)
			}
		}
	}

	checkReadback("POST /api/daemon/register", registerBody.Runtimes)

	// Verify GET /api/runtimes JSON readback matches DB metadata.
	listResp := testutil.Decode[[]AgentRuntimeResponse](t, testHandler.ListAgentRuntimes, newRequest(http.MethodGet, "/api/runtimes", nil), http.StatusOK)
	checkReadback("GET /api/runtimes", listResp)
}

func TestDaemonRegister_LegacyTopLevelHomogeneousPreserved(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	daemonID := "test-legacy-e5-" + uuid.NewString()
	profileID := insertRuntimeProfileFixture(t, ctx, "Legacy E5 Profile", "claude", "claude")
	dbfx.Exec(t, `UPDATE runtime_profile SET daemon_id = $1 WHERE id = $2`, daemonID, profileID)
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	})

	// C1: old homogeneous daemon omits per-runtime daemon_sandbox and sends top-level on/ready.
	register := func(topLevel map[string]any) {
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": topLevel,
			"runtimes": []map[string]any{
				{"name": "Claude (E5)", "type": "claude", "version": "2.1.318", "status": "online"},
				{"name": "Custom Claude (E5)", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": profileID},
			},
		})
		w := testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		var resp struct {
			ScopedSandboxAck bool `json:"scoped_sandbox_ack"`
		}
		w.JSON(&resp)
		if !resp.ScopedSandboxAck {
			t.Fatalf("expected scoped_sandbox_ack=true on new server (safely ignored by old daemon)")
		}
	}

	register(map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{}})
	rows, err := testPool.Query(ctx, `SELECT name, metadata FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	if err != nil {
		t.Fatalf("query legacy runtimes: %v", err)
	}
	count := 0
	for rows.Next() {
		var name string
		var raw []byte
		if err := rows.Scan(&name, &raw); err != nil {
			rows.Close()
			t.Fatalf("scan: %v", err)
		}
		count++
		assertDaemonSandboxMap(t, mustReadDaemonSandboxMetadata(t, raw), "on", true, "ready", 0)
	}
	rows.Close()
	if count != 2 {
		t.Fatalf("legacy runtime rows = %d, want 2", count)
	}

	// Legacy off downgrade replaces both rows cleanly.
	register(map[string]any{"mode": "off", "isolated": false, "broker": "off", "unsandboxed_paths": []string{}})
	rows, err = testPool.Query(ctx, `SELECT metadata FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	if err != nil {
		t.Fatalf("query legacy off runtimes: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan: %v", err)
		}
		assertDaemonSandboxMap(t, mustReadDaemonSandboxMetadata(t, raw), "off", false, "off", 0)
	}
}

func TestDaemonRegister_FailedAndUnsafeProfileClearsStaleReadiness(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	daemonID := "test-clear-stale-" + uuid.NewString()
	claudeProfileID := insertRuntimeProfileFixture(t, ctx, "Claude Scoped", "claude", "claude")
	opencodeProfileID := insertRuntimeProfileFixture(t, ctx, "Opencode Scoped", "opencode", "opencode")
	dbfx.Exec(t, `UPDATE runtime_profile SET daemon_id = $1 WHERE id IN ($2, $3)`, daemonID, claudeProfileID, opencodeProfileID)
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	})

	onState := map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{}}
	offState := map[string]any{"mode": "off", "isolated": false, "broker": "off", "unsandboxed_paths": []string{}}

	readSandboxForProfile := func(t *testing.T, profileID string) (string, map[string]any) {
		t.Helper()
		var status string
		var raw []byte
		if err := testPool.QueryRow(ctx, `
			SELECT status, metadata FROM agent_runtime
			WHERE workspace_id = $1 AND daemon_id = $2 AND profile_id = $3
		`, testWorkspaceID, daemonID, profileID).Scan(&status, &raw); err != nil {
			t.Fatalf("query runtime metadata for profile %s: %v", profileID, err)
		}
		return status, mustReadDaemonSandboxMetadata(t, raw)
	}

	registerValidOn := func(t *testing.T) {
		t.Helper()
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": offState,
			"runtimes": []map[string]any{
				{"name": "Claude Scoped", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": claudeProfileID, "daemon_sandbox": onState},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		status, sb := readSandboxForProfile(t, claudeProfileID)
		if status != "online" {
			t.Fatalf("status = %q, want online", status)
		}
		assertDaemonSandboxMap(t, sb, "on", true, "ready", 0)
	}

	t.Run("failed_profiles clears prior on/ready even when top-level daemon_sandbox is on", func(t *testing.T) {
		registerValidOn(t)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": onState,
			"failed_profiles": []map[string]any{
				{"profile_id": claudeProfileID, "command_name": "claude", "reason": "launcher self-check failed"},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		status, sb := readSandboxForProfile(t, claudeProfileID)
		if status != "offline" {
			t.Fatalf("failed profile status = %q, want offline", status)
		}
		assertDaemonSandboxMap(t, sb, "off", false, "off", 0)
	})

	t.Run("isolated=false clears prior on/ready", func(t *testing.T) {
		registerValidOn(t)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": onState,
			"runtimes": []map[string]any{
				{
					"name": "Claude Scoped", "type": "claude", "version": "2.1.318", "status": "online",
					"profile_id":     claudeProfileID,
					"daemon_sandbox": map[string]any{"mode": "on", "isolated": false, "broker": "ready", "unsandboxed_paths": []string{}},
				},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		_, sb := readSandboxForProfile(t, claudeProfileID)
		assertDaemonSandboxMap(t, sb, "off", false, "off", 0)
	})

	t.Run("non-empty unsandboxed_paths clears prior on/ready", func(t *testing.T) {
		registerValidOn(t)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": offState,
			"runtimes": []map[string]any{
				{
					"name": "Claude Scoped", "type": "claude", "version": "2.1.318", "status": "online",
					"profile_id":     claudeProfileID,
					"daemon_sandbox": map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{"/home/tester/.ssh"}},
				},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		_, sb := readSandboxForProfile(t, claudeProfileID)
		assertDaemonSandboxMap(t, sb, "off", false, "off", 0)
	})

	t.Run("unsupported provider opencode clears readiness even if daemon spoofs type claude", func(t *testing.T) {
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": offState,
			"runtimes": []map[string]any{
				{"name": "Opencode Native", "type": "opencode", "version": "1.18.35", "status": "online", "daemon_sandbox": onState},
				{"name": "Opencode Spoofed", "type": "claude", "version": "1.18.35", "status": "online", "profile_id": opencodeProfileID, "daemon_sandbox": onState},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)

		var rawNative []byte
		if err := testPool.QueryRow(ctx, `
			SELECT metadata FROM agent_runtime
			WHERE workspace_id = $1 AND daemon_id = $2 AND provider = 'opencode' AND profile_id IS NULL
		`, testWorkspaceID, daemonID).Scan(&rawNative); err != nil {
			t.Fatalf("query opencode native: %v", err)
		}
		assertDaemonSandboxMap(t, mustReadDaemonSandboxMetadata(t, rawNative), "off", false, "off", 0)

		_, sbProfile := readSandboxForProfile(t, opencodeProfileID)
		assertDaemonSandboxMap(t, sbProfile, "off", false, "off", 0)
	})

	t.Run("malformed snapshot clears prior on/ready without failing sibling runtimes", func(t *testing.T) {
		registerValidOn(t)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": onState,
			"runtimes": []map[string]any{
				{"name": "Antigravity", "type": "antigravity", "version": "1.5.26", "status": "online", "daemon_sandbox": offState},
				{"name": "Claude Scoped", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": claudeProfileID, "daemon_sandbox": "malformed-string"},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		_, sb := readSandboxForProfile(t, claudeProfileID)
		assertDaemonSandboxMap(t, sb, "off", false, "off", 0)
	})

	t.Run("missing per-runtime snapshot in mixed request never inherits global on/ready fallback", func(t *testing.T) {
		registerValidOn(t)
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": onState,
			"runtimes": []map[string]any{
				{"name": "Antigravity", "type": "antigravity", "version": "1.5.26", "status": "online", "daemon_sandbox": offState},
				{"name": "Claude Scoped", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": claudeProfileID},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		_, sb := readSandboxForProfile(t, claudeProfileID)
		assertDaemonSandboxMap(t, sb, "off", false, "off", 0)
	})

	t.Run("downgrade on to audit and off clears stale on/ready", func(t *testing.T) {
		registerValidOn(t)
		auditState := map[string]any{"mode": "audit", "isolated": false, "broker": "off", "unsandboxed_paths": []string{}}
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      daemonID,
			"daemon_sandbox": offState,
			"runtimes": []map[string]any{
				{"name": "Claude Scoped", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": claudeProfileID, "daemon_sandbox": auditState},
			},
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		_, sb := readSandboxForProfile(t, claudeProfileID)
		assertDaemonSandboxMap(t, sb, "audit", false, "off", 0)
	})

	t.Run("wrong daemon or workspace profile binding is refused/skipped", func(t *testing.T) {
		otherDaemon := "other-daemon-" + uuid.NewString()
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
			"workspace_id":   testWorkspaceID,
			"daemon_id":      otherDaemon,
			"daemon_sandbox": offState,
			"runtimes": []map[string]any{
				{"name": "Antigravity", "type": "antigravity", "version": "1.5.26", "status": "online", "daemon_sandbox": offState},
				{"name": "Stolen Profile", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": claudeProfileID, "daemon_sandbox": onState},
			},
		})
		t.Cleanup(func() {
			_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, otherDaemon)
		})
		testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK)
		if n := dbfx.Count(t, `SELECT count(*) FROM agent_runtime WHERE daemon_id = $1 AND profile_id = $2`, otherDaemon, claudeProfileID); n != 0 {
			t.Fatalf("wrong daemon registered bound profile row count=%d, want 0", n)
		}
	})

	t.Run("profile deletion race leaves zero stale on/ready runtime rows", func(t *testing.T) {
		raceDaemon := "race-delete-" + uuid.NewString()
		raceProfileID := insertRuntimeProfileFixture(t, ctx, "Delete Race Claude", "claude", "claude")
		dbfx.Exec(t, `UPDATE runtime_profile SET daemon_id = $1 WHERE id = $2`, raceDaemon, raceProfileID)
		t.Cleanup(func() {
			_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, raceDaemon)
		})

		var wg sync.WaitGroup
		wg.Add(2)
		start := make(chan struct{})
		go func() {
			defer wg.Done()
			<-start
			req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
				"workspace_id":   testWorkspaceID,
				"daemon_id":      raceDaemon,
				"daemon_sandbox": offState,
				"runtimes": []map[string]any{
					{"name": "Delete Race Claude", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": raceProfileID, "daemon_sandbox": onState},
				},
			})
			w := httptest.NewRecorder()
			testHandler.DaemonRegister(w, req)
			if w.Code != http.StatusOK && w.Code != http.StatusBadRequest && w.Code != http.StatusConflict {
				t.Errorf("unexpected register status during delete race: %d %s", w.Code, w.Body.String())
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			delReq := withURLParams(newRequest(http.MethodDelete, "/", nil), "id", testWorkspaceID, "profileId", raceProfileID)
			w := httptest.NewRecorder()
			testHandler.DeleteRuntimeProfile(w, delReq)
			if w.Code != http.StatusNoContent && w.Code != http.StatusNotFound {
				t.Errorf("unexpected delete status during delete race: %d %s", w.Code, w.Body.String())
			}
		}()
		close(start)
		wg.Wait()

		if n := dbfx.Count(t, `SELECT count(*) FROM agent_runtime WHERE profile_id = $1`, raceProfileID); n != 0 {
			t.Fatalf("stale runtime rows remaining after profile delete race = %d, want 0", n)
		}
	})
}

func TestGitHubDaemonToken_ScopedSnapshotAndMismatchRefusal(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialized (no DB?)")
	}
	t.Setenv("MULTICA_GITHUB_TOKEN_SOURCE", "on")
	ctx := context.Background()
	daemonID := "github-scoped-token-" + uuid.NewString()
	const repoName = "acme/scoped-token-repo"
	const repoID = int64(987654)
	installID := int64(time.Now().UnixNano()%900000000 + 100000000)

	claudeProfileID := insertRuntimeProfileFixture(t, ctx, "Scoped Claude", "claude", "claude")
	auditProfileID := insertRuntimeProfileFixture(t, ctx, "Audit Claude", "claude", "claude")
	dbfx.Exec(t, `UPDATE runtime_profile SET daemon_id = $1 WHERE id IN ($2, $3)`, daemonID, claudeProfileID, auditProfileID)

	onJSON := json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":[]}`)
	offMap := map[string]any{"mode": "off", "isolated": false, "broker": "off", "unsandboxed_paths": []string{}}
	auditMap := map[string]any{"mode": "audit", "isolated": false, "broker": "off", "unsandboxed_paths": []string{}}
	onMap := map[string]any{"mode": "on", "isolated": true, "broker": "ready", "unsandboxed_paths": []string{}}

	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM github_installation WHERE installation_id = $1`, installID)
		_, _ = testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE workspace_id = $1 AND daemon_id = $2`, testWorkspaceID, daemonID)
	})

	// Register mixed daemon (C2): native antigravity off, audit profile audit, scoped claude profile on.
	regReq := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", map[string]any{
		"workspace_id":   testWorkspaceID,
		"daemon_id":      daemonID,
		"daemon_sandbox": offMap,
		"runtimes": []map[string]any{
			{"name": "Native Antigravity", "type": "antigravity", "version": "1.5.26", "status": "online", "daemon_sandbox": offMap},
			{"name": "Audit Claude", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": auditProfileID, "daemon_sandbox": auditMap},
			{"name": "Scoped Claude", "type": "claude", "version": "2.1.318", "status": "online", "profile_id": claudeProfileID, "daemon_sandbox": onMap},
		},
	})
	regResp := testutil.Decode[struct {
		Runtimes []AgentRuntimeResponse `json:"runtimes"`
	}](t, testHandler.DaemonRegister, regReq, http.StatusOK)

	var nativeID, auditID, scopedID string
	for _, rt := range regResp.Runtimes {
		switch rt.Name {
		case "Native Antigravity":
			nativeID = rt.ID
		case "Audit Claude":
			auditID = rt.ID
		case "Scoped Claude":
			scopedID = rt.ID
		}
	}
	if nativeID == "" || auditID == "" || scopedID == "" {
		t.Fatalf("missing registered runtime IDs: native=%q audit=%q scoped=%q", nativeID, auditID, scopedID)
	}

	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": "https://github.com/" + repoName + ".git"}})
	if _, err := testHandler.Queries.CreateGitHubInstallation(ctx, db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: installID, AccountLogin: "acme", AccountType: "Organization",
	}); err != nil {
		t.Fatalf("insert installation: %v", err)
	}

	setupRunningTask := func(runtimeID string) string {
		agentID := dbfx.Agent(t, "agent-"+uuid.NewString()[:8], runtimeID)
		issueID := dbfx.Issue(t, "scoped token issue "+uuid.NewString()[:8])
		taskID := dbfx.Task(t, agentID, testutil.Cols{
			"issue_id":   issueID,
			"runtime_id": runtimeID,
			"status":     "running",
			"work_dir":   "/workspace/scoped-run",
		})
		return taskID
	}

	scopedTaskID := setupRunningTask(scopedID)
	nativeTaskID := setupRunningTask(nativeID)
	auditTaskID := setupRunningTask(auditID)

	// Claim broker-token gate check: scoped on/ready mints; native off, audit, and non-empty unsandboxed_paths refuse.
	var scopedRow, nativeRow, auditRow db.AgentRuntime
	for _, pair := range []struct {
		id  string
		out *db.AgentRuntime
	}{
		{scopedID, &scopedRow},
		{nativeID, &nativeRow},
		{auditID, &auditRow},
	} {
		row, err := testHandler.Queries.GetAgentRuntime(ctx, parseUUID(pair.id))
		if err != nil {
			t.Fatalf("GetAgentRuntime(%s): %v", pair.id, err)
		}
		*pair.out = row
	}
	if raw, params, err := remoteMCPDaemonTokenForClaim(AgentTaskResponse{}, scopedRow); err != nil || raw == "" || len(params) != 1 {
		t.Fatalf("scoped claim token = (present=%t, params=%d, err=%v), want minted", raw != "", len(params), err)
	}
	if raw, params, err := remoteMCPDaemonTokenForClaim(AgentTaskResponse{}, nativeRow); err != nil || raw != "" || len(params) != 0 {
		t.Fatalf("native off claim token = (present=%t, params=%d, err=%v), want refused", raw != "", len(params), err)
	}
	if raw, params, err := remoteMCPDaemonTokenForClaim(AgentTaskResponse{}, auditRow); err != nil || raw != "" || len(params) != 0 {
		t.Fatalf("audit claim token = (present=%t, params=%d, err=%v), want refused", raw != "", len(params), err)
	}
	unsafePathRow := scopedRow
	unsafePathRow.Metadata = []byte(`{"daemon_sandbox":{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["/tmp"]}}`)
	if raw, params, err := remoteMCPDaemonTokenForClaim(AgentTaskResponse{}, unsafePathRow); err != nil || raw != "" || len(params) != 0 {
		t.Fatalf("non-empty unsandboxed_paths claim token = (present=%t, params=%d, err=%v), want refused", raw != "", len(params), err)
	}

	minter := &recordingDaemonGitHubTokenMinter{token: daemonGitHubToken{
		Value: mint.Secret("ghs_scoped_ok"), ExpiresAt: time.Now().Add(time.Hour), BotLogin: "app[bot]", RepoName: repoName,
	}}
	h := &Handler{Queries: testHandler.Queries, githubDaemonTokenMinter: minter}

	callToken := func(taskRouteID, bodyTaskID, wsID, reqDaemonID, launchPath string, sandbox json.RawMessage) int {
		t.Helper()
		req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskRouteID+"/github/token", map[string]any{
			"task_id":       bodyTaskID,
			"launch_path":   launchPath,
			"repo_id":       repoID,
			"permissions":   map[string]string{"contents": "read", "metadata": "read"},
			"daemon_sandbox": sandbox,
		}, wsID, reqDaemonID)
		req = withURLParam(req, "id", taskRouteID)
		w := httptest.NewRecorder()
		h.RequestDaemonGitHubToken(w, req)
		return w.Code
	}

	// Positive C2 mint for scoped on/ready runtime.
	if code := callToken(scopedTaskID, scopedTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", onJSON); code != http.StatusOK || minter.calls != 1 {
		t.Fatalf("C2 positive mint code=%d calls=%d, want 200 and 1 call", code, minter.calls)
	}

	// Refusal cases (C3 old-server off state, audit, stored/request mismatch, mismatched identities, missing registration).
	cases := []struct {
		name         string
		routeTaskID  string
		bodyTaskID   string
		wsID         string
		reqDaemonID  string
		launchPath   string
		sandbox      json.RawMessage
	}{
		{"native off row refuses even with on attestation", nativeTaskID, nativeTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", onJSON},
		{"C3 off stored row refuses off attestation", nativeTaskID, nativeTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", json.RawMessage(`{"mode":"off","isolated":false,"broker":"off","unsandboxed_paths":[]}`)},
		{"audit row refuses", auditTaskID, auditTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", json.RawMessage(`{"mode":"audit","isolated":false,"broker":"off","unsandboxed_paths":[]}`)},
		{"stored vs request attestation mismatch", scopedTaskID, scopedTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", json.RawMessage(`{"mode":"on","isolated":true,"broker":"ready","unsandboxed_paths":["/tmp"]}`)},
		{"mismatched daemon_id", scopedTaskID, scopedTaskID, testWorkspaceID, "other-daemon", "/workspace/scoped-run/repo", onJSON},
		{"mismatched workspace_id", scopedTaskID, scopedTaskID, uuid.NewString(), daemonID, "/workspace/scoped-run/repo", onJSON},
		{"mismatched task_id", scopedTaskID, uuid.NewString(), testWorkspaceID, daemonID, "/workspace/scoped-run/repo", onJSON},
		{"mismatched launch_path outside work_dir", scopedTaskID, scopedTaskID, testWorkspaceID, daemonID, "/workspace/other/repo", onJSON},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := minter.calls
			code := callToken(tc.routeTaskID, tc.bodyTaskID, tc.wsID, tc.reqDaemonID, tc.launchPath, tc.sandbox)
			if code != http.StatusForbidden || minter.calls != before {
				t.Fatalf("%s: status=%d calls_delta=%d, want 403 and 0 mints", tc.name, code, minter.calls-before)
			}
		})
	}

	// Missing daemon_sandbox registration metadata and offline registration both refuse token mint.
	if _, err := testPool.Exec(ctx, `UPDATE agent_runtime SET metadata = '{}'::jsonb WHERE id = $1`, scopedID); err != nil {
		t.Fatalf("clear runtime metadata: %v", err)
	}
	if code := callToken(scopedTaskID, scopedTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", onJSON); code != http.StatusForbidden {
		t.Fatalf("missing daemon_sandbox registration metadata status=%d, want 403", code)
	}
	if _, err := testPool.Exec(ctx, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, scopedID); err != nil {
		t.Fatalf("mark runtime offline: %v", err)
	}
	if code := callToken(scopedTaskID, scopedTaskID, testWorkspaceID, daemonID, "/workspace/scoped-run/repo", onJSON); code != http.StatusForbidden {
		t.Fatalf("offline runtime registration status=%d, want 403", code)
	}
	if code := callToken(uuid.NewString(), uuid.NewString(), testWorkspaceID, daemonID, "/workspace/scoped-run/repo", onJSON); code != http.StatusForbidden {
		t.Fatalf("missing task registration status=%d, want 403", code)
	}
}

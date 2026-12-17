package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// CHE-13227: what the server accepts as the approved content of an exception.
func TestPinRefusal(t *testing.T) {
	sha := strings.Repeat("a", 40)
	oid := strings.Repeat("b", 40)
	grant := db.RunCapabilityGrant{PinnedHeadSha: pgtype.Text{String: sha, Valid: true}, PinnedPaths: []string{".github/release-tools/**", "AGENTS.md"}}
	file := broker.PathPin{Mode: "100644", OID: oid}
	for name, tc := range map[string]struct {
		req  recordPinsRequest
		want string // "" accepts
	}{
		"file and deletion": {recordPinsRequest{sha, map[string]broker.PathPin{".github/release-tools/a.py": file, "AGENTS.md": {Deleted: true}}}, ""},
		"other commit":      {recordPinsRequest{strings.Repeat("c", 40), map[string]broker.PathPin{"AGENTS.md": file}}, "approved"},
		"no entries":        {recordPinsRequest{sha, nil}, "1 to"},
		"path not named":    {recordPinsRequest{sha, map[string]broker.PathPin{".github/workflows/x.yml": file}}, "does not name"},
		"traversal":         {recordPinsRequest{sha, map[string]broker.PathPin{"../AGENTS.md": file}}, "malformed path"},
		"absolute":          {recordPinsRequest{sha, map[string]broker.PathPin{"/AGENTS.md": file}}, "malformed path"},
		"bad entry":         {recordPinsRequest{sha, map[string]broker.PathPin{"AGENTS.md": {Mode: "120000", OID: oid}}}, "malformed entry"},
		"empty entry":       {recordPinsRequest{sha, map[string]broker.PathPin{"AGENTS.md": {}}}, "malformed entry"},
	} {
		t.Run(name, func(t *testing.T) {
			got := pinRefusal(grant, tc.req)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("pinRefusal = %q, want %q", got, tc.want)
			}
		})
	}
	tooMany := map[string]broker.PathPin{}
	for i := 0; i <= maxRecordedPins; i++ {
		tooMany[".github/release-tools/f"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+strings.Repeat("y", i/26)] = file
	}
	if got := pinRefusal(grant, recordPinsRequest{sha, tooMany}); !strings.Contains(got, "1 to") {
		t.Fatalf("pinRefusal for %d entries = %q", len(tooMany), got)
	}
}

// CHE-13227: the broker records the approved content of an exception once; the
// daemon read returns it; only the exception's own commit and paths are accepted.
func TestRecordProtectedPathPinsStoresOnceAndTheDaemonReadsThem(t *testing.T) {
	issueID := dbfx.Issue(t, "exception pins")
	// The daemon routes need a runtime bound to the daemon token's id and owner.
	const daemonID = "protected-path-pins-test"
	runtimeID, agentID, taskID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := testPool.Exec(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO agent_runtime (id, workspace_id, daemon_id, name, runtime_mode, provider, status, device_info, metadata, owner_id, last_seen_at) VALUES ($1,$2,$3,'pins-test','cloud','test','online','test','{}',$4,now())`, runtimeID, testWorkspaceID, daemonID, testUserID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id=$1`, runtimeID) })
	exec(`INSERT INTO agent (id, workspace_id, name, description, runtime_mode, runtime_config, runtime_id, owner_id) VALUES ($1,$2,'pins-test','','local','{}',$3,$4)`, agentID, testWorkspaceID, runtimeID, testUserID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id=$1`, agentID) })
	exec(`INSERT INTO agent_task_queue (id, agent_id, runtime_id, issue_id, status, priority, work_dir) VALUES ($1,$2,$3,$4,'running',0,'/workspace/pins-test')`, taskID, agentID, runtimeID, issueID)
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE id=$1`, taskID) })
	grant := mintException(t, issueID) // AGENTS.md at sha40
	oid := strings.Repeat("b", 40)

	record := func(grantID string, body map[string]any) *testutil.Response {
		req := newDaemonTokenRequest("POST", "/api/daemon/tasks/"+taskID+"/protected-path-exceptions/"+grantID+"/pins", body, testWorkspaceID, daemonID)
		req = withURLParams(req, "taskId", taskID, "grantId", grantID)
		return testutil.Call(t, testHandler.RecordDaemonTaskProtectedPathPins, req)
	}
	entries := map[string]any{"AGENTS.md": map[string]any{"mode": "100644", "oid": oid}}

	// Nothing recorded yet.
	if got := daemonExceptions(t, taskID); len(got) != 1 || len(got[0].Pins) != 0 {
		t.Fatalf("before the record: %+v", got)
	}
	// Refused: another commit, a path the exception does not name.
	record(grant.ID, map[string]any{"head_sha": strings.Repeat("c", 40), "entries": entries}).Want(http.StatusForbidden)
	record(grant.ID, map[string]any{"head_sha": sha40, "entries": map[string]any{"src/a.go": map[string]any{"deleted": true}}}).Want(http.StatusForbidden)
	// A plain (non-daemon) credential cannot write.
	plain := withURLParams(newRequest("POST", "/x", map[string]any{"head_sha": sha40, "entries": entries}), "taskId", taskID, "grantId", grant.ID)
	testutil.Call(t, testHandler.RecordDaemonTaskProtectedPathPins, plain).Want(http.StatusForbidden)
	if n := dbfx.Count(t, `SELECT count(*) FROM run_capability_grant WHERE id = $1 AND pinned_entries IS NOT NULL`, grant.ID); n != 0 {
		t.Fatalf("a refused record stored pins")
	}

	// An audit failure rolls the pins back; the retry records and audits them.
	t.Run("audit failure leaves no pins", func(t *testing.T) {
		failAuditInsertFor(t, issueID)
		assertAuditFailure(t, record(grant.ID, map[string]any{"head_sha": sha40, "entries": entries}).ResponseRecorder)
		if n := dbfx.Count(t, `SELECT count(*) FROM run_capability_grant WHERE id = $1 AND pinned_entries IS NOT NULL`, grant.ID); n != 0 {
			t.Fatalf("an audit failure left pins stored")
		}
	})
	record(grant.ID, map[string]any{"head_sha": sha40, "entries": entries}).Want(http.StatusOK)
	// The first record stands. The same pins again are a no-op success; different
	// pins are a conflict and change nothing.
	record(grant.ID, map[string]any{"head_sha": sha40, "entries": entries}).Want(http.StatusOK)
	record(grant.ID, map[string]any{"head_sha": sha40, "entries": map[string]any{"AGENTS.md": map[string]any{"deleted": true}}}).Want(http.StatusConflict)
	got := daemonExceptions(t, taskID)
	if len(got) != 1 || len(got[0].Pins) != 1 || got[0].Pins["AGENTS.md"].OID != oid || got[0].Pins["AGENTS.md"].Mode != "100644" {
		t.Fatalf("daemon read after the record = %+v", got)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM workspace_audit_event WHERE kind = 'issue.protected_path_exception.pins_recorded' AND target_id = $1`, issueID); n != 1 {
		t.Fatalf("pin audit rows = %d, want 1", n)
	}
	// A revoked exception takes no record.
	other := mintException(t, issueID)
	revokeException(t, issueID, other.ID, nil).Want(http.StatusOK)
	record(other.ID, map[string]any{"head_sha": sha40, "entries": entries}).Want(http.StatusNotFound)
}

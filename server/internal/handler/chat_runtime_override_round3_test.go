package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// RT-12133-02 (migration half): the override column carries no FK and no ON
// DELETE action. The repo-wide lint skips 99zzzz-prefixed files, so this is the
// only guard (row lock order, MUL-9501).
func TestChatRuntimeOverrideMigrationHasNoForeignKey(t *testing.T) {
	files, err := filepath.Glob("../../migrations/99zzzz*_chat_session_runtime_override.up.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("want exactly one override migration, got %v (err %v)", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	// Comments may name the rule; only executable SQL counts.
	var sql []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			sql = append(sql, line)
		}
	}
	if re := regexp.MustCompile(`(?i)\b(REFERENCES|ON\s+DELETE)\b`); re.MatchString(strings.Join(sql, "\n")) {
		t.Fatalf("%s must not hold REFERENCES or ON DELETE", files[0])
	}
}

func effectiveRuntimeRow(t *testing.T, sessionID string) db.ListChatSessionEffectiveRuntimesRow {
	t.Helper()
	rows, err := testHandler.Queries.ListChatSessionEffectiveRuntimes(context.Background(), []pgtype.UUID{parseUUID(sessionID)})
	if err != nil || len(rows) != 1 {
		t.Fatalf("effective runtime rows = %d, err %v (a dangling override must not drop the session)", len(rows), err)
	}
	return rows[0]
}

// RT-12133-02: a dangling override (runtime gone, clear not yet run) falls back
// to the agent's runtime on read and on enqueue, and keeps the session row.
func TestChatRuntimeOverride_DanglingOverrideFallsBackOnReadAndEnqueue(t *testing.T) {
	requireDB(t)
	_, sessionID, homeRuntime, _ := setupDirectChatSession(t, context.Background(), "runtime override dangling")
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, "00000000-0000-4000-8000-0000000000aa", sessionID)

	row := effectiveRuntimeRow(t, sessionID)
	if uuidToString(row.RuntimeID) != homeRuntime || row.Overridden {
		t.Fatalf("read = runtime %s overridden=%v, want home %s not overridden", uuidToString(row.RuntimeID), row.Overridden, homeRuntime)
	}
	r := sendPresetCommand(t, sessionID, "after the runtime vanished").Want(http.StatusCreated)
	var resp struct {
		TaskID string `json:"task_id"`
	}
	r.JSON(&resp)
	if got := taskRuntimeOf(t, resp.TaskID); got != homeRuntime {
		t.Fatalf("task runtime = %s, want home %s", got, homeRuntime)
	}
}

// RT-12133-02: both runtime delete paths clear the override after commit and
// leave the session row alone.
func TestChatRuntimeOverride_DeletePathsClearOverrideAfterCommit(t *testing.T) {
	requireDB(t)
	ctx := context.Background()

	t.Run("DeleteAgentRuntime", func(t *testing.T) {
		_, sessionID, _, _ := setupDirectChatSession(t, ctx, "override delete runtime")
		rt := dbfx.Runtime(t, "doomed-direct")
		dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, rt, sessionID)
		w := httptest.NewRecorder()
		req := withURLParam(newRequest("DELETE", "/api/runtimes/"+rt, nil), "runtimeId", rt)
		h := *testHandler
		h.DaemonRuntimeGone = &recordingRuntimeGoneNotifier{}
		h.DeleteAgentRuntime(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("delete = %d: %s", w.Code, w.Body.String())
		}
		if got := chatOverride(t, sessionID); got != "<NULL>" {
			t.Fatalf("override after runtime delete = %q", got)
		}
		if n := countRows(t, `SELECT count(*) FROM chat_session WHERE id = $1`, sessionID); n != 1 {
			t.Fatalf("session rows = %d, want 1", n)
		}
	})

	t.Run("DeleteAgentRuntimesByProfile", func(t *testing.T) {
		_, sessionID, _, _ := setupDirectChatSession(t, ctx, "override delete profile")
		profileID := insertRuntimeProfileFixture(t, ctx, "Override Profile", "codex", "override-profile-codex")
		rt := insertProfileRuntimeFixture(t, ctx, profileID, "Override Profile Runtime", "codex")
		dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, rt, sessionID)
		w := httptest.NewRecorder()
		req := withURLParams(newRequest("DELETE", "/api/workspaces/"+testWorkspaceID+"/runtime-profiles/"+profileID, nil),
			"id", testWorkspaceID, "profileId", profileID)
		testHandler.DeleteRuntimeProfile(w, req)
		if w.Code != http.StatusNoContent {
			t.Fatalf("profile delete = %d: %s", w.Code, w.Body.String())
		}
		if got := chatOverride(t, sessionID); got != "<NULL>" {
			t.Fatalf("override after profile delete = %q", got)
		}
	})
}

// RT-12133-06: the first claim after a switch carries no PriorSessionID. The
// resume pointer names a session of another host's CLI.
func TestChatRuntimeOverride_NoResumeAfterSwitch(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	agentID, sessionID, homeRuntime, homeDaemon := setupDirectChatSession(t, ctx, "runtime override no resume")

	// Turn 1 ran on the home runtime and recorded its CLI session.
	first := sendDirectChat(t, ctx, agentID, sessionID, "turn one")
	if task := claimTaskForRuntimeGuard(t, homeRuntime, homeDaemon); task == nil {
		t.Fatal("home claim returned no task")
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now(), session_id = 'home-cli-session' WHERE id = $1`, first)
	dbfx.Exec(t, `UPDATE chat_session SET session_id = 'home-cli-session', runtime_id = $1 WHERE id = $2`, homeRuntime, sessionID)

	// Switch to another runtime and send turn 2.
	other := dbfx.Runtime(t, "other-host", testutil.Cols{"provider": "opencode", "daemon_id": "runtime-guard-other-host"})
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": other}).Want(http.StatusOK)
	sendDirectChat(t, ctx, agentID, sessionID, "turn two")

	claimed := claimTaskForRuntimeGuard(t, other, "runtime-guard-other-host")
	if claimed.PriorSessionID != "" {
		t.Fatalf("PriorSessionID = %q after a switch, want empty", claimed.PriorSessionID)
	}
}

// RT-12133-08 parts 1 and 3: the 409 names the way out; cancelling the queued
// turn lets the reset through and the next send goes to the agent's runtime.
func TestChatRuntimeOverride_CancelQueuedTurnThenReset(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	agentID, sessionID, homeRuntime, _ := setupDirectChatSession(t, ctx, "runtime override cancel recovery")
	other := dbfx.Runtime(t, "other-host", testutil.Cols{"provider": "handler_test_runtime"})
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, other, sessionID)
	taskID := sendDirectChat(t, ctx, agentID, sessionID, "queued on the override")

	busy := patchChatRuntime(t, sessionID, map[string]any{"runtime_id": nil}).Want(http.StatusConflict)
	if !strings.Contains(busy.Body.String(), "Cancel the queued turn, then switch.") {
		t.Fatalf("409 body must name the way out: %s", busy.Body.String())
	}

	if _, err := testHandler.TaskService.CancelTask(ctx, parseUUID(taskID)); err != nil {
		t.Fatalf("cancel queued turn: %v", err)
	}
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": nil}).Want(http.StatusOK)
	next := sendDirectChat(t, ctx, agentID, sessionID, "after the reset")
	if got := taskRuntimeOf(t, next); got != homeRuntime {
		t.Fatalf("next send runtime = %s, want home %s", got, homeRuntime)
	}
}

// RT-12133-08 part 2: when the override runtime stops heartbeating,
// ExpireStaleQueuedTasks fails the queued turn and the switch is accepted.
func TestChatRuntimeOverride_SweeperUnblocksSwitch(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	agentID, sessionID, _, _ := setupDirectChatSession(t, ctx, "runtime override sweeper")
	other := dbfx.Runtime(t, "silent-host", testutil.Cols{"provider": "handler_test_runtime"})
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, other, sessionID)
	taskID := sendDirectChat(t, ctx, agentID, sessionID, "queued on a host that went away")

	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": nil}).Want(http.StatusConflict)

	dbfx.Exec(t, `UPDATE agent_runtime SET last_seen_at = now() - interval '4 hours', status = 'offline' WHERE id = $1`, other)
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '4 hours' WHERE id = $1`, taskID)
	failed, err := testHandler.TaskService.ExpireStaleQueuedTasks(ctx, db.ExpireStaleQueuedTasksParams{ReconnectGraceSecs: 3 * 3600, MaxPerTick: 100})
	if err != nil {
		t.Fatalf("ExpireStaleQueuedTasks: %v", err)
	}
	var swept bool
	for _, f := range failed {
		swept = swept || uuidToString(f.ID) == taskID
	}
	if !swept {
		t.Fatalf("queued turn %s was not expired (got %d tasks)", taskID, len(failed))
	}
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": nil}).Want(http.StatusOK)
}

// RT-12133-11: a send on a switched session holds the session enqueue lock and
// then takes FOR KEY SHARE on the override runtime, while a delete of that
// runtime takes it FOR UPDATE. The delete must not take a session lock inside
// its transaction: both finish with no 40P01, the override ends NULL and the
// next send goes to the agent's runtime. Modeled on
// TestDirectChatSendDoesNotDeadlockWithClaimDeliveryGate.
func TestChatRuntimeOverride_SendAndRuntimeDeleteDoNotDeadlock(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	agentID, sessionID, homeRuntime, _ := setupDirectChatSession(t, ctx, "runtime override lock order")
	rt := dbfx.Runtime(t, "doomed-interleave")
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, rt, sessionID)

	sendTx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sendTx.Rollback(context.Background())
	var sendPID int
	if err := sendTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&sendPID); err != nil {
		t.Fatal(err)
	}
	// The send's order: session enqueue lock, then KEY SHARE on the runtime.
	if _, err := db.New(sendTx).LockChatSessionForEnqueue(ctx, parseUUID(sessionID)); err != nil {
		t.Fatal(err)
	}
	if _, err := sendTx.Exec(ctx, `SELECT 1 FROM agent_runtime WHERE id = $1 FOR KEY SHARE`, rt); err != nil {
		t.Fatal(err)
	}

	deleteDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		req := withURLParam(newRequest("DELETE", "/api/runtimes/"+rt, nil), "runtimeId", rt)
		h := *testHandler
		h.DaemonRuntimeGone = &recordingRuntimeGoneNotifier{}
		h.DeleteAgentRuntime(w, req)
		deleteDone <- w.Code
	}()
	if waitForWaiterBlockedBy(t, sendPID, 5*time.Second) == false {
		t.Fatal("runtime delete never queued behind the send's runtime lock")
	}
	// The send now finishes its own work and commits; the delete must follow.
	if err := sendTx.Commit(ctx); err != nil {
		if isDeadlock(err) {
			t.Fatalf("send hit a deadlock: %v", err)
		}
		t.Fatal(err)
	}
	select {
	case code := <-deleteDone:
		if code != http.StatusOK {
			t.Fatalf("runtime delete = %d, want 200 (a 500 here is a 40P01 deadlock victim)", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("runtime delete never finished")
	}
	if got := chatOverride(t, sessionID); got != "<NULL>" {
		t.Fatalf("override after delete = %q", got)
	}
	next := sendDirectChat(t, ctx, agentID, sessionID, "after the delete")
	if got := taskRuntimeOf(t, next); got != homeRuntime {
		t.Fatalf("next send runtime = %s, want home %s", got, homeRuntime)
	}
	_ = service.ErrChatTaskAgentNoRuntime
}

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func patchChatRuntime(t *testing.T, sessionID string, body map[string]any) *testutil.Response {
	t.Helper()
	req := withChatTestWorkspaceCtx(t, newRequest("PATCH", "/api/chat/sessions/"+sessionID+"/runtime", body))
	return testutil.Call(t, testHandler.SetChatSessionRuntime, withURLParam(req, "sessionId", sessionID))
}

func chatOverride(t *testing.T, sessionID string) string {
	t.Helper()
	var id *string
	dbfx.QueryRow(t, `SELECT runtime_override_id::text FROM chat_session WHERE id = $1`, sessionID).Scan(&id)
	return str(id)
}

func TestChatRuntimeOverride_SetResetAndValidate(t *testing.T) {
	requireDB(t)
	_, sessionID, homeRuntime, _ := setupDirectChatSession(t, context.Background(), "runtime override")
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = 'claude' WHERE id = $1`, homeRuntime)
	mbp := dbfx.Runtime(t, "mbp-claude", testutil.Cols{"provider": "claude", "device_info": "MacBook-Pro.local"})
	codex := dbfx.Runtime(t, "x99-codex", testutil.Cols{"provider": "codex"})

	r := patchChatRuntime(t, sessionID, map[string]any{"runtime_id": mbp}).Want(http.StatusOK)
	var resp struct {
		RuntimeOverrideID *string `json:"runtime_override_id"`
		EffectiveRuntime  struct {
			ID, Name, Host, Status, Provider string
			Overridden                       bool
		} `json:"effective_runtime"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if got := chatOverride(t, sessionID); got != mbp {
		t.Fatalf("runtime_override_id = %q, want %q", got, mbp)
	}
	if resp.RuntimeOverrideID == nil || *resp.RuntimeOverrideID != mbp || resp.EffectiveRuntime.ID != mbp ||
		resp.EffectiveRuntime.Name != "mbp-claude" || resp.EffectiveRuntime.Host != "MacBook-Pro.local" ||
		resp.EffectiveRuntime.Provider != "claude" || !resp.EffectiveRuntime.Overridden {
		t.Fatalf("response = %s", r.Body.String())
	}
	if note := lastNotice(t, sessionID); !strings.Contains(note, "Switched runtime to mbp-claude") {
		t.Fatalf("divider = %q", note)
	}

	// Cross-provider, unknown and malformed targets are refused and change nothing.
	mismatch := patchChatRuntime(t, sessionID, map[string]any{"runtime_id": codex}).Want(http.StatusBadRequest)
	if !strings.Contains(mismatch.Body.String(), "runtime_provider_mismatch") || !strings.Contains(mismatch.Body.String(), "mbp-claude") {
		t.Fatalf("mismatch body should list compatible runtimes: %s", mismatch.Body.String())
	}
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": "00000000-0000-4000-8000-000000000001"}).Want(http.StatusNotFound)
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": "nope"}).Want(http.StatusBadRequest)
	if got := chatOverride(t, sessionID); got != mbp {
		t.Fatalf("a refused switch changed the override to %q", got)
	}

	// null and the agent's own runtime both reset.
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": nil}).Want(http.StatusOK)
	if got := chatOverride(t, sessionID); got != "<NULL>" {
		t.Fatalf("after reset override = %q", got)
	}
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": homeRuntime}).Want(http.StatusOK)
	if got := chatOverride(t, sessionID); got != "<NULL>" {
		t.Fatalf("switching to the agent's own runtime stored %q", got)
	}
}

func TestChatRuntimeOverride_DeletingRuntimeClearsOverride(t *testing.T) {
	requireDB(t)
	_, sessionID, _, _ := setupDirectChatSession(t, context.Background(), "runtime override delete")
	rt := dbfx.Runtime(t, "doomed")
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, rt, sessionID)
	dbfx.Exec(t, `DELETE FROM agent_runtime WHERE id = $1`, rt)
	if got := chatOverride(t, sessionID); got != "<NULL>" {
		t.Fatalf("override survived the runtime delete: %q", got)
	}
}

func taskRuntimeOf(t *testing.T, taskID string) string {
	t.Helper()
	var id string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent_task_queue WHERE id = $1`, taskID).Scan(&id)
	return id
}

func TestChatRuntimeOverride_SendTargetsOverrideAndClaimsThere(t *testing.T) {
	requireDB(t)
	_, sessionID, homeRuntime, _ := setupDirectChatSession(t, context.Background(), "runtime override send")
	other := dbfx.Runtime(t, "other-host", testutil.Cols{"provider": "handler_test_runtime"})
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, other, sessionID)

	r := sendPresetCommand(t, sessionID, "hello from the other host").Want(http.StatusCreated)
	var resp struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil || resp.TaskID == "" {
		t.Fatalf("send response %s: %v", r.Body.String(), err)
	}
	if got := taskRuntimeOf(t, resp.TaskID); got != other {
		t.Fatalf("task runtime = %s, want the override %s (home %s)", got, other, homeRuntime)
	}

	// The override runtime's daemon can claim it; the agent's home runtime cannot.
	if task, err := testHandler.TaskService.ClaimTaskForRuntime(context.Background(), parseUUID(homeRuntime)); err != nil || (task != nil && uuidToString(task.ID) == resp.TaskID) {
		t.Fatalf("home runtime claimed the overridden task: %v %v", task, err)
	}
	task, err := testHandler.TaskService.ClaimTaskForRuntime(context.Background(), parseUUID(other))
	if err != nil || task == nil || uuidToString(task.ID) != resp.TaskID {
		t.Fatalf("override runtime did not claim the task: %v %v", task, err)
	}
	finishTask(t, resp.TaskID)

	// Reset: the next send goes home again.
	patchChatRuntime(t, sessionID, map[string]any{"runtime_id": nil}).Want(http.StatusOK)
	r = sendPresetCommand(t, sessionID, "back home").Want(http.StatusCreated)
	if err := json.Unmarshal(r.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if got := taskRuntimeOf(t, resp.TaskID); got != homeRuntime {
		t.Fatalf("after reset task runtime = %s, want %s", got, homeRuntime)
	}
}

func TestChatRuntimeOverride_OfflineRuntimeRefusesSend(t *testing.T) {
	requireDB(t)
	_, sessionID, _, _ := setupDirectChatSession(t, context.Background(), "runtime override offline")
	other := dbfx.Runtime(t, "sleepy-mbp", testutil.Cols{"status": "offline"})
	dbfx.Exec(t, `UPDATE chat_session SET runtime_override_id = $1 WHERE id = $2`, other, sessionID)

	r := sendPresetCommand(t, sessionID, "anyone there?").Want(http.StatusConflict)
	if !strings.Contains(r.Body.String(), "sleepy-mbp is offline") || !strings.Contains(r.Body.String(), "/runtime reset") {
		t.Fatalf("offline message = %s", r.Body.String())
	}
	if n := countRows(t, `SELECT count(*) FROM agent_task_queue WHERE chat_session_id = $1`, sessionID); n != 0 {
		t.Fatalf("an offline override still queued %d tasks", n)
	}
}

// /runtime <query|reset|bare> switches or lists without enqueuing a run.
func TestChatRuntimeCommand_SwitchListAndReset(t *testing.T) {
	requireDB(t)
	_, sessionID, homeRuntime, _ := setupDirectChatSession(t, context.Background(), "runtime command")
	dbfx.Exec(t, `UPDATE agent_runtime SET provider = 'claude' WHERE id = $1`, homeRuntime)
	mbp := dbfx.Runtime(t, "zz-mbp-claude", testutil.Cols{"provider": "claude"})
	dbfx.Runtime(t, "zz-x99-claude-a", testutil.Cols{"provider": "claude"})
	dbfx.Runtime(t, "zz-x99-claude-b", testutil.Cols{"provider": "claude"})
	dbfx.Runtime(t, "zz-codex", testutil.Cols{"provider": "codex"})
	off := dbfx.Runtime(t, "zz-off-claude", testutil.Cols{"provider": "claude", "status": "offline"})
	_ = off
	tasksBefore := countRows(t, `SELECT count(*) FROM agent_task_queue WHERE chat_session_id = $1`, sessionID)
	send := func(c string) { sendPresetCommand(t, sessionID, c).Want(http.StatusCreated) }

	send("/runtime")
	if n := lastNotice(t, sessionID); !strings.Contains(n, "zz-mbp-claude") || strings.Contains(n, "zz-codex") {
		t.Fatalf("bare list = %q", n)
	}
	send("/runtime ZZ-MBP")
	if got := chatOverride(t, sessionID); got != mbp {
		t.Fatalf("/runtime ZZ-MBP override = %q, want %q", got, mbp)
	}
	if n := lastNotice(t, sessionID); !strings.Contains(n, "Switched runtime to zz-mbp-claude") {
		t.Fatalf("notice = %q", n)
	}
	send("/runtime zz-x99")
	if n := lastNotice(t, sessionID); !strings.Contains(n, "several") || chatOverride(t, sessionID) != mbp {
		t.Fatalf("ambiguous: %q override=%s", n, chatOverride(t, sessionID))
	}
	send("/runtime nothing-like-this")
	if n := lastNotice(t, sessionID); !strings.Contains(n, "No runtime matches") || !strings.Contains(n, "zz-mbp-claude") {
		t.Fatalf("no match = %q", n)
	}
	send("/runtime zz-off")
	if n := lastNotice(t, sessionID); !strings.Contains(n, "offline") || chatOverride(t, sessionID) != mbp {
		t.Fatalf("offline = %q", n)
	}
	send("/runtime reset")
	if got := chatOverride(t, sessionID); got != "<NULL>" {
		t.Fatalf("after reset override = %q", got)
	}
	send("/runtime zz-mbp")
	send("/runtime default")
	if got := chatOverride(t, sessionID); got != "<NULL>" {
		t.Fatalf("after default override = %q", got)
	}
	if n := countRows(t, `SELECT count(*) FROM agent_task_queue WHERE chat_session_id = $1`, sessionID); n != tasksBefore {
		t.Fatalf("/runtime enqueued %d tasks", n-tasksBefore)
	}
}

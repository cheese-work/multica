package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-11885 reader tests: verify CreateRetryTask (agent.sql:756-799) and
// AdvanceCancelledChatSessionPointer (chat.sql:837) behavior when early
// work_dir is persisted synchronously before a session_id exists.

func TestCreateRetryTask_WorkDirOnlyCodexFailureAndSessionGuards(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	t.Run("codex failure without rollout inherits work_dir and invents no session", func(t *testing.T) {
		agentID, runtimeID, daemonID := createRuntimeGuardAgent(t, ctx)
		issueID := dbfx.Issue(t, "codex no-rollout retry", testutil.Cols{"status": "in_progress", "number": 118851})

		parentID := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":     runtimeID,
			"issue_id":       issueID,
			"status":         "failed",
			"started_at":     testutil.Raw("now()"),
			"completed_at":   testutil.Raw("now()"),
			"work_dir":       "/tmp/codex-no-rollout-wd",
			"failure_reason": "agent_error.provider_network",
			"error":          "codex app-server disconnected",
		})

		retry, err := testHandler.Queries.CreateRetryTask(ctx, db.CreateRetryTaskParams{
			ID: utilMustUUID(t, parentID),
		})
		if err != nil {
			t.Fatalf("CreateRetryTask: %v", err)
		}
		if !retry.WorkDir.Valid || retry.WorkDir.String != "/tmp/codex-no-rollout-wd" {
			t.Fatalf("retry.WorkDir = %+v, want /tmp/codex-no-rollout-wd", retry.WorkDir)
		}
		if retry.SessionID.Valid {
			t.Fatalf("retry.SessionID = %+v, want NULL when parent had no rollout/session", retry.SessionID)
		}
		if retry.ForceFreshSession {
			t.Fatal("retry.ForceFreshSession = true, want false for provider_network failure")
		}

		claimed := claimTaskForRuntimeGuardWithCapabilities(t, runtimeID, daemonID, protocol.DaemonCapabilityCheckoutKeepsWorkV1)
		if claimed.PriorSessionID != "" {
			t.Fatalf("claimed.PriorSessionID = %q, want empty", claimed.PriorSessionID)
		}
	})

	t.Run("unsafe failure clears session context while inheriting work_dir", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			failureReason string
			errText       string
		}{
			{
				name:          "codex_semantic_inactivity",
				failureReason: "codex_semantic_inactivity",
				errText:       "codex semantic inactivity timeout",
			},
			{
				name:          "unified_exec_process",
				failureReason: "agent_error",
				errText:       "failed to create unified exec process: EPERM",
			},
			{
				name:          "rollout_thread_not_found",
				failureReason: "agent_error",
				errText:       "failed to record rollout items: thread thr-bad not found",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agentID, runtimeID, daemonID := createRuntimeGuardAgent(t, ctx)
				issueID := dbfx.Issue(t, "unsafe retry "+tc.name, testutil.Cols{"status": "in_progress", "number": 118852})

				parentID := dbfx.Task(t, agentID, testutil.Cols{
					"runtime_id":     runtimeID,
					"issue_id":       issueID,
					"status":         "failed",
					"started_at":     testutil.Raw("now()"),
					"completed_at":   testutil.Raw("now()"),
					"work_dir":       "/tmp/unsafe-" + tc.name,
					"session_id":     "sess-unsafe",
					"failure_reason": tc.failureReason,
					"error":          tc.errText,
				})

				retry, err := testHandler.Queries.CreateRetryTask(ctx, db.CreateRetryTaskParams{
					ID: utilMustUUID(t, parentID),
				})
				if err != nil {
					t.Fatalf("CreateRetryTask: %v", err)
				}
				if !retry.WorkDir.Valid || retry.WorkDir.String != "/tmp/unsafe-"+tc.name {
					t.Fatalf("retry.WorkDir = %+v, want /tmp/unsafe-%s", retry.WorkDir, tc.name)
				}
				if retry.SessionID.Valid {
					t.Fatalf("retry.SessionID = %+v, want NULL for unsafe failure", retry.SessionID)
				}
				if !retry.ForceFreshSession {
					t.Fatal("retry.ForceFreshSession = false, want true for unsafe failure")
				}

				claimed := claimTaskForRuntimeGuardWithCapabilities(t, runtimeID, daemonID, protocol.DaemonCapabilityCheckoutKeepsWorkV1)
				if claimed.PriorSessionID != "" {
					t.Fatalf("claimed.PriorSessionID = %q, want empty", claimed.PriorSessionID)
				}
				if claimed.PriorWorkDir != "/tmp/unsafe-"+tc.name {
					t.Fatalf("claimed.PriorWorkDir = %q, want /tmp/unsafe-%s", claimed.PriorWorkDir, tc.name)
				}
			})
		}
	})

	t.Run("runtime moved clears session context while inheriting work_dir", func(t *testing.T) {
		agentID, oldRuntimeID, _ := createRuntimeGuardAgent(t, ctx)
		newDaemonID := "runtime-moved-daemon"
		newRuntimeID := dbfx.Runtime(t, "runtime-moved-target", testutil.Cols{
			"daemon_id": newDaemonID, "runtime_mode": "local", "provider": "opencode", "owner_id": testUserID,
		})
		issueID := dbfx.Issue(t, "runtime-moved retry", testutil.Cols{"status": "in_progress", "number": 118853})

		parentID := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":     oldRuntimeID,
			"issue_id":       issueID,
			"status":         "failed",
			"started_at":     testutil.Raw("now()"),
			"completed_at":   testutil.Raw("now()"),
			"work_dir":       "/tmp/moved-runtime-wd",
			"session_id":     "sess-old-runtime",
			"failure_reason": "runtime_recovery",
		})
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, newRuntimeID, agentID)

		retry, err := testHandler.Queries.CreateRetryTask(ctx, db.CreateRetryTaskParams{
			ID: utilMustUUID(t, parentID),
		})
		if err != nil {
			t.Fatalf("CreateRetryTask: %v", err)
		}
		if !retry.WorkDir.Valid || retry.WorkDir.String != "/tmp/moved-runtime-wd" {
			t.Fatalf("retry.WorkDir = %+v, want /tmp/moved-runtime-wd", retry.WorkDir)
		}
		if retry.SessionID.Valid {
			t.Fatalf("retry.SessionID = %+v, want NULL when agent moved runtimes", retry.SessionID)
		}
		if retry.RuntimeID != utilMustUUID(t, newRuntimeID) {
			t.Fatalf("retry.RuntimeID = %v, want %s", retry.RuntimeID, newRuntimeID)
		}

		claimed := claimTaskForRuntimeGuardWithCapabilities(t, newRuntimeID, newDaemonID, protocol.DaemonCapabilityCheckoutKeepsWorkV1)
		if claimed.PriorSessionID != "" {
			t.Fatalf("claimed.PriorSessionID = %q, want empty on moved runtime", claimed.PriorSessionID)
		}
	})

	t.Run("resume-safe failure on same runtime preserves valid session and work_dir", func(t *testing.T) {
		agentID, runtimeID, daemonID := createRuntimeGuardAgent(t, ctx)
		issueID := dbfx.Issue(t, "safe retry", testutil.Cols{"status": "in_progress", "number": 118854})

		parentID := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":     runtimeID,
			"issue_id":       issueID,
			"status":         "failed",
			"started_at":     testutil.Raw("now()"),
			"completed_at":   testutil.Raw("now()"),
			"work_dir":       "/tmp/safe-retry-wd",
			"session_id":     "sess-valid-safe",
			"failure_reason": "agent_error.provider_network",
		})

		retry, err := testHandler.Queries.CreateRetryTask(ctx, db.CreateRetryTaskParams{
			ID: utilMustUUID(t, parentID),
		})
		if err != nil {
			t.Fatalf("CreateRetryTask: %v", err)
		}
		if !retry.WorkDir.Valid || retry.WorkDir.String != "/tmp/safe-retry-wd" {
			t.Fatalf("retry.WorkDir = %+v, want /tmp/safe-retry-wd", retry.WorkDir)
		}
		if !retry.SessionID.Valid || retry.SessionID.String != "sess-valid-safe" {
			t.Fatalf("retry.SessionID = %+v, want sess-valid-safe", retry.SessionID)
		}

		claimed := claimTaskForRuntimeGuardWithCapabilities(t, runtimeID, daemonID, protocol.DaemonCapabilityCheckoutKeepsWorkV1)
		if claimed.PriorSessionID != "sess-valid-safe" || claimed.PriorWorkDir != "/tmp/safe-retry-wd" {
			t.Fatalf("claimed = (%q, %q), want (sess-valid-safe, /tmp/safe-retry-wd)", claimed.PriorSessionID, claimed.PriorWorkDir)
		}
	})
}

func TestPinTaskSession_CancelledChatWorkDirOnlyAndGuards(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	readChatPointer := func(t *testing.T, chatID string) (sessionID, workDir, runtimeID string) {
		t.Helper()
		var s, w, r *string
		dbfx.QueryRow(t, `SELECT session_id, work_dir, runtime_id FROM chat_session WHERE id = $1`, chatID).Scan(&s, &w, &r)
		if s != nil {
			sessionID = *s
		}
		if w != nil {
			workDir = *w
		}
		if r != nil {
			runtimeID = *r
		}
		return
	}

	pinViaAPI := func(t *testing.T, taskID, sessionID, workDir string) {
		t.Helper()
		body := map[string]any{}
		if sessionID != "" {
			body["session_id"] = sessionID
		}
		if workDir != "" {
			body["work_dir"] = workDir
		}
		w := httptest.NewRecorder()
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/session", body)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("taskId", taskID)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		testHandler.PinTaskSession(w, req)
		if w.Code != http.StatusNoContent {
			t.Fatalf("PinTaskSession: expected 204, got %d: %s", w.Code, w.Body.String())
		}
	}

	t.Run("work_dir-only pin neither publishes empty chat pointer nor clears existing valid pointer", func(t *testing.T) {
		agentID, runtimeID, _ := createRuntimeGuardAgent(t, ctx)

		// Case A: brand-new chat with no pointer yet.
		emptyChatID := dbfx.ChatSession(t, agentID, testutil.Cols{"title": "wd-only empty chat"})
		t1 := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": emptyChatID,
			"status":          "running",
			"started_at":      testutil.Raw("now()"),
		})
		pinViaAPI(t, t1, "", "/tmp/early-wd-1")
		if _, err := testHandler.TaskService.CancelTaskWithResult(ctx, utilMustUUID(t, t1),
			service.CancelTaskOptions{ClientSupportsDraftRestore: true}); err != nil {
			t.Fatalf("cancel t1: %v", err)
		}
		// Even a late work_dir-only pin on the cancelled row must not publish.
		pinViaAPI(t, t1, "", "/tmp/early-wd-1b")
		s, w, r := readChatPointer(t, emptyChatID)
		if s != "" || w != "" || r != "" {
			t.Fatalf("empty chat pointer mutated by work_dir-only pin: s=%q w=%q r=%q", s, w, r)
		}

		// Case B: chat with an existing valid session pointer must keep both session_id and work_dir.
		existingChatID := dbfx.ChatSession(t, agentID, testutil.Cols{
			"title":      "wd-only existing chat",
			"session_id": "turn1-valid-sess",
			"work_dir":   "/tmp/turn1-valid-wd",
			"runtime_id": runtimeID,
		})
		t2 := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": existingChatID,
			"status":          "running",
			"started_at":      testutil.Raw("now()"),
		})
		pinViaAPI(t, t2, "", "/tmp/turn2-early-wd")
		if _, err := testHandler.TaskService.CancelTaskWithResult(ctx, utilMustUUID(t, t2),
			service.CancelTaskOptions{ClientSupportsDraftRestore: true}); err != nil {
			t.Fatalf("cancel t2: %v", err)
		}
		s, w, r = readChatPointer(t, existingChatID)
		if s != "turn1-valid-sess" || w != "/tmp/turn1-valid-wd" || r != runtimeID {
			t.Fatalf("existing chat pointer altered by work_dir-only pin: s=%q w=%q r=%q", s, w, r)
		}

		// When a later valid session pin lands on t2 (even with empty work_dir in that call),
		// AdvanceCancelledChatSessionPointer carries t2's previously pinned work_dir.
		pinViaAPI(t, t2, "turn2-valid-sess", "")
		s, w, r = readChatPointer(t, existingChatID)
		if s != "turn2-valid-sess" || w != "/tmp/turn2-early-wd" || r != runtimeID {
			t.Fatalf("later valid session did not carry early work_dir: s=%q w=%q r=%q", s, w, r)
		}
	})

	t.Run("later valid session carries work_dir only under epoch, newer-owner, and non-compaction guards", func(t *testing.T) {
		agentID, runtimeID, _ := createRuntimeGuardAgent(t, ctx)

		// 1. Epoch mismatch guard: older compaction epoch cannot publish session or work_dir.
		epochChatID := dbfx.ChatSession(t, agentID, testutil.Cols{
			"title":            "epoch guard",
			"session_id":       "epoch1-sess",
			"work_dir":         "/tmp/epoch1-wd",
			"runtime_id":       runtimeID,
			"compaction_epoch": 1,
		})
		staleEpochTask := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":            runtimeID,
			"chat_session_id":       epochChatID,
			"status":                "cancelled",
			"started_at":            testutil.Raw("now()"),
			"completed_at":          testutil.Raw("now()"),
			"chat_compaction_epoch": 0,
			"work_dir":              "/tmp/stale-epoch-wd",
		})
		pinViaAPI(t, staleEpochTask, "stale-epoch-sess", "")
		s, w, _ := readChatPointer(t, epochChatID)
		if s != "epoch1-sess" || w != "/tmp/epoch1-wd" {
			t.Fatalf("stale epoch overwrote chat pointer: s=%q w=%q", s, w)
		}

		// 2. Newer-owner guard: an older cancelled task with work_dir cannot displace a newer turn's session/work_dir.
		newerChatID := dbfx.ChatSession(t, agentID, testutil.Cols{
			"title":      "newer owner guard",
			"session_id": "newer-sess",
			"work_dir":   "/tmp/newer-wd",
			"runtime_id": runtimeID,
		})
		olderCancelled := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": newerChatID,
			"status":          "cancelled",
			"created_at":      testutil.Raw("now() - interval '10 minutes'"),
			"started_at":      testutil.Raw("now() - interval '10 minutes'"),
			"completed_at":    testutil.Raw("now() - interval '9 minutes'"),
			"work_dir":        "/tmp/older-cancelled-wd",
		})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": newerChatID,
			"status":          "completed",
			"created_at":      testutil.Raw("now() - interval '1 minute'"),
			"started_at":      testutil.Raw("now() - interval '1 minute'"),
			"completed_at":    testutil.Raw("now()"),
			"session_id":      "newer-sess",
			"work_dir":        "/tmp/newer-wd",
		})
		pinViaAPI(t, olderCancelled, "older-cancelled-sess", "")
		s, w, _ = readChatPointer(t, newerChatID)
		if s != "newer-sess" || w != "/tmp/newer-wd" {
			t.Fatalf("older cancelled task displaced newer owner: s=%q w=%q", s, w)
		}

		// 3. Non-compaction guard: a cancelled compaction task with work_dir + session cannot touch the DM pointer.
		compChatID := dbfx.ChatSession(t, agentID, testutil.Cols{
			"title":      "non-compaction guard",
			"session_id": "dm-valid-sess",
			"work_dir":   "/tmp/dm-valid-wd",
			"runtime_id": runtimeID,
		})
		compTask := dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": compChatID,
			"status":          "cancelled",
			"started_at":      testutil.Raw("now()"),
			"completed_at":    testutil.Raw("now()"),
			"purpose":         "compaction",
			"work_dir":        "/tmp/comp-wd",
		})
		pinViaAPI(t, compTask, "comp-sess", "")
		s, w, _ = readChatPointer(t, compChatID)
		if s != "dm-valid-sess" || w != "/tmp/dm-valid-wd" {
			t.Fatalf("compaction task mutated DM pointer: s=%q w=%q", s, w)
		}
	})
}

func utilMustUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	return parseUUID(s)
}

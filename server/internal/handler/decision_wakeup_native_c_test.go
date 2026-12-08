package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-11663 Slice 1: characterize native path C on unchanged main through the
// real human answer handler -> leased DecisionWorker -> capable daemon claim
// (joined-wakeups-v1) -> daemon.BuildPrompt -> StartTask -> native scheduler
// settlement, paired with a disable-before-claim zero control.
func TestNativeDecisionBoundWakeupPathC_CHE11663(t *testing.T) {
	type cSetup struct {
		fixture   askedRecordFixture
		runtimeID string
		wakeupID  string
		answerRes CommentResponse
		carrierID string
	}

	setupAnswered := func(t *testing.T, instruction string) cSetup {
		t.Helper()
		resetDecisionLease(t)
		fixture := newCardFixture(t)
		runtimeID := dbfx.Runtime(t, "c-path-"+uuid.NewString()[:8])
		dbfx.Exec(t, `UPDATE agent SET runtime_id = $1 WHERE id = $2`, runtimeID, fixture.agentID)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id IN ($1, $2)`, fixture.taskID, fixture.chatTaskID)

		createReq := withURLParam(newRequest(http.MethodPost, "/api/issues/"+fixture.issueID+"/wakeups", map[string]any{
			"agent_id":            fixture.agentID,
			"kind":                "event",
			"mode":                "once",
			"event_types":         []string{"comment.created"},
			"filter_actor_type":   "member",
			"filter_actor_id":     fixture.humanID,
			"decision_request_id": uuidToString(fixture.decision.ID),
			"instruction":         instruction,
		}), "id", fixture.issueID)
		createReq.Header.Set("X-User-ID", fixture.humanID)
		createReq.Header.Set("X-Actor-Source", "interactive_jwt")
		var created db.IssueWakeup
		testutil.Call(t, testHandler.CreateIssueWakeup, createReq).Want(http.StatusCreated).JSON(&created)
		wakeupID := uuidToString(created.ID)
		t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM issue_wakeup WHERE id = $1`, wakeupID) })

		ansReq := withURLParam(newRequest(http.MethodPost, "/api/decision-requests/"+uuidToString(fixture.decision.ID)+"/answer", map[string]any{
			"option": "Option B",
		}), "id", uuidToString(fixture.decision.ID))
		ansReq.Header.Set("X-User-ID", fixture.humanID)
		ansReq.Header.Set("X-Actor-Source", "interactive_jwt")
		var answerRes CommentResponse
		testutil.Call(t, testHandler.AnswerDecisionRequest, ansReq).Want(http.StatusCreated).JSON(&answerRes)

		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1`, wakeupID); receipts != 0 {
			t.Fatalf("t=0 quote comment captured %d receipts before DecisionWorker delivery, want 0", receipts)
		}

		_, runner := newDecisionRunnerFixture(t)
		decisionPass(t, runner)

		var woken bool
		var outcome string
		dbfx.QueryRow(t, `SELECT woken_at IS NOT NULL, COALESCE(wake_outcome, '') FROM decision_answer WHERE decision_request_id = $1`, fixture.decision.ID).Scan(&woken, &outcome)
		if !woken || outcome != "run_enqueued" {
			t.Fatalf("after DecisionWorker pass: woken=%v outcome=%q, want true run_enqueued", woken, outcome)
		}

		var carrierID, originator string
		dbfx.QueryRow(t, `SELECT id::text, COALESCE(originator_user_id::text, '') FROM agent_task_queue
			WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, fixture.issueID, fixture.agentID).Scan(&carrierID, &originator)
		if carrierID == "" || originator != fixture.humanID {
			t.Fatalf("carrier=%q originator=%q, want non-empty and human %q", carrierID, originator, fixture.humanID)
		}
		if receipts := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id = $1 AND processed_at IS NULL`, wakeupID); receipts != 1 {
			t.Fatalf("unprocessed captured receipts = %d, want 1", receipts)
		}

		return cSetup{
			fixture:   fixture,
			runtimeID: runtimeID,
			wakeupID:  wakeupID,
			answerRes: answerRes,
			carrierID: carrierID,
		}
	}

	claimWithJoined := func(t *testing.T, runtimeID string) AgentTaskResponse {
		t.Helper()
		req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
		req.Header.Set("X-Client-Capabilities", protocol.DaemonCapabilityJoinedWakeupsV1)
		var resp struct {
			Task *AgentTaskResponse `json:"task"`
		}
		testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK).JSON(&resp)
		if resp.Task == nil {
			t.Fatal("daemon claim returned nil task")
		}
		return *resp.Task
	}

	startClaimed := func(t *testing.T, runtimeID string, claimed AgentTaskResponse) {
		t.Helper()
		if claimed.DispatchedAt == nil {
			t.Fatal("claimed task missing dispatched_at")
		}
		req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+claimed.ID+"/start", map[string]any{
			"runtime_id":    runtimeID,
			"dispatched_at": *claimed.DispatchedAt,
		}), "taskId", claimed.ID)
		testutil.Call(t, testHandler.StartTask, req).Want(http.StatusOK)
	}

	toDaemonTask := func(t *testing.T, claimed AgentTaskResponse) daemon.Task {
		t.Helper()
		raw, err := json.Marshal(claimed)
		if err != nil {
			t.Fatal(err)
		}
		var task daemon.Task
		if err := json.Unmarshal(raw, &task); err != nil {
			t.Fatal(err)
		}
		return task
	}

	t.Run("positive native join and settlement", func(t *testing.T) {
		const instruction = "Consume Cheese decision answer and execute next step."
		s := setupAnswered(t, instruction)

		// Pre-claim scheduler tick defers behind the carrier without firing or queuing a duplicate run.
		runWakeupTick(t)
		var preFire int32
		dbfx.QueryRow(t, `SELECT fire_count FROM issue_wakeup WHERE id = $1`, s.wakeupID).Scan(&preFire)
		if preFire != 0 {
			t.Fatalf("pre-claim fire_count = %d, want 0", preFire)
		}
		if runs := wakeupRunsOf(t, s.wakeupID); runs != 0 {
			t.Fatalf("pre-claim wakeup runs = %d, want 0", runs)
		}

		claimed := claimWithJoined(t, s.runtimeID)
		if claimed.ID != s.carrierID {
			t.Fatalf("claimed task = %s, want carrier %s", claimed.ID, s.carrierID)
		}
		if !strings.Contains(claimed.WakeupJoined, "Wakeup "+s.wakeupID) || !strings.Contains(claimed.WakeupJoined, instruction) {
			t.Fatalf("claimed WakeupJoined = %q, want wakeup %s and instruction", claimed.WakeupJoined, s.wakeupID)
		}

		rendered := daemon.BuildPrompt(toDaemonTask(t, claimed), "claude")
		for _, want := range []string{"[WAKEUP — joined this run]", instruction, "> Chose: Option B"} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("rendered prompt missing %q:\n%s", want, rendered)
			}
		}

		startClaimed(t, s.runtimeID, claimed)
		var status string
		var started bool
		dbfx.QueryRow(t, `SELECT status, started_at IS NOT NULL FROM agent_task_queue WHERE id = $1`, s.carrierID).Scan(&status, &started)
		if status != "running" || !started {
			t.Fatalf("after StartTask: status=%q started=%v, want running and true", status, started)
		}

		runWakeupTick(t)
		var fireCount int32
		var enabled bool
		var lastTask pgtype.UUID
		var lastErr pgtype.Text
		dbfx.QueryRow(t, `SELECT fire_count, enabled, last_task_id, last_error FROM issue_wakeup WHERE id = $1`, s.wakeupID).Scan(&fireCount, &enabled, &lastTask, &lastErr)
		if fireCount != 1 || enabled || uuidToString(lastTask) != s.carrierID || lastErr.Valid {
			t.Fatalf("settled wakeup: fire_count=%d enabled=%v last_task_id=%q last_error=%q, want 1 false %s nil",
				fireCount, enabled, uuidToString(lastTask), lastErr.String, s.carrierID)
		}
		if runs := wakeupRunsOf(t, s.wakeupID); runs != 0 {
			t.Fatalf("post-settle extra wakeup runs = %d, want 0", runs)
		}
	})

	t.Run("disable before claim zero control", func(t *testing.T) {
		const instruction = "Should not fire once disabled before claim."
		s := setupAnswered(t, instruction)

		disableReq := withURLParams(newRequest(http.MethodPost, "/api/issues/"+s.fixture.issueID+"/wakeups/"+s.wakeupID+"/disable", nil), "id", s.fixture.issueID, "wakeupID", s.wakeupID)
		disableReq.Header.Set("X-User-ID", s.fixture.humanID)
		disableReq.Header.Set("X-Actor-Source", "interactive_jwt")
		testutil.Call(t, testHandler.DisableIssueWakeup, disableReq).Want(http.StatusOK)

		claimed := claimWithJoined(t, s.runtimeID)
		if claimed.ID != s.carrierID {
			t.Fatalf("claimed task = %s, want carrier %s", claimed.ID, s.carrierID)
		}
		if claimed.WakeupJoined != "" {
			t.Fatalf("disabled wakeup joined claim: %q", claimed.WakeupJoined)
		}
		rendered := daemon.BuildPrompt(toDaemonTask(t, claimed), "claude")
		if strings.Contains(rendered, "[WAKEUP — joined this run]") || strings.Contains(rendered, instruction) {
			t.Fatalf("disabled wakeup leaked into rendered prompt:\n%s", rendered)
		}

		startClaimed(t, s.runtimeID, claimed)
		runWakeupTick(t)

		var fireCount int32
		var enabled bool
		var lastTask pgtype.UUID
		dbfx.QueryRow(t, `SELECT fire_count, enabled, last_task_id FROM issue_wakeup WHERE id = $1`, s.wakeupID).Scan(&fireCount, &enabled, &lastTask)
		if fireCount != 0 || enabled || lastTask.Valid {
			t.Fatalf("disabled wakeup settled: fire_count=%d enabled=%v last_task_id=%q, want 0 false NULL",
				fireCount, enabled, uuidToString(lastTask))
		}
	})
}

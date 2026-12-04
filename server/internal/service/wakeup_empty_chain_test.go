package service

import (
	"context"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

func emptyChainTimer(t *testing.T, e skipEnv, source string) pgtype.UUID {
	t.Helper()
	w, err := e.s.Create(context.Background(), e.issue, parseTestUUID(t, e.f.UserID), parseTestUUID(t, source), WakeupInput{
		AgentID: e.agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60,
		Instruction: "Check for material progress",
	})
	if err != nil {
		t.Fatal(err)
	}
	return w.ID
}

func setEmptyChainGuard(t *testing.T, e skipEnv, mode string, threshold int) {
	t.Helper()
	e.f.Exec(t, `UPDATE workspace SET settings=jsonb_set(COALESCE(settings, '{}'::jsonb), '{wakeup_chain_guard}', $2::jsonb, true) WHERE id=$1`,
		e.f.WorkspaceID, `{"mode":"`+mode+`","threshold":`+strconv.Itoa(threshold)+`}`)
}

func emptyChainSource(t *testing.T, e skipEnv) string {
	t.Helper()
	return e.f.Task(t, e.agent, testutil.Cols{
		"issue_id":   e.issue,
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + e.agent + "')"),
	})
}

func emptyChainTaskCount(t *testing.T, e skipEnv) int {
	t.Helper()
	return e.f.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND trigger_evidence_kind='issue_wakeup'`, e.issue)
}

func TestSelfArmedTimeWakeupChainBlocksAfterDefaultThreshold(t *testing.T) {
	e := newSkipEnv(t, false)
	source := emptyChainSource(t, e)
	var lastID pgtype.UUID
	for i := 0; i < 3; i++ {
		lastID = emptyChainTimer(t, e, source)
		wakeTick(t, e.f, e.s, lastID)
		e.finishRuns(t, "completed")
		e.f.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE context->>'wakeup_id'=$1 ORDER BY created_at DESC LIMIT 1`, util.UUIDToString(lastID)).Scan(&source)
	}

	blockedID := emptyChainTimer(t, e, source)
	w := wakeTick(t, e.f, e.s, blockedID)
	if emptyChainTaskCount(t, e) != 3 {
		t.Fatalf("issue_wakeup runs = %d, want 3 before blocking the next fire", emptyChainTaskCount(t, e))
	}
	if w.Enabled || w.PausedReason.String != wakeupPausedEmptyChain {
		t.Fatalf("blocked wakeup enabled=%t paused_reason=%q", w.Enabled, w.PausedReason.String)
	}
	if got := e.f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='wakeup_skipped' AND details->>'reason'='empty_chain_guard'`, e.issue); got != 1 {
		t.Fatalf("guard notices = %d, want one", got)
	}
}

func TestEmptyChainGuardResetsAfterMaterialStateChange(t *testing.T) {
	e := newSkipEnv(t, false)
	setEmptyChainGuard(t, e, "block", 2)
	source := emptyChainSource(t, e)
	first := emptyChainTimer(t, e, source)
	wakeTick(t, e.f, e.s, first)
	e.finishRuns(t, "completed")
	e.f.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE context->>'wakeup_id'=$1`, util.UUIDToString(first)).Scan(&source)
	e.f.Exec(t, `UPDATE issue SET status='in_review',revision=revision+1 WHERE id=$1`, e.issue)
	second := emptyChainTimer(t, e, source)
	wakeTick(t, e.f, e.s, second)
	if emptyChainTaskCount(t, e) != 2 {
		t.Fatalf("issue_wakeup runs after material change = %d, want 2", emptyChainTaskCount(t, e))
	}
}

func TestRecurringEverySkipsUnchangedHumanWaitAndRunsAfterExternalComment(t *testing.T) {
	e := newSkipEnv(t, false)
	e.f.Exec(t, `UPDATE issue SET status='in_review',revision=revision+1 WHERE id=$1`, e.issue)
	w := wakeCreate(t, e.f, e.s, e.issue, WakeupInput{
		AgentID: e.agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60,
		Instruction: "Check the review state",
	})
	wakeTick(t, e.f, e.s, w.ID)
	e.finishRuns(t, "completed")
	wakeTick(t, e.f, e.s, w.ID)
	if got := wakeRuns(t, e.f, w.ID); got != 1 {
		t.Fatalf("runs during unchanged in_review = %d, want 1", got)
	}
	e.f.Comment(t, util.UUIDToString(e.issue), "Reviewer left a new comment")
	wakeTick(t, e.f, e.s, w.ID)
	if got := wakeRuns(t, e.f, w.ID); got != 2 {
		t.Fatalf("runs after external comment = %d, want 2", got)
	}
}

func TestRecurringEverySkipsNeedDecisionWithoutOpenRequest(t *testing.T) {
	e := newSkipEnv(t, false)
	e.f.Exec(t, `INSERT INTO issue_status (workspace_id,key,name,description,category,color,position) VALUES ($1,'need_decision','Need Decision','','started','#ff0000',1000)`, e.f.WorkspaceID)
	e.f.Exec(t, `UPDATE issue SET status='need_decision',revision=revision+1 WHERE id=$1`, e.issue)
	w := wakeCreate(t, e.f, e.s, e.issue, WakeupInput{
		AgentID: e.agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60,
		Instruction: "Check the decision state",
	})
	wakeTick(t, e.f, e.s, w.ID)
	e.finishRuns(t, "completed")
	wakeTick(t, e.f, e.s, w.ID)
	if got := wakeRuns(t, e.f, w.ID); got != 1 {
		t.Fatalf("runs during unchanged need_decision = %d, want 1", got)
	}
}

func TestRecurringEverySkipsUnchangedOpenDecisionWait(t *testing.T) {
	e := newSkipEnv(t, false)
	e.f.Exec(t, `UPDATE issue SET status='in_progress',revision=revision+1 WHERE id=$1`, e.issue)
	e.f.Exec(t, `INSERT INTO decision_request (workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, escalation_class, origin, status)
		VALUES ($1, $2, $3, $4, gen_random_uuid(), 'product_direction', 'asked', 'open')`,
		e.f.WorkspaceID, util.UUIDToString(e.issue), e.agent, e.f.UserID)
	w := wakeCreate(t, e.f, e.s, e.issue, WakeupInput{
		AgentID: e.agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60,
		Instruction: "Check the human decision",
	})
	wakeTick(t, e.f, e.s, w.ID)
	e.finishRuns(t, "completed")
	wakeTick(t, e.f, e.s, w.ID)
	if got := wakeRuns(t, e.f, w.ID); got != 1 {
		t.Fatalf("runs while waiting on an unchanged decision = %d, want 1", got)
	}
}

func TestRecurringEveryWatchAlwaysRunsDuringHumanWait(t *testing.T) {
	e := newSkipEnv(t, false)
	e.f.Exec(t, `UPDATE issue SET status='in_review',revision=revision+1 WHERE id=$1`, e.issue)
	w := wakeCreate(t, e.f, e.s, e.issue, WakeupInput{
		AgentID: e.agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60,
		Instruction: "Check on every scheduled tick", WatchInputs: []string{watchAlways},
	})
	wakeTick(t, e.f, e.s, w.ID)
	e.finishRuns(t, "completed")
	wakeTick(t, e.f, e.s, w.ID)
	if got := wakeRuns(t, e.f, w.ID); got != 2 {
		t.Fatalf("watch-always runs during unchanged in_review = %d, want 2", got)
	}
}

func TestSelfArmedTimeWakeupChainWarnModeKeepsRunning(t *testing.T) {
	e := newSkipEnv(t, false)
	setEmptyChainGuard(t, e, "warn", 1)
	source := emptyChainSource(t, e)
	first := emptyChainTimer(t, e, source)
	wakeTick(t, e.f, e.s, first)
	e.finishRuns(t, "completed")
	e.f.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE context->>'wakeup_id'=$1`, util.UUIDToString(first)).Scan(&source)
	second := emptyChainTimer(t, e, source)
	w := wakeTick(t, e.f, e.s, second)
	if !w.Enabled || emptyChainTaskCount(t, e) != 2 {
		t.Fatalf("warn mode stopped chain: enabled=%t runs=%d", w.Enabled, emptyChainTaskCount(t, e))
	}
}

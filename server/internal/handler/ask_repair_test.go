package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// repairEvent ends the fixture's run and records one block event for it through
// the real insert, then lets the recovery notice route it to repair.
func repairEvent(t *testing.T, fixture intentFixture, kind string, member, source any) string {
	t.Helper()
	setAskGuardMode(t, "block")
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, fixture.taskID)
	eventID := insertRepairEvent(t, fixture, fixture.taskID, kind, member, source)
	deliverRecoveries(t)
	return eventID
}

func insertRepairEvent(t *testing.T, fixture intentFixture, taskID, kind string, member, source any) string {
	t.Helper()
	params := db.InsertAskGuardEventParams{ID: parseUUID(uuid.NewString()), WorkspaceID: parseUUID(testWorkspaceID), IssueID: parseUUID(fixture.issueID),
		TaskID: parseUUID(taskID), OperationKind: kind, PayloadSha256: uuid.NewString(), Mode: "block"}
	if m, ok := member.(string); ok {
		params.MemberID = parseUUID(m)
	}
	if s, ok := source.(string); ok {
		params.SourceText = pgtype.Text{String: s, Valid: true}
	}
	event, err := testHandler.Queries.InsertAskGuardEvent(context.Background(), params)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM ask_repair_root WHERE issue_id = $1`, fixture.issueID)
		testPool.Exec(context.Background(), `DELETE FROM ask_guard_event WHERE issue_id = $1`, fixture.issueID)
		testPool.Exec(context.Background(), `DELETE FROM comment WHERE issue_id = $1 AND author_type = 'system'`, fixture.issueID)
	})
	return uuidToString(event.ID)
}

func admitRepairs(t *testing.T) {
	t.Helper()
	if err := testHandler.admitAskRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func settleRepairs(t *testing.T) {
	t.Helper()
	if err := testHandler.settleAskRepairs(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func repairTasks(t *testing.T, fixture intentFixture) (ids []string, notes []string) {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT id::text, COALESCE(handoff_note, '') FROM agent_task_queue WHERE issue_id = $1 AND id <> $2 ORDER BY created_at`, fixture.issueID, fixture.taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, note string
		if err := rows.Scan(&id, &note); err != nil {
			t.Fatal(err)
		}
		ids, notes = append(ids, id), append(notes, note)
	}
	return ids, notes
}

func rootState(t *testing.T, eventID string) (state, reason string) {
	t.Helper()
	var r *string
	dbfx.QueryRow(t, `SELECT state, failure_reason FROM ask_repair_root WHERE id = $1`, eventID).Scan(&state, &r)
	if r != nil {
		reason = *r
	}
	return state, reason
}

func systemComments(t *testing.T, fixture intentFixture) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT content FROM comment WHERE issue_id = $1 AND author_type = 'system' ORDER BY created_at`, fixture.issueID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			t.Fatal(err)
		}
		out = append(out, content)
	}
	return out
}

// TestAskRepairPureS1RunsAndSendsNoNotice: a source-less wakeup event goes to a
// repair run for the agent that produced it. The run message holds the exact
// request command; nobody gets a notice. A repeated pass admits nothing more.
func TestAskRepairPureS1RunsAndSendsNoNotice(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := repairEvent(t, fixture, "wakeup", nil, nil)
	admitRepairs(t)
	admitRepairs(t)

	ids, notes := repairTasks(t, fixture)
	if len(ids) != 1 {
		t.Fatalf("repair tasks = %d, want 1", len(ids))
	}
	for _, want := range []string{"multica decision request", "--issue " + fixture.issueID, "--recovers " + eventID} {
		if !strings.Contains(notes[0], want) {
			t.Fatalf("run message lacks %q:\n%s", want, notes[0])
		}
	}
	var agentID string
	dbfx.QueryRow(t, `SELECT agent_id::text FROM agent_task_queue WHERE id = $1`, ids[0]).Scan(&agentID)
	if agentID != fixture.agentID {
		t.Fatalf("repair went to %s, want the producing agent %s", agentID, fixture.agentID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM ask_recovery_notice WHERE event_id = $1`, eventID) + noticeMessagesFor(t, fixture); n != 0 {
		t.Fatalf("a notice was sent: %d rows", n)
	}
	var taskID string
	dbfx.QueryRow(t, `SELECT repair_task_id::text FROM ask_repair_root WHERE id = $1`, eventID).Scan(&taskID)
	if taskID != ids[0] {
		t.Fatalf("root admits task %s, want %s", taskID, ids[0])
	}
}

func onlyRepairTask(t *testing.T, fixture intentFixture) string {
	t.Helper()
	ids, _ := repairTasks(t, fixture)
	if len(ids) != 1 {
		t.Fatalf("repair tasks = %d, want 1", len(ids))
	}
	return ids[0]
}

func noticeMessagesFor(t *testing.T, fixture intentFixture) int {
	return dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND content LIKE '%automatic recovery%'`, fixture.issueID)
}

// TestAskRepairFreshEventGetsNoSecondRepair: an event the repair run produces
// inherits the root, so it never admits a second repair. The root fails, owned
// by the agent, with one system comment that mentions nobody.
func TestAskRepairFreshEventGetsNoSecondRepair(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := repairEvent(t, fixture, "wakeup", nil, nil)
	admitRepairs(t)
	repairTask := onlyRepairTask(t, fixture)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)

	fresh := insertRepairEvent(t, fixture, repairTask, "wakeup", nil, nil)
	var root string
	dbfx.QueryRow(t, `SELECT root_id::text FROM ask_guard_event WHERE id = $1`, fresh).Scan(&root)
	if root != eventID {
		t.Fatalf("fresh event root = %s, want %s", root, eventID)
	}
	deliverRecoveries(t)
	admitRepairs(t)
	admitRepairs(t)
	settleRepairs(t)

	if again, _ := repairTasks(t, fixture); len(again) != 1 {
		t.Fatalf("repair tasks = %d, want still 1", len(again))
	}
	if state, reason := rootState(t, eventID); state != "failed" || reason != "repair_created_ask" {
		t.Fatalf("root = %s/%s, want failed/repair_created_ask", state, reason)
	}
	comments := systemComments(t, fixture)
	if len(comments) != 1 {
		t.Fatalf("system comments = %d, want 1", len(comments))
	}
	if !strings.Contains(comments[0], fixture.agentName) || util.MentionRe.MatchString(comments[0]) {
		t.Fatalf("comment must name the agent and mention nobody:\n%s", comments[0])
	}
}

// TestAskRepairRestartDuringAdmission: a crash before the commit leaves no
// root and no task; the retry admits exactly one.
func TestAskRepairRestartDuringAdmission(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := repairEvent(t, fixture, "wakeup", nil, nil)
	askRepairFault = func(point string) error {
		if point == "before_commit" {
			return errors.New("crash at " + point)
		}
		return nil
	}
	t.Cleanup(func() { askRepairFault = nil })
	if err := testHandler.admitAskRepairs(context.Background()); err == nil {
		t.Fatal("expected the injected crash")
	}
	askRepairFault = nil
	if ids, _ := repairTasks(t, fixture); len(ids) != 0 || dbfx.Count(t, `SELECT count(*) FROM ask_repair_root WHERE id = $1`, eventID) != 0 {
		t.Fatal("a crashed admission left a task or a root")
	}
	admitRepairs(t)
	admitRepairs(t)
	if ids, _ := repairTasks(t, fixture); len(ids) != 1 {
		t.Fatalf("repair tasks after retry = %d, want 1", len(ids))
	}
}

// TestAskRepairUnavailableAgentFails: no agent to repair means an owned
// failure, one comment, no task.
func TestAskRepairUnavailableAgentFails(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := repairEvent(t, fixture, "wakeup", nil, nil)
	dbfx.Exec(t, `UPDATE agent SET archived_at = clock_timestamp() WHERE id = $1`, fixture.agentID)
	admitRepairs(t)
	admitRepairs(t)
	if ids, _ := repairTasks(t, fixture); len(ids) != 0 {
		t.Fatalf("repair tasks = %d, want 0", len(ids))
	}
	if state, reason := rootState(t, eventID); state != "failed" || reason != "agent_unavailable" {
		t.Fatalf("root = %s/%s, want failed/agent_unavailable", state, reason)
	}
	if got := systemComments(t, fixture); len(got) != 1 {
		t.Fatalf("system comments = %d, want 1", len(got))
	}
}

// TestAskRepairNoAccessRecipientGetsNoExcerpt: recipient_no_access still goes
// to repair, and neither the run message nor anything else repeats the source.
func TestAskRepairNoAccessRecipientGetsNoExcerpt(t *testing.T) {
	fixture := newIntentFixture(t)
	outsider := dbfx.User(t, "Outsider", "outsider-"+uuid.NewString()+"@test.invalid")
	eventID := repairEvent(t, fixture, "comment", outsider, "classified wording 7731")
	var reason string
	dbfx.QueryRow(t, `SELECT repair_reason FROM ask_guard_event WHERE id = $1`, eventID).Scan(&reason)
	if reason != askRecoveryNoAccess {
		t.Fatalf("repair_reason = %s, want %s", reason, askRecoveryNoAccess)
	}
	admitRepairs(t)
	ids, notes := repairTasks(t, fixture)
	if len(ids) != 1 || strings.Contains(notes[0], "classified wording 7731") || !strings.Contains(notes[0], "--recovers "+eventID) {
		t.Fatalf("want one repair run with the command and no excerpt, got %d: %v", len(ids), notes)
	}
}

// TestAskRepairSettlesOrFailsWhenRunEnds: a repair run that cleared the event
// settles the root; one that ended without a matching request fails it.
func TestAskRepairSettlesOrFailsWhenRunEnds(t *testing.T) {
	for _, c := range []struct {
		name, state, reason string
		clear               bool
	}{
		{"request made", "settled", "", true},
		{"no request", "failed", "no_matching_request", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture := newIntentFixture(t)
			eventID := repairEvent(t, fixture, "wakeup", nil, nil)
			admitRepairs(t)
			repairTask := onlyRepairTask(t, fixture)
			settleRepairs(t)
			if state, _ := rootState(t, eventID); state != "admitted" {
				t.Fatalf("root = %s while the repair run is live, want admitted", state)
			}
			if c.clear {
				dbfx.Exec(t, `UPDATE ask_guard_event SET cleared_at = clock_timestamp() WHERE id = $1`, eventID)
			}
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)
			settleRepairs(t)
			settleRepairs(t)
			if state, reason := rootState(t, eventID); state != c.state || reason != c.reason {
				t.Fatalf("root = %s/%s, want %s/%s", state, reason, c.state, c.reason)
			}
			want := 0
			if !c.clear {
				want = 1
			}
			if got := systemComments(t, fixture); len(got) != want {
				t.Fatalf("system comments = %d, want %d", len(got), want)
			}
		})
	}
}

// TestAskRepairSkipsChatLaneRuns: a chat-lane run only warns, so a block event
// naming one is never repaired.
func TestAskRepairSkipsChatLaneRuns(t *testing.T) {
	fixture := newIntentFixture(t)
	session := dbfx.ChatSession(t, fixture.agentID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET chat_session_id = $2 WHERE id = $1`, fixture.taskID, session)
	eventID := repairEvent(t, fixture, "wakeup", nil, nil)
	admitRepairs(t)
	if ids, _ := repairTasks(t, fixture); len(ids) != 0 || dbfx.Count(t, `SELECT count(*) FROM ask_repair_root WHERE id = $1`, eventID) != 0 {
		t.Fatal("a chat-lane event was repaired")
	}
}

// TestAskRepairFailureListedInBrief: an owned failure shows in the decision
// brief with its agent and a source excerpt for a workspace member.
func TestAskRepairFailureListedInBrief(t *testing.T) {
	fixture := newIntentFixture(t)
	// A recipient without access still goes to repair; a memberless ask would
	// now be delivered to the default recipient instead.
	outsider := dbfx.User(t, "Outsider", "outsider-"+uuid.NewString()+"@test.invalid")
	eventID := repairEvent(t, fixture, "comment", outsider, "please pick the plan")
	dbfx.Exec(t, `UPDATE agent SET archived_at = clock_timestamp() WHERE id = $1`, fixture.agentID)
	admitRepairs(t)

	w := httptest.NewRecorder()
	testHandler.GetAgentDecisionBrief(w, newRequest(http.MethodGet, "/api/agent-decisions/brief", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("brief = %d %s", w.Code, w.Body.String())
	}
	var out struct {
		AskFailures []struct {
			RootID  string `json:"root_id"`
			IssueID string `json:"issue_id"`
			Agent   string `json:"agent"`
			Reason  string `json:"reason"`
			Excerpt string `json:"excerpt"`
		} `json:"ask_failures"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, f := range out.AskFailures {
		if f.RootID == eventID {
			if f.IssueID != fixture.issueID || f.Agent != fixture.agentName || f.Reason != "agent_unavailable" || f.Excerpt != "please pick the plan" {
				t.Fatalf("failure = %+v", f)
			}
			return
		}
	}
	t.Fatalf("root %s missing from ask_failures: %s", eventID, w.Body.String())
}

// TestAskRepairMemberlessRequestSettlesRoot: a source-less wakeup event has no
// member, yet the request the repair run makes clears it and settles the root.
// An event that was never routed to repair stays unrecoverable.
func TestAskRepairMemberlessRequestSettlesRoot(t *testing.T) {
	fixture := newSingleCallFixture(t)
	stray := uuid.NewString()
	dbfx.Exec(t, `INSERT INTO ask_guard_event (id, workspace_id, issue_id, task_id, operation_kind, payload_sha256, mode) VALUES ($1, $2, $3, $4, 'wakeup', $5, 'block')`,
		stray, testWorkspaceID, fixture.issueID, uuid.NewString(), uuid.NewString())
	t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM ask_guard_event WHERE id = $1`, stray) })
	eventID := repairEvent(t, fixture.intentFixture, "wakeup", nil, nil)
	admitRepairs(t)
	repairTask := onlyRepairTask(t, fixture.intentFixture)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, repairTask)

	body := fixture.body()
	body["recovers"] = stray
	request := fixture.call(body)
	request.Header.Set("X-Task-ID", repairTask)
	testutil.Call(t, testHandler.RequestDecision, request).Want(http.StatusBadRequest)

	body["recovers"] = eventID
	request = fixture.call(body)
	request.Header.Set("X-Task-ID", repairTask)
	testutil.Call(t, testHandler.RequestDecision, request).Want(http.StatusCreated)
	if !eventCleared(t, eventID) || eventCleared(t, stray) {
		t.Fatal("the repair request must clear its own event and nothing else")
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)
	settleRepairs(t)
	settleRepairs(t)
	if state, reason := rootState(t, eventID); state != "settled" || reason != "" {
		t.Fatalf("root = %s/%s, want settled", state, reason)
	}
}

// TestAskRepairMessageNamesClass: the CLI refuses a request without --class, so
// the command in the run message must carry it.
func TestAskRepairMessageNamesClass(t *testing.T) {
	message := askRepairMessage(db.AskGuardEvent{ID: parseUUID(uuid.NewString())}, db.Issue{ID: parseUUID(uuid.NewString())})
	if !strings.Contains(message, "--class ") {
		t.Fatalf("run message lacks --class:\n%s", message)
	}
}

// TestAskRepairMessageOmitsPlaceholderPerson: an event without a member gives a
// command with no --for and no placeholder, since the server picks the person.
func TestAskRepairMessageOmitsPlaceholderPerson(t *testing.T) {
	issue := db.Issue{ID: parseUUID(uuid.NewString())}
	if message := askRepairMessage(db.AskGuardEvent{ID: parseUUID(uuid.NewString())}, issue); strings.Contains(message, "--for") || strings.Contains(message, "<person") {
		t.Fatalf("run message names a person it does not have:\n%s", message)
	}
	member := uuid.NewString()
	if message := askRepairMessage(db.AskGuardEvent{ID: parseUUID(uuid.NewString()), MemberID: parseUUID(member)}, issue); !strings.Contains(message, "--for "+member) {
		t.Fatalf("run message lacks the named person:\n%s", message)
	}
}

// TestAskRepairBypassesSpentBudgetWithoutUsingReviewException: the producing
// agent is the reviewer of an in_review issue whose budget is spent. The bounded
// repair is admitted, but it does not consume the reviewer's head admission.
func TestAskRepairBypassesSpentBudgetWithoutUsingReviewException(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 3363001, mergeEdgeSteps)
	setWorkspaceSettings(t, `{"run_budget":{"mode":"off"}}`)
	if _, err := testPool.Exec(context.Background(), `UPDATE issue_workflow SET max_runs_per_issue=2, run_budget_since=now()-interval '1 hour' WHERE id=$1`, c.workflowID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET status='in_progress', assignee_type='agent', assignee_id=$2 WHERE id=$1`, c.issueID, seededReadyAgentID(t)); err != nil {
		t.Fatal(err)
	}
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := testHandler.TaskService.EnqueueTaskForIssue(context.Background(), issue); err != nil {
			t.Fatalf("setup run %d: %v", i+1, err)
		}
		finishRuns(t, c)
	}
	setWorkspaceSettings(t, `{"run_budget":{"mode":"block"}}`)
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(context.Background(), issue); !errors.Is(err, service.ErrRunBudgetExhausted) {
		t.Fatalf("ordinary enqueue over the cap = %v, want ErrRunBudgetExhausted", err)
	}
	c.enter(t, "in_review")
	issue, err = testHandler.Queries.GetIssue(context.Background(), parseUUID(c.issueID))
	if err != nil {
		t.Fatal(err)
	}
	linkPR(t, c.issueID, 3363, "head-repair")
	task, err := testHandler.TaskService.EnqueueAskRepairTaskInTx(context.Background(), testHandler.Queries, issue, issue.AssigneeID, "repair")
	if err != nil {
		t.Fatalf("bounded repair over the cap refused: %v", err)
	}
	if !task.ID.Valid {
		t.Fatal("bounded repair returned no task")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM issue_review_admission WHERE issue_id = $1`, c.issueID); n != 0 {
		t.Fatalf("repair consumed %d head admissions", n)
	}
}

// TestAskRepairFailureWithoutAgentRowStillListed: a failed root whose agent is
// gone stays in the brief with the agent id as its owner.
func TestAskRepairFailureWithoutAgentRowStillListed(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := repairEvent(t, fixture, "wakeup", nil, nil)
	dbfx.Exec(t, `UPDATE agent SET archived_at = clock_timestamp() WHERE id = $1`, fixture.agentID)
	admitRepairs(t)
	dbfx.Exec(t, `DELETE FROM agent WHERE id = $1`, fixture.agentID)
	rows, err := testHandler.Queries.ListFailedAskRepairRoots(context.Background(), parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if uuidToString(row.ID) == eventID {
			if row.AgentName != fixture.agentID {
				t.Fatalf("owner = %q, want the agent id %s", row.AgentName, fixture.agentID)
			}
			return
		}
	}
	t.Fatalf("root %s missing with its agent row gone", eventID)
}

// bystanderRequest sends a decision request recovering eventID from a running
// task that is not the admitted repair run.
func bystanderRequest(t *testing.T, fixture singleCallFixture, eventID string) *testutil.Response {
	t.Helper()
	bystander := dbfx.Task(t, fixture.agentID, testutil.Cols{"issue_id": fixture.issueID, "status": "running", "runtime_id": handlerTestRuntimeID(t)})
	body := fixture.body()
	body["recovers"] = eventID
	request := fixture.call(body)
	request.Header.Set("X-Task-ID", bystander)
	return testutil.Call(t, testHandler.RequestDecision, request)
}

// TestAskRepairBystanderCannotMaskFailure: only the admitted repair run recovers
// a memberless event. Another task's request is refused, so a repair that ends
// with no request of its own still fails the root.
func TestAskRepairBystanderCannotMaskFailure(t *testing.T) {
	fixture := newSingleCallFixture(t)
	eventID := repairEvent(t, fixture.intentFixture, "wakeup", nil, nil)
	admitRepairs(t)
	repairTask := onlyRepairTask(t, fixture.intentFixture)

	bystanderRequest(t, fixture, eventID).Want(http.StatusBadRequest)
	if eventCleared(t, eventID) {
		t.Fatal("a bystander task cleared the event")
	}
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)
	settleRepairs(t)
	settleRepairs(t)
	if state, reason := rootState(t, eventID); state != "failed" || reason != "no_matching_request" {
		t.Fatalf("root = %s/%s, want failed/no_matching_request", state, reason)
	}
}

// TestAskRepairFailedRootCannotBeRecovered: a root that failed (refused admission,
// unavailable agent) has no live repair run, so nothing recovers its event.
func TestAskRepairFailedRootCannotBeRecovered(t *testing.T) {
	fixture := newSingleCallFixture(t)
	eventID := repairEvent(t, fixture.intentFixture, "wakeup", nil, nil)
	admitRepairs(t)
	repairTask := onlyRepairTask(t, fixture.intentFixture)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, repairTask)
	dbfx.Exec(t, `UPDATE ask_repair_root SET state = 'failed', failure_reason = 'admission_refused', failed_at = clock_timestamp() WHERE id = $1`, eventID)

	body := fixture.body()
	body["recovers"] = eventID
	request := fixture.call(body)
	request.Header.Set("X-Task-ID", repairTask)
	testutil.Call(t, testHandler.RequestDecision, request).Want(http.StatusBadRequest)
	if eventCleared(t, eventID) {
		t.Fatal("a failed root's event was cleared")
	}
}

// staleAsk ends one earlier run of the fixture's agent on its issue with one
// unserved ask for person, routed to repair. A nil member with a source that
// mentions the person is a comment ask; otherwise the event names the member.
func staleAsk(t *testing.T, fixture intentFixture, member, source any) string {
	t.Helper()
	return staleAskBy(t, fixture, fixture.agentID, member, source)
}

func staleAskBy(t *testing.T, fixture intentFixture, agentID string, member, source any) string {
	t.Helper()
	setAskGuardMode(t, "block")
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, fixture.taskID)
	task := dbfx.Task(t, agentID, testutil.Cols{"issue_id": fixture.issueID, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
	kind := "intent_target"
	if member == nil {
		kind = "comment"
	}
	eventID := insertRepairEvent(t, fixture, task, kind, member, source)
	deliverRecoveries(t)
	return eventID
}

// staleMemberlessAsk is an unserved ask with no recorded member that recovery
// sent to repair. Recovery now delivers a memberless ask to the default
// recipient, so the repair state is set directly.
func staleMemberlessAsk(t *testing.T, fixture intentFixture, source string) string {
	t.Helper()
	setAskGuardMode(t, "block")
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, fixture.taskID)
	task := dbfx.Task(t, fixture.agentID, testutil.Cols{"issue_id": fixture.issueID, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
	eventID := insertRepairEvent(t, fixture, task, "comment", nil, source)
	dbfx.Exec(t, `UPDATE ask_guard_event SET repair_reason = $2 WHERE id = $1`, eventID, askRecoveryNotSingle)
	return eventID
}

// askCard seeds a decision request on the fixture's issue for person. A zero
// created time keeps the database default (now).
func askCard(t *testing.T, fixture intentFixture, person, status string, created time.Time) string {
	t.Helper()
	cols := testutil.Cols{
		"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "asking_agent_id": fixture.agentID, "human_user_id": person,
		"chat_session_id": dbfx.ChatSession(t, fixture.agentID, testutil.Cols{"creator_id": person}),
		"ask":             "Keep approved r2?", "escalation_class": "product_direction", "origin": "asked", "status": status,
	}
	if !created.IsZero() {
		cols["created_at"] = created
	}
	id := dbfx.Insert(t, "decision_request", cols)
	dbfx.Cleanup(t, `DELETE FROM decision_request WHERE id = $1`, id)
	return id
}

// askCardOf seeds a card on the fixture's issue that carries the ask of an
// event: its decision intent belongs to the comment the event was refused on, as
// a card opened for that ask does. sameTaskOnly seeds a card of the same run
// for another comment instead: another question from the same run.
func askCardOf(t *testing.T, fixture intentFixture, person, status string, created time.Time, eventID string, sameTaskOnly bool) string {
	t.Helper()
	commentID := dbfx.Comment(t, fixture.issueID, "asking", testutil.Cols{"author_type": "agent", "author_id": fixture.agentID})
	taskID := fixture.taskID
	if sameTaskOnly {
		dbfx.QueryRow(t, `SELECT task_id::text FROM ask_guard_event WHERE id = $1`, eventID).Scan(&taskID)
	}
	dbfx.Exec(t, `UPDATE ask_guard_event SET comment_id = $2 WHERE id = $1`, eventID, commentID)
	if sameTaskOnly {
		commentID = dbfx.Comment(t, fixture.issueID, "another question", testutil.Cols{"author_type": "agent", "author_id": fixture.agentID})
	}
	intentID := dbfx.Insert(t, "decision_intent", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "task_id": taskID, "agent_id": fixture.agentID, "comment_id": commentID, "expires_at": time.Now().Add(3 * time.Minute)})
	cols := testutil.Cols{
		"workspace_id": testWorkspaceID, "issue_id": fixture.issueID, "asking_agent_id": fixture.agentID, "human_user_id": person,
		"chat_session_id": dbfx.ChatSession(t, fixture.agentID, testutil.Cols{"creator_id": person}),
		"ask":             "Keep approved r2?", "escalation_class": "product_direction", "origin": "asked", "status": status,
		"decision_intent_id": intentID,
	}
	if !created.IsZero() {
		cols["created_at"] = created
	}
	id := dbfx.Insert(t, "decision_request", cols)
	dbfx.Cleanup(t, `DELETE FROM decision_request WHERE id = $1`, id)
	return id
}

func repairRuns(t *testing.T, fixture intentFixture) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM ask_repair_root WHERE issue_id = $1 AND repair_task_id IS NOT NULL`, fixture.issueID)
}

func eventHeld(t *testing.T, eventID string) bool {
	t.Helper()
	return askGuardEventCount(t, "id = $1 AND cleared_at IS NULL AND repair_handled_at IS NULL", eventID) == 1 &&
		dbfx.Count(t, `SELECT count(*) FROM ask_repair_root WHERE id = $1`, eventID) == 0
}

func staleAskMention(person string) string {
	return "[@Asked human](mention://member/" + person + ") keep approved r2 or change the watchdog route?"
}

// TestAskRepairCoalescesStaleAsksPerPerson (CHE-11131): four unserved asks from
// earlier runs for the same person on the same issue admit one repair run. The
// rest wait while that run and its card are open, and the server clears them
// once the person answers the newer card. The person gets one card, not four.
func TestAskRepairCoalescesStaleAsksPerPerson(t *testing.T) {
	fixture := newIntentFixture(t)
	events := []string{
		staleAsk(t, fixture, fixture.humanID, nil),
		staleAsk(t, fixture, fixture.humanID, nil),
		staleMemberlessAsk(t, fixture, staleAskMention(fixture.humanID)),
		staleAsk(t, fixture, fixture.humanID, nil),
	}
	admitRepairs(t)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 1 {
		t.Fatalf("repair runs = %d, want 1 for one person on one issue", n)
	}
	// The one admitted ask moves first; the other three wait.
	var admitted string
	dbfx.QueryRow(t, `SELECT id::text FROM ask_repair_root WHERE issue_id = $1 AND state = 'admitted'`, fixture.issueID).Scan(&admitted)
	for i, id := range events {
		if id == admitted {
			events[0], events[i] = events[i], events[0]
		}
	}
	if events[0] != admitted {
		t.Fatalf("admitted root %s is none of the stale asks", admitted)
	}
	for _, id := range events[1:] {
		if !eventHeld(t, id) {
			t.Fatalf("ask %s was not held behind the admitted repair run", id)
		}
	}

	// The repair run asks once with --recovers and ends; its card is open.
	var repairTask string
	dbfx.QueryRow(t, `SELECT repair_task_id::text FROM ask_repair_root WHERE id = $1`, events[0]).Scan(&repairTask)
	card := askCard(t, fixture, fixture.humanID, "open", time.Time{})
	dbfx.Exec(t, `UPDATE ask_guard_event SET cleared_at = clock_timestamp(), cleared_by_request_id = $2 WHERE id = $1`, events[0], card)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)
	settleRepairs(t)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 1 {
		t.Fatalf("repair runs = %d while the card is open, want still 1", n)
	}
	for _, id := range events[1:] {
		if !eventHeld(t, id) {
			t.Fatalf("ask %s was not held while the person's card is open", id)
		}
	}

	dbfx.Exec(t, `UPDATE decision_request SET status = 'answered' WHERE id = $1`, card)
	admitRepairs(t)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 1 {
		t.Fatalf("repair runs = %d after the answer, want still 1", n)
	}
	for _, id := range events[1:] {
		if !eventCleared(t, id) {
			t.Fatalf("ask %s stayed open after the person answered a newer card", id)
		}
	}
	if state, _ := rootState(t, events[0]); state != "settled" {
		t.Fatalf("root = %q, want settled", state)
	}
	if got := systemComments(t, fixture); len(got) != 0 {
		t.Fatalf("system comments = %v, want none", got)
	}
}

// TestAskRepairAnsweredCardSupersedes (CHE-12522): only an answered card that
// carries this very ask, for the same person on the same issue, opened inside
// the re-ask window before the ask or any time after, clears it without a
// repair run. An answered card for another question never does, whether it is
// older, newer or from the same run: the ask still gets its repair run.
func TestAskRepairAnsweredCardSupersedes(t *testing.T) {
	for _, c := range []struct {
		name        string
		otherPerson bool
		card        string // "ask" carries the ask; "other" is another question; "run" is another question of the same run
		status      string
		age         time.Duration // how long before the ask the card opened; 0 keeps the database default (after the ask)
		runs        int
	}{
		{"newer answered card of this ask clears", false, "ask", "answered", 0, 0},
		{"older answered card of this ask inside the re-ask window clears", false, "ask", "answered", time.Hour, 0},
		{"answered card of this ask outside the re-ask window does not", false, "ask", "answered", decisionReaskWindow + time.Hour, 1},
		{"newer answered card of another question does not", false, "other", "answered", 0, 1},
		{"older answered card of another question does not", false, "other", "answered", time.Hour, 1},
		{"newer answered card of another question from the same run does not", false, "run", "answered", 0, 1},
		{"cancelled card of this ask does not", false, "ask", "cancelled", 0, 1},
		{"another person's card of this ask does not", true, "ask", "answered", 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture := newIntentFixture(t)
			eventID := staleAsk(t, fixture, fixture.humanID, nil)
			person := fixture.humanID
			if c.otherPerson {
				person = dbfx.User(t, "Other human", "other-"+uuid.NewString()+"@test.invalid")
			}
			created := time.Time{}
			if c.age > 0 {
				created = time.Now().Add(-c.age)
			}
			if c.card == "other" {
				askCard(t, fixture, person, c.status, created)
			} else {
				askCardOf(t, fixture, person, c.status, created, eventID, c.card == "run")
			}
			admitRepairs(t)
			if n := repairRuns(t, fixture); n != c.runs {
				t.Fatalf("repair runs = %d, want %d", n, c.runs)
			}
			if cleared := eventCleared(t, eventID); cleared != (c.runs == 0) {
				t.Fatalf("event cleared = %v, want %v", cleared, c.runs == 0)
			}
			if got := systemComments(t, fixture); len(got) != 0 {
				t.Fatalf("system comments = %v, want none", got)
			}
		})
	}
}

// TestAskRepairOpenCardSettlesAskWithoutRun (CHE-12522): the person already has
// an open card that carries this very ask, so the unserved ask settles at once:
// no repair run, no held event for the sweeper to revisit.
func TestAskRepairOpenCardSettlesAskWithoutRun(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := staleAsk(t, fixture, fixture.humanID, nil)
	askCardOf(t, fixture, fixture.humanID, "open", time.Time{}, eventID, false)
	admitRepairs(t)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 0 {
		t.Fatalf("repair runs = %d, want 0 while the person's card is open", n)
	}
	if !eventCleared(t, eventID) {
		t.Fatal("the ask stayed open behind the card that carries it")
	}
	if got := systemComments(t, fixture); len(got) != 0 {
		t.Fatalf("system comments = %v, want none", got)
	}
}

// TestAskRepairOpenCardOfAnotherQuestionKeepsAsk (CHE-12522): an open card for
// another question on the same issue and person, even from the same run, does
// not settle the ask. The ask is held, not cleared, so it is not lost; it gets
// its run once that card closes without carrying it.
func TestAskRepairOpenCardOfAnotherQuestionKeepsAsk(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := staleAsk(t, fixture, fixture.humanID, nil)
	card := askCardOf(t, fixture, fixture.humanID, "open", time.Time{}, eventID, true)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 0 {
		t.Fatalf("repair runs = %d, want 0 while the other card is open", n)
	}
	if eventCleared(t, eventID) || !eventHeld(t, eventID) {
		t.Fatal("the other card settled an ask it did not carry")
	}
	dbfx.Exec(t, `UPDATE decision_request SET status = 'cancelled' WHERE id = $1`, card)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 1 {
		t.Fatalf("repair runs = %d, want 1 once the other card closed", n)
	}
}

// repairRunRequest is the repair run's --recovers request for an event, made
// by the one repair task its root admitted, with a scope key of the caller's.
func repairRunRequest(t *testing.T, fixture singleCallFixture, eventID, scopeKey string) (*testutil.Response, string) {
	t.Helper()
	repairTask := onlyRepairTask(t, fixture.intentFixture)
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, repairTask)
	body := scopedBody(fixture, scopeKey)
	body["recovers"] = eventID
	request := fixture.call(body)
	request.Header.Set("X-Task-ID", repairTask)
	return testutil.Call(t, testHandler.RequestDecision, request), repairTask
}

// TestAskRepairDuplicateRefusalSettlesEvent (CHE-12522): the repair run's
// request is refused because its agent already asked this person the same open
// question under another scope key. The refusal stays, but the recovered event
// settles, so the root settles when the run ends and nothing dispatches another
// run.
func TestAskRepairDuplicateRefusalSettlesEvent(t *testing.T) {
	fixture := newSingleCallFixture(t)
	testutil.Call(t, testHandler.RequestDecision, fixture.call(scopedBody(fixture, "ask-recovery:first"))).Want(http.StatusCreated)
	eventID := repairEvent(t, fixture.intentFixture, "wakeup", nil, nil)
	admitRepairs(t)

	response, repairTask := repairRunRequest(t, fixture, eventID, "ask-recovery:second")
	response.Want(http.StatusConflict)
	if !eventCleared(t, eventID) {
		t.Fatal("the duplicate refusal left the recovered event open")
	}

	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)
	settleRepairs(t)
	admitRepairs(t)
	if state, reason := rootState(t, eventID); state != "settled" {
		t.Fatalf("root = %q (%s), want settled", state, reason)
	}
	if n := repairRuns(t, fixture.intentFixture); n != 1 {
		t.Fatalf("repair runs = %d, want 1", n)
	}
	if got := systemComments(t, fixture.intentFixture); len(got) != 0 {
		t.Fatalf("system comments = %v, want none", got)
	}
}

// TestAskRepairReplaySettlesEventWithoutNewCard (CHE-12522): the repair run's
// request repeats the same scope key, so the server replays the existing card:
// 200 with the original card id, no second card, and the event settles.
func TestAskRepairReplaySettlesEventWithoutNewCard(t *testing.T) {
	fixture := newSingleCallFixture(t)
	var first map[string]any
	testutil.Call(t, testHandler.RequestDecision, fixture.call(scopedBody(fixture, "ask-recovery:same"))).Want(http.StatusCreated).JSON(&first)
	eventID := repairEvent(t, fixture.intentFixture, "wakeup", nil, nil)
	admitRepairs(t)

	var replayed map[string]any
	response, repairTask := repairRunRequest(t, fixture, eventID, "ask-recovery:same")
	response.Want(http.StatusOK).JSON(&replayed)
	if replayed["id"] != first["id"] {
		t.Fatalf("replayed card = %v, want the original %v", replayed["id"], first["id"])
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, fixture.issueID); n != 1 {
		t.Fatalf("cards = %d, want 1", n)
	}
	if !eventCleared(t, eventID) {
		t.Fatal("the replayed card left the recovered event open")
	}

	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed' WHERE id = $1`, repairTask)
	settleRepairs(t)
	admitRepairs(t)
	if state, reason := rootState(t, eventID); state != "settled" {
		t.Fatalf("root = %q (%s), want settled", state, reason)
	}
	if n := repairRuns(t, fixture.intentFixture); n != 1 {
		t.Fatalf("repair runs = %d, want 1", n)
	}
}

// TestAskRepairRefusalDoesNotSettleAnotherQuestion (CHE-12522): the run that
// left the ask already opened a card to the person, but for another question,
// or one that is cancelled. The repair request is still refused as a repeat
// (CHE-8752), yet the ask it recovers stays open: the second question is not
// lost. A card of this very ask, open or answered, does settle it.
func TestAskRepairRefusalDoesNotSettleAnotherQuestion(t *testing.T) {
	for _, c := range []struct {
		name    string
		sameRun bool // the card is another question of the same run
		status  string
		settled bool
	}{
		{"open card of another question of the run", true, "open", false},
		{"answered card of another question of the run", true, "answered", false},
		{"cancelled card of this ask", false, "cancelled", false},
		{"open card of this ask", false, "open", true},
		{"answered card of this ask", false, "answered", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture := newSingleCallFixture(t)
			eventID := repairEvent(t, fixture.intentFixture, "wakeup", nil, nil)
			admitRepairs(t)
			askCardOf(t, fixture.intentFixture, fixture.humanID, c.status, time.Time{}, eventID, c.sameRun)
			response, _ := repairRunRequest(t, fixture, eventID, "ask-recovery:repair")
			response.Want(http.StatusConflict)
			if got := eventCleared(t, eventID); got != c.settled {
				t.Fatalf("event cleared = %v, want %v", got, c.settled)
			}
		})
	}
}

// TestAskRepairOldOpenCardOfThisAskSettles (CHE-12522): the re-ask window bounds
// only an answered card. An open card that carries the ask settles it however
// long ago it opened, with no repair run.
func TestAskRepairOldOpenCardOfThisAskSettles(t *testing.T) {
	fixture := newIntentFixture(t)
	eventID := staleAsk(t, fixture, fixture.humanID, nil)
	askCardOf(t, fixture, fixture.humanID, "open", time.Now().Add(-decisionReaskWindow-time.Hour), eventID, false)
	admitRepairs(t)
	if n := repairRuns(t, fixture); n != 0 {
		t.Fatalf("repair runs = %d, want 0 behind the open card", n)
	}
	if !eventCleared(t, eventID) {
		t.Fatal("an old open card of this ask left it unsettled")
	}
}

// TestAskRepairOtherPersonIsNotHeld (CHE-11131): the merge is per person. An
// ask for a second person on the same issue gets its own repair run while the
// first person's run is admitted. The second ask comes from another agent: one
// agent has one pending run per issue, which is a separate gate.
func TestAskRepairOtherPersonIsNotHeld(t *testing.T) {
	fixture := newIntentFixture(t)
	other := dbfx.User(t, "Other human", "other-"+uuid.NewString()+"@test.invalid")
	dbfx.Insert(t, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": other, "role": "member"})
	first := staleAsk(t, fixture, fixture.humanID, nil)
	second := staleAskBy(t, fixture, createHandlerTestAgent(t, "ask-repair-other-"+uuid.NewString()[:8], []byte("[]")), other, nil)
	admitRepairs(t)
	for _, id := range []string{first, second} {
		if state, _ := rootState(t, id); state != "admitted" {
			t.Fatalf("root %s = %q, want admitted", id, state)
		}
	}
}

// TestAskRepairHeldAsksDoNotStarveOthers (CHE-11131): more held asks than one
// batch do not stop a later ask for another person from being admitted.
func TestAskRepairHeldAsksDoNotStarveOthers(t *testing.T) {
	fixture := newIntentFixture(t)
	askCard(t, fixture, fixture.humanID, "open", time.Time{})
	for range askRepairBatch + 1 {
		staleAsk(t, fixture, fixture.humanID, nil)
	}
	other := dbfx.User(t, "Other human", "other-"+uuid.NewString()+"@test.invalid")
	dbfx.Insert(t, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": other, "role": "member"})
	late := staleAskBy(t, fixture, createHandlerTestAgent(t, "ask-repair-late-"+uuid.NewString()[:8], []byte("[]")), other, nil)
	admitRepairs(t)
	if state, _ := rootState(t, late); state != "admitted" {
		t.Fatalf("late ask root = %q, want admitted past the held batch", state)
	}
	if n := repairRuns(t, fixture); n != 1 {
		t.Fatalf("repair runs = %d, want 1 (only the other person)", n)
	}
}

// TestAskRepairRequestClearsOlderEventsAcrossRuns exercises the real request path.
func TestAskRepairRequestClearsOlderEventsAcrossRuns(t *testing.T) {
	setAskGuardMode(t, "block")
	fixture := newSingleCallFixture(t)
	other := dbfx.User(t, "Other human", "older-"+uuid.NewString()+"@test.invalid")
	dbfx.Insert(t, "member", testutil.Cols{"workspace_id": testWorkspaceID, "user_id": other, "role": "member"})
	var older []string
	for range 4 {
		task := dbfx.Task(t, fixture.agentID, testutil.Cols{"issue_id": fixture.issueID, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
		older = append(older, taskEvent(t, fixture.issueID, task, fixture.humanID))
	}
	legacy := taskEvent(t, fixture.issueID, fixture.taskID, fixture.humanID)
	dbfx.Exec(t, `UPDATE ask_guard_event SET member_id = NULL, source_text = $2 WHERE id = $1`, legacy, staleAskMention(fixture.humanID))
	ambiguous := taskEvent(t, fixture.issueID, fixture.taskID, fixture.humanID)
	dbfx.Exec(t, `UPDATE ask_guard_event SET member_id = NULL, source_text = $2 WHERE id = $1`, ambiguous, staleAskMention(fixture.humanID)+staleAskMention(other))
	otherPerson := taskEvent(t, fixture.issueID, fixture.taskID, other)
	otherIssue := taskEvent(t, dbfx.Issue(t, "other issue", nil), fixture.taskID, fixture.humanID)
	newer := taskEvent(t, fixture.issueID, fixture.taskID, fixture.humanID)
	dbfx.Exec(t, `UPDATE ask_guard_event SET created_at = clock_timestamp() + interval '1 hour' WHERE id = $1`, newer)

	body := fixture.body()
	body["recovers"] = older[0]
	testutil.Call(t, testHandler.RequestDecision, fixture.call(body)).Want(http.StatusCreated)
	for _, id := range append(older, legacy) {
		if !eventCleared(t, id) {
			t.Errorf("older event %s remains open", id)
		}
	}
	for _, id := range []string{otherPerson, otherIssue, newer, ambiguous} {
		if eventCleared(t, id) {
			t.Errorf("unrelated or newer event %s was cleared", id)
		}
	}
}

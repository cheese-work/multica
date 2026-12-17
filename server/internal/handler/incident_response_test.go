package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/incident"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type incidentFixture struct {
	agentID      string
	notifyUserID string
}

// incidentSweepFixture turns incident_response on for the shared test workspace, gives the
// member one DM and seeds three failed runs of one provider error class on three issues
// (the 25/11 shape: same class, 3 runs, 2+ issues). Cleanup restores the workspace.
func incidentSweepFixture(t *testing.T, mode string) incidentFixture {
	return incidentSweepFixtureDM(t, mode, true)
}

// incidentSweepFixtureDM is incidentSweepFixture with the member DM optional: withDM false leaves the
// member with no active DM, the case where the notification has nowhere to go yet.
func incidentSweepFixtureDM(t *testing.T, mode string, withDM bool) incidentFixture {
	t.Helper()
	notifyUserID := dbfx.User(t, "Incident Notify User", fmt.Sprintf("incident-notify-%d@multica.test", time.Now().UnixNano()))
	dbfx.Member(t, testWorkspaceID, notifyUserID, "member")
	var previous []byte
	dbfx.QueryRow(t, `SELECT settings FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('incident_response',
		jsonb_build_object('mode', $2::text, 'notify_user_id', $3::text)) WHERE id = $1`, testWorkspaceID, mode, notifyUserID)
	agentID := createHandlerTestAgent(t, "incident sweep agent", nil)
	fx := incidentFixture{agentID: agentID, notifyUserID: notifyUserID}
	if withDM {
		fx.seedIncidentDM(t)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		testPool.Exec(ctx, `DELETE FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' IS NOT NULL`, testWorkspaceID)
		testPool.Exec(ctx, `DELETE FROM chat_session WHERE workspace_id = $1 AND creator_id = $2`, testWorkspaceID, notifyUserID)
		testPool.Exec(ctx, `UPDATE workspace SET settings = $2 WHERE id = $1`, testWorkspaceID, previous)
	})
	for _, title := range []string{"a", "b", "c"} {
		issueID := dbfx.Issue(t, "incident victim "+title)
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":   handlerTestRuntimeID(t),
			"issue_id":     issueID,
			"status":       "failed",
			"error":        "Concurrency limit exceeded for account",
			"completed_at": testutil.Raw("now()"),
		})
	}
	// dbfx.Issue numbers by MAX+1; CreateIssue draws from issue_counter, so sync it.
	dbfx.Exec(t, `UPDATE workspace SET issue_counter = GREATEST(issue_counter, (SELECT COALESCE(MAX(number), 0) FROM issue WHERE workspace_id = $1)) WHERE id = $1`, testWorkspaceID)
	return fx
}

func (fx incidentFixture) seedIncidentDM(t *testing.T) string {
	t.Helper()
	var sessionID string
	dbfx.QueryRow(t, `INSERT INTO chat_session (workspace_id, agent_id, creator_id, title, status)
		VALUES ($1, $2, $3, 'incident dm', 'active') RETURNING id`, testWorkspaceID, fx.agentID, fx.notifyUserID).Scan(&sessionID)
	return sessionID
}

func (fx incidentFixture) incidentCounts(t *testing.T) (issues, dms int) {
	t.Helper()
	dbfx.QueryRow(t, `SELECT count(*) FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&issues)
	dbfx.QueryRow(t, `SELECT count(*) FROM chat_message m JOIN chat_session s ON s.id = m.chat_session_id
		WHERE s.workspace_id = $1 AND s.creator_id = $2 AND m.sent_via = 'system' AND m.content LIKE 'Provider incident `+"`concurrency_limit`"+`%'`,
		testWorkspaceID, fx.notifyUserID).Scan(&dms)
	return issues, dms
}

func TestSweepIncidentsOpensOneIncidentAndOneDM(t *testing.T) {
	fx := incidentSweepFixture(t, "act")
	for sweep := 1; sweep <= 2; sweep++ {
		if err := testHandler.SweepIncidents(context.Background()); err != nil {
			t.Fatalf("sweep %d: %v", sweep, err)
		}
		if issues, dms := fx.incidentCounts(t); issues != 1 || dms != 1 {
			t.Fatalf("after sweep %d: %d incident issues and %d DMs, want 1 and 1", sweep, issues, dms)
		}
	}
	var priority string
	dbfx.QueryRow(t, `SELECT priority FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&priority)
	if priority != "urgent" {
		t.Fatalf("incident priority = %q, want urgent", priority)
	}
}

func TestSweepIncidentsShadowModeChangesNothing(t *testing.T) {
	fx := incidentSweepFixture(t, "shadow")
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if issues, dms := fx.incidentCounts(t); issues != 0 || dms != 0 {
		t.Fatalf("shadow mode wrote %d issues and %d DMs, want 0 and 0", issues, dms)
	}
}

func TestSweepIncidentsClosesAfterQuietWindow(t *testing.T) {
	incidentSweepFixture(t, "act")
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Age every failure and the incident's own record past the 30 minute window.
	dbfx.Exec(t, `UPDATE agent_task_queue SET completed_at = now() - interval '2 hours' WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id = $1 AND title LIKE 'incident victim %')`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || jsonb_build_object('incident_last_failure_at', to_char(now() - interval '2 hours', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status string
	var closing int
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&status)
	dbfx.QueryRow(t, `SELECT count(*) FROM comment c JOIN issue i ON i.id = c.issue_id WHERE i.metadata ->> 'incident_class' = 'concurrency_limit' AND c.content LIKE 'Closed:%'`).Scan(&closing)
	if status != "done" || closing != 1 {
		t.Fatalf("after the quiet window: status %q, %d closing comments, want done and 1", status, closing)
	}
}

func TestValidateIncidentResponseSetting(t *testing.T) {
	const uuid = "8f4d3a52-2b6e-4f0a-9d3e-5a1c7b9e0f11"
	cases := []struct {
		name    string
		value   any
		wantErr bool
	}{
		{"absent key", map[string]any{"other": 1}, false},
		{"not an object settings", "x", false},
		{"off needs nothing", map[string]any{"incident_response": map[string]any{"mode": "off"}}, false},
		{"shadow needs nothing", map[string]any{"incident_response": map[string]any{"mode": "shadow"}}, false},
		{"act with notify user", map[string]any{"incident_response": map[string]any{"mode": "act", "notify_user_id": uuid, "project_id": uuid}}, false},
		{"act without notify user", map[string]any{"incident_response": map[string]any{"mode": "act"}}, true},
		{"act with bad notify user", map[string]any{"incident_response": map[string]any{"mode": "act", "notify_user_id": "nope"}}, true},
		{"bad project id", map[string]any{"incident_response": map[string]any{"mode": "shadow", "project_id": "nope"}}, true},
		{"unknown mode", map[string]any{"incident_response": map[string]any{"mode": "loud"}}, true},
		{"not an object value", map[string]any{"incident_response": "act"}, true},
	}
	for _, c := range cases {
		if err := validateIncidentResponseSetting(c.value); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
	}
}

// The member has no active DM when the incident opens: the incident is kept, the DM is held and
// delivered once by the first sweep after a DM exists.
func TestSweepIncidentsRetriesDMUntilDelivered(t *testing.T) {
	fx := incidentSweepFixtureDM(t, "act", false)
	for sweep := 1; sweep <= 2; sweep++ {
		if err := testHandler.SweepIncidents(context.Background()); err != nil {
			t.Fatalf("sweep %d without DM: %v", sweep, err)
		}
		if issues, dms := fx.incidentCounts(t); issues != 1 || dms != 0 {
			t.Fatalf("sweep %d without DM: %d incident issues and %d DMs, want 1 and 0", sweep, issues, dms)
		}
	}
	fx.seedIncidentDM(t)
	for sweep := 3; sweep <= 4; sweep++ {
		if err := testHandler.SweepIncidents(context.Background()); err != nil {
			t.Fatalf("sweep %d with DM: %v", sweep, err)
		}
		if issues, dms := fx.incidentCounts(t); issues != 1 || dms != 1 {
			t.Fatalf("sweep %d with DM: %d incident issues and %d DMs, want 1 and 1", sweep, issues, dms)
		}
	}
}

// incidentRerouteFixture puts the failing agent on a codex runtime (lab openai) and adds a healthy agent on a
// claude runtime (lab anthropic) with free slots. Victim issue "a" is author work, "b" a review.
func incidentRerouteFixture(t *testing.T) (fx incidentFixture, healthyID, authorIssue, reviewIssue string) {
	t.Helper()
	fx = incidentSweepFixture(t, "act")
	codex := dbfx.Runtime(t, "incident codex "+safeTestName(t), testutil.Cols{"provider": "codex"})
	claude := dbfx.Runtime(t, "incident claude "+safeTestName(t), testutil.Cols{"provider": "claude"})
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, fx.agentID, codex)
	healthyID = createHandlerTestAgent(t, "incident healthy agent", nil)
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $2, max_concurrent_tasks = 3 WHERE id = $1`, healthyID, claude)
	assign := func(title, status string) string {
		var id string
		dbfx.QueryRow(t, `SELECT id FROM issue WHERE workspace_id = $1 AND title = $2`, testWorkspaceID, "incident victim "+title).Scan(&id)
		dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2, status = $3 WHERE id = $1`, id, fx.agentID, status)
		return id
	}
	return fx, healthyID, assign("a", "in_progress"), assign("b", "agent_review")
}

func issueAssignee(t *testing.T, issueID string) string {
	t.Helper()
	var assignee string
	dbfx.QueryRow(t, `SELECT COALESCE(assignee_id::text, '') FROM issue WHERE id = $1`, issueID).Scan(&assignee)
	return assignee
}

func issueCommentCount(t *testing.T, issueID string) (n int) {
	t.Helper()
	dbfx.QueryRow(t, `SELECT count(*) FROM comment WHERE issue_id = $1`, issueID).Scan(&n)
	return n
}

// An open incident moves failed author work to a healthy agent of another lab, keeps the review where it is
// with one visible note, and does neither twice.
func TestSweepIncidentsReroutesAuthorWorkAndKeepsReviewQueued(t *testing.T) {
	fx, healthyID, authorIssue, reviewIssue := incidentRerouteFixture(t)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := issueAssignee(t, authorIssue); got != healthyID {
		t.Fatalf("author issue assignee = %s, want the healthy agent %s", got, healthyID)
	}
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, healthyID).Scan(&queued)
	if queued != 1 {
		t.Fatalf("healthy agent has %d queued runs on the author issue, want 1", queued)
	}
	if got := issueAssignee(t, reviewIssue); got != fx.agentID {
		t.Fatalf("review issue moved to %s: reviews never move during an incident", got)
	}
	reviewNotes := issueCommentCount(t, reviewIssue)
	if reviewNotes != 1 {
		t.Fatalf("review issue has %d comments, want the one visible note", reviewNotes)
	}
	if issues, dms := fx.incidentCounts(t); issues != 1 || dms != 1 {
		t.Fatalf("%d incident issues and %d DMs, want 1 and 1", issues, dms)
	}

	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if issueCommentCount(t, reviewIssue) != reviewNotes {
		t.Fatalf("the second sweep repeated the waiting note")
	}
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, authorIssue).Scan(&queued)
	if queued != 1 {
		t.Fatalf("the second sweep left %d queued runs on the author issue, want 1", queued)
	}
	if _, dms := fx.incidentCounts(t); dms != 1 {
		t.Fatalf("%d DMs after two sweeps, want 1", dms)
	}
}

// With no healthy agent of another lab, author work waits too and nothing moves.
func TestSweepIncidentsKeepsWorkWhenNoHealthyAgent(t *testing.T) {
	fx, healthyID, authorIssue, _ := incidentRerouteFixture(t)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, healthyID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := issueAssignee(t, authorIssue); got != fx.agentID {
		t.Fatalf("author issue moved to %s with no healthy agent", got)
	}
}

type closeOpts struct {
	successModel string // model of a later successful run on the failing agent's runtime: "" for none
	extraAuthor  bool   // a second author issue, so two failed runs are eligible together
	// claimedOnly: the failed runs failed before the daemon reported its launch, so they carry the model the claim
	// handed the daemon (claimed_model) and no applied model.
	claimedOnly bool
}

const failedRunModel = "incident-fixture-model"

// closeRerouteIncident runs the sweep that opens the incident with the healthy agent paused (the work stays),
// gives the failed runs the provider and model they would have recorded, ages the failures, and optionally adds a
// later successful model run. It then sweeps once.
func closeRerouteIncident(t *testing.T, opts closeOpts) (fx incidentFixture, authorIssue, reviewIssue, secondIssue string) {
	t.Helper()
	fx, healthyID, authorIssue, reviewIssue := incidentRerouteFixture(t)
	// The shared admission paces a workspace's recoveries by their claims: start and end without another test's.
	dbfx.Exec(t, `DELETE FROM recovery_claim WHERE workspace_id = $1`, testWorkspaceID)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM recovery_claim WHERE workspace_id = $1`, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, healthyID)
	if opts.extraAuthor {
		dbfx.QueryRow(t, `SELECT id FROM issue WHERE workspace_id = $1 AND title = 'incident victim c'`, testWorkspaceID).Scan(&secondIssue)
		dbfx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $2, status = 'in_progress' WHERE id = $1`, secondIssue, fx.agentID)
	}
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id FROM agent WHERE id = $1`, fx.agentID).Scan(&runtimeID)
	// A native retry already owns the review issue: a queued successor of the failed run.
	dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": handlerTestRuntimeID(t), "issue_id": reviewIssue, "status": "queued"})
	dbfx.Exec(t, `UPDATE agent_task_queue SET completed_at = now() - interval '2 hours', created_at = now() - interval '2 hours 30 minutes',
		runtime_id = $2, applied_model = CASE WHEN $4::bool THEN NULL ELSE $3 END, claimed_model = CASE WHEN $4::bool THEN $3 ELSE NULL END
		WHERE status = 'failed' AND issue_id IN (SELECT id FROM issue WHERE workspace_id = $1 AND title LIKE 'incident victim %')`, testWorkspaceID, runtimeID, failedRunModel, opts.claimedOnly)
	dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '3 hours',
		metadata = metadata || jsonb_build_object('incident_last_failure_at', to_char(now() - interval '2 hours', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	if opts.successModel != "" {
		other := dbfx.Issue(t, "incident recovery proof")
		dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": other, "status": "completed",
			"applied_model": opts.successModel, "completed_at": testutil.Raw("now() - interval '1 hour'")})
	}
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fx, authorIssue, reviewIssue, secondIssue
}

func closingReport(t *testing.T) (report string) {
	t.Helper()
	dbfx.QueryRow(t, `SELECT c.content FROM comment c JOIN issue i ON i.id = c.issue_id
		WHERE i.metadata ->> 'incident_class' = 'concurrency_limit' AND c.content LIKE 'Closed:%'`).Scan(&report)
	return report
}

// When the incident closes and the lane has recovered, a failed run that nothing else owns is started once, a
// run that a native retry already replaced is left alone, and a second sweep retries nothing more.
func TestSweepIncidentsRetriesFailedRunOnceAtClose(t *testing.T) {
	fx, authorIssue, reviewIssue, _ := closeRerouteIncident(t, closeOpts{successModel: failedRunModel})
	var started int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, fx.agentID).Scan(&started)
	if started != 1 {
		t.Fatalf("the author issue has %d queued runs after close, want exactly the one retry", started)
	}
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, reviewIssue).Scan(&started)
	if started != 1 {
		t.Fatalf("the review issue has %d queued runs, want only the native retry", started)
	}
	report := closingReport(t)
	if !strings.Contains(report, "Retried: 1.") || !strings.Contains(report, incident.SkipBusy) {
		t.Fatalf("close comment does not say what was retried and skipped:\n%s", report)
	}
}

// A quiet lane is not a recovered lane: with no successful model run after the failures, nothing is retried.
func TestSweepIncidentsDoesNotRetryAnUnrecoveredLane(t *testing.T) {
	fx, authorIssue, _, _ := closeRerouteIncident(t, closeOpts{})
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, fx.agentID).Scan(&queued)
	if queued != 0 {
		t.Fatalf("the author issue has %d queued runs, want none: the lane never recovered", queued)
	}
	if report := closingReport(t); !strings.Contains(report, "Retried: 0.") || !strings.Contains(report, incident.SkipUnrecovered) {
		t.Fatalf("close comment must name the unrecovered lane:\n%s", report)
	}
}

// A success on another model does not release a failure on this one, whatever the agent runs now.
func TestSweepIncidentsRetryNeedsTheSameModel(t *testing.T) {
	fx, authorIssue, _, _ := closeRerouteIncident(t, closeOpts{successModel: "some-other-model"})
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, fx.agentID).Scan(&queued)
	if queued != 0 {
		t.Fatalf("a success on another model released the failed run: %d queued runs", queued)
	}
	if report := closingReport(t); !strings.Contains(report, incident.SkipUnrecovered) {
		t.Fatalf("close comment must name the missing recovery:\n%s", report)
	}
}

// The shared admission paces the second of two eligible failures. The incident stays open with that run
// pending, and a later sweep retries it through the same admission and then closes.
func TestSweepIncidentsLeavesAPacedRetryForALaterSweep(t *testing.T) {
	fx, authorIssue, _, secondIssue := closeRerouteIncident(t, closeOpts{successModel: failedRunModel, extraAuthor: true})
	queuedOn := func(issue string) (n int) {
		dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, issue, fx.agentID).Scan(&n)
		return n
	}
	if got := queuedOn(authorIssue) + queuedOn(secondIssue); got != 1 {
		t.Fatalf("%d runs retried in the first sweep, want exactly one: the second is paced", got)
	}
	var status string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&status)
	if status == "done" {
		t.Fatal("the incident closed with a paced retry still pending")
	}
	dbfx.Exec(t, `UPDATE recovery_claim SET claimed_at = now() - interval '1 hour' WHERE workspace_id = $1`, testWorkspaceID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := queuedOn(authorIssue) + queuedOn(secondIssue); got != 2 {
		t.Fatalf("%d runs retried after the pacing window, want both", got)
	}
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&status)
	if status != "done" {
		t.Fatalf("incident status %q after the last retry, want done", status)
	}
	if report := closingReport(t); !strings.Contains(report, "Retried: 2.") {
		t.Fatalf("close comment must count both retries:\n%s", report)
	}
}

// The moves are committed on the incident before the one DM, so a member with no DM yet still gets the
// committed counts when a DM appears, and gets one message.
func TestSweepIncidentsKeepsCommittedMovesForAHeldDM(t *testing.T) {
	fx, healthyID, authorIssue, _ := incidentRerouteFixture(t)
	dbfx.Exec(t, `DELETE FROM chat_session WHERE workspace_id = $1 AND creator_id = $2`, testWorkspaceID, fx.notifyUserID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := issueAssignee(t, authorIssue); got != healthyID {
		t.Fatalf("author issue assignee = %s, want the healthy agent", got)
	}
	var moved int
	var due, held string
	dbfx.QueryRow(t, `SELECT COALESCE((metadata ->> 'incident_moved')::int, 0), COALESCE(metadata ->> 'incident_dm_due', ''), COALESCE(metadata ->> 'incident_dm_text', '')
		FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&moved, &due, &held)
	if moved != 1 || due != "" || !strings.Contains(held, "Rerouted to healthy agents: 1 issues") {
		t.Fatalf("moved=%d due=%q held=%q: the committed move must be counted and the DM held", moved, due, held)
	}
	fx.seedIncidentDM(t)
	for sweep := 0; sweep < 2; sweep++ {
		if err := testHandler.SweepIncidents(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, dms := fx.incidentCounts(t); dms != 1 {
		t.Fatalf("%d DMs, want 1", dms)
	}
}

// The incident metadata holds primitive values only: the lists the sweep keeps are strings.
func TestSweepIncidentsKeepsMetadataPrimitive(t *testing.T) {
	_, _, _, reviewIssue := incidentRerouteFixture(t)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var waiting string
	dbfx.QueryRow(t, `SELECT COALESCE(metadata ->> 'incident_waiting', '') FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&waiting)
	if waiting != reviewIssue {
		t.Fatalf("incident_waiting = %q, want the waiting review issue %q", waiting, reviewIssue)
	}
}

// A move that cannot commit is not reported as done: the DM counts committed moves only.
func TestSweepIncidentsDMCountsCommittedMovesOnly(t *testing.T) {
	fx, healthyID, authorIssue, _ := incidentRerouteFixture(t)
	// The healthy agent already has a queued run on the author issue, so the move cannot take the slot.
	dbfx.Task(t, healthyID, testutil.Cols{"runtime_id": handlerTestRuntimeID(t), "issue_id": authorIssue, "status": "queued"})
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := issueAssignee(t, authorIssue); got != fx.agentID {
		t.Fatalf("the author issue moved to %s although its slot was taken", got)
	}
	var dm string
	dbfx.QueryRow(t, `SELECT m.content FROM chat_message m JOIN chat_session s ON s.id = m.chat_session_id
		WHERE s.workspace_id = $1 AND s.creator_id = $2 AND m.sent_via = 'system'`, testWorkspaceID, fx.notifyUserID).Scan(&dm)
	if !strings.Contains(dm, "Rerouted to healthy agents: 0 issues") {
		t.Fatalf("the DM reports a move that did not commit:\n%s", dm)
	}
}

// A move planned in an author step is not applied once the issue has moved on to review under the same assignee.
func TestRerouteRevalidatesTheStepUnderLock(t *testing.T) {
	fx, healthyID, authorIssue, _ := incidentRerouteFixture(t)
	issueUUID, agentUUID, healthyUUID := parseUUID(authorIssue), parseUUID(fx.agentID), parseUUID(healthyID)
	var failedRun string
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id = $1 AND status = 'failed'`, authorIssue).Scan(&failedRun)
	dbfx.Exec(t, `UPDATE issue SET status = 'agent_review' WHERE id = $1`, authorIssue)
	issue, err := testHandler.Queries.GetIssue(context.Background(), issueUUID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = testHandler.TaskService.RerouteFailedIssueRun(context.Background(), issue, agentUUID, healthyUUID, parseUUID(failedRun), "in_progress", nil)
	if !errors.Is(err, service.ErrRerouteNotApplicable) {
		t.Fatalf("err = %v, want ErrRerouteNotApplicable", err)
	}
	if got := issueAssignee(t, authorIssue); got != fx.agentID {
		t.Fatalf("the issue moved to %s after it left the author step", got)
	}
}

// The close retry yields to a native retry that was queued after the plan was read: the native run is not
// cancelled and no second successor is made.
func TestRetryFailedRunForIncidentYieldsToNativeRetry(t *testing.T) {
	fx, _, authorIssue, _ := incidentRerouteFixture(t)
	var failedRun string
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id = $1 AND status = 'failed'`, authorIssue).Scan(&failedRun)
	dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": handlerTestRuntimeID(t), "issue_id": authorIssue, "status": "queued", "parent_task_id": failedRun, "retry_of_task_id": failedRun})
	child, result, _, err := testHandler.TaskService.RetryFailedRunForIncident(context.Background(), parseUUID(failedRun))
	if err != nil {
		t.Fatal(err)
	}
	if child != nil || result != service.IncidentRetryYielded {
		t.Fatalf("the incident retry returned run %v, result %q: it must yield to the native retry", child, result)
	}
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, authorIssue).Scan(&queued)
	if queued != 1 {
		t.Fatalf("%d queued runs, want only the native retry", queued)
	}
}

// A move and its count on the incident commit together: when the count cannot be written, the move rolls back, so a
// committed move is never missing from the count the one DM states.
func TestRerouteReceiptFailureRollsTheMoveBack(t *testing.T) {
	fx, healthyID, authorIssue, _ := incidentRerouteFixture(t)
	var failedRun string
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id = $1 AND status = 'failed'`, authorIssue).Scan(&failedRun)
	issue, err := testHandler.Queries.GetIssue(context.Background(), parseUUID(authorIssue))
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("the count cannot be written")
	failing := func(context.Context, *db.Queries) error { return boom }
	_, err = testHandler.TaskService.RerouteFailedIssueRun(context.Background(), issue, parseUUID(fx.agentID), parseUUID(healthyID), parseUUID(failedRun), "in_progress", failing)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the receipt error", err)
	}
	if got := issueAssignee(t, authorIssue); got != fx.agentID {
		t.Fatalf("the failed-run move survived a failed receipt: assignee %s", got)
	}
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, authorIssue, healthyID).Scan(&queued)
	if queued != 0 {
		t.Fatalf("the healthy agent holds %d runs on the issue after a rolled-back move", queued)
	}

	// The queued path rolls back the same way.
	queuedRun := dbfx.Task(t, fx.agentID, testutil.Cols{"runtime_id": handlerTestRuntimeID(t), "issue_id": authorIssue, "status": "queued"})
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'cancelled' WHERE issue_id = $1 AND status = 'failed'`, authorIssue)
	_, err = testHandler.TaskService.ReassignQueuedIssueTaskAtStep(context.Background(), issue, parseUUID(queuedRun), parseUUID(healthyID),
		service.TaskCancellationActor{Type: "system", Name: "Incident response"}, "in_progress", failing)
	if !errors.Is(err, boom) {
		t.Fatalf("queued move err = %v, want the receipt error", err)
	}
	var status string
	dbfx.QueryRow(t, `SELECT status FROM agent_task_queue WHERE id = $1`, queuedRun).Scan(&status)
	if status != "queued" || issueAssignee(t, authorIssue) != fx.agentID {
		t.Fatalf("the queued move survived a failed receipt: run %q, assignee %s", status, issueAssignee(t, authorIssue))
	}
}

// Every committed move is counted on the incident by the move itself.
func TestSweepIncidentsCountsEachMoveInItsOwnTransaction(t *testing.T) {
	_, _, _, _ = incidentRerouteFixture(t)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var moved int
	dbfx.QueryRow(t, `SELECT COALESCE((metadata ->> 'incident_moved')::int, 0) FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&moved)
	if moved != 1 {
		t.Fatalf("incident_moved = %d, want 1", moved)
	}
}

// An incident whose DM write failed after it opened still owes the DM when its quiet window passes. The first
// sweep after the window sends the DM, once, before the incident closes.
func TestSweepIncidentsSendsTheOwedDMBeforeClosing(t *testing.T) {
	fx, _, _, _ := incidentRerouteFixture(t)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Undo the DM as if its write had failed: the incident is open, the DM is owed, and none was sent.
	dbfx.Exec(t, `DELETE FROM chat_message WHERE chat_session_id IN (SELECT id FROM chat_session WHERE workspace_id = $1 AND creator_id = $2)`, testWorkspaceID, fx.notifyUserID)
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || '{"incident_dm_due":"1"}'::jsonb WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET completed_at = now() - interval '2 hours' WHERE status = 'failed' AND issue_id IN (SELECT id FROM issue WHERE workspace_id = $1 AND title LIKE 'incident victim %')`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || jsonb_build_object('incident_last_failure_at', to_char(now() - interval '2 hours', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, due string
	dbfx.QueryRow(t, `SELECT status, COALESCE(metadata ->> 'incident_dm_due', '') FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&status, &due)
	if status != "done" || due != "" {
		t.Fatalf("incident status %q, dm_due %q: the owed DM was not settled before the close", status, due)
	}
	if _, dms := fx.incidentCounts(t); dms != 1 {
		t.Fatalf("%d DMs after the close, want the one owed DM", dms)
	}
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, dms := fx.incidentCounts(t); dms != 1 {
		t.Fatalf("%d DMs after a further sweep, want still 1", dms)
	}
}

// With no DM to send into, the owed DM is held on the incident as text, so closing loses nothing, and the first
// sweep after a DM exists delivers it once.
func TestSweepIncidentsHoldsTheOwedDMThroughTheClose(t *testing.T) {
	fx := incidentSweepFixtureDM(t, "act", false)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	dbfx.Exec(t, `UPDATE issue SET metadata = (metadata - 'incident_dm_text') || '{"incident_dm_due":"1"}'::jsonb WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET completed_at = now() - interval '2 hours' WHERE status = 'failed' AND issue_id IN (SELECT id FROM issue WHERE workspace_id = $1 AND title LIKE 'incident victim %')`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE issue SET metadata = metadata || jsonb_build_object('incident_last_failure_at', to_char(now() - interval '2 hours', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, held string
	dbfx.QueryRow(t, `SELECT status, COALESCE(metadata ->> 'incident_dm_text', '') FROM issue WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID).Scan(&status, &held)
	if status != "done" || !strings.Contains(held, "concurrency_limit") {
		t.Fatalf("incident status %q, held DM %q: the owed DM must be held before the close", status, held)
	}
	fx.seedIncidentDM(t)
	for sweep := 0; sweep < 2; sweep++ {
		if err := testHandler.SweepIncidents(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, dms := fx.incidentCounts(t); dms != 1 {
		t.Fatalf("%d DMs, want the held DM delivered once", dms)
	}
}

// A run that failed before the daemon reported its launch has no applied model, but the claim recorded the model it
// handed the daemon. After a verified recovery on that provider and model, the close retries it once.
func TestSweepIncidentsRetriesAPreLaunchFailureAfterRecovery(t *testing.T) {
	fx, authorIssue, reviewIssue, _ := closeRerouteIncident(t, closeOpts{successModel: failedRunModel, claimedOnly: true})
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, fx.agentID).Scan(&queued)
	if queued != 1 {
		t.Fatalf("the pre-launch failure has %d queued runs after close, want exactly the one retry", queued)
	}
	// The native retry on the review issue is kept, and a second sweep retries nothing more.
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND status = 'queued'`, reviewIssue).Scan(&queued)
	if queued != 1 {
		t.Fatalf("the review issue has %d queued runs, want only the native retry", queued)
	}
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, fx.agentID).Scan(&queued)
	if queued != 1 {
		t.Fatalf("a second sweep left %d queued runs on the pre-launch issue, want 1", queued)
	}
	if report := closingReport(t); !strings.Contains(report, "Retried: 1.") {
		t.Fatalf("close comment must count the retry:\n%s", report)
	}
}

// The claimed model names the lane, so another model's success still releases nothing.
func TestSweepIncidentsPreLaunchFailureNeedsTheSameModel(t *testing.T) {
	fx, authorIssue, _, _ := closeRerouteIncident(t, closeOpts{successModel: "some-other-model", claimedOnly: true})
	var queued int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, authorIssue, fx.agentID).Scan(&queued)
	if queued != 0 {
		t.Fatalf("a success on another model released a pre-launch failure: %d queued runs", queued)
	}
	if report := closingReport(t); !strings.Contains(report, incident.SkipUnrecovered) {
		t.Fatalf("close comment must name the missing recovery:\n%s", report)
	}
}

// The first response failed after the incident opened, so no wait was recorded. When the quiet window passes, the
// owed DM still counts the work that stays on the affected agents (here the author issue and the review).
func TestSweepIncidentsOwedDMCountsStayingWorkAtClose(t *testing.T) {
	fx, healthyID, _, _ := incidentRerouteFixture(t)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, healthyID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Undo the first response: no DM, the DM owed again, and no record of any wait.
	dbfx.Exec(t, `DELETE FROM chat_message WHERE chat_session_id IN (SELECT id FROM chat_session WHERE workspace_id = $1 AND creator_id = $2)`, testWorkspaceID, fx.notifyUserID)
	dbfx.Exec(t, `UPDATE issue SET metadata = (metadata - 'incident_waiting') || '{"incident_dm_due":"1"}'::jsonb WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE agent_task_queue SET completed_at = now() - interval '2 hours' WHERE status = 'failed' AND issue_id IN (SELECT id FROM issue WHERE workspace_id = $1 AND title LIKE 'incident victim %')`, testWorkspaceID)
	dbfx.Exec(t, `UPDATE issue SET created_at = now() - interval '3 hours',
		metadata = metadata || jsonb_build_object('incident_last_failure_at', to_char(now() - interval '2 hours', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
		WHERE workspace_id = $1 AND metadata ->> 'incident_class' = 'concurrency_limit'`, testWorkspaceID)
	if err := testHandler.SweepIncidents(context.Background()); err != nil {
		t.Fatal(err)
	}
	var dm string
	dbfx.QueryRow(t, `SELECT m.content FROM chat_message m JOIN chat_session s ON s.id = m.chat_session_id
		WHERE s.workspace_id = $1 AND s.creator_id = $2 AND m.sent_via = 'system'`, testWorkspaceID, fx.notifyUserID).Scan(&dm)
	if !strings.Contains(dm, "Waiting in place (reviews are never moved or self-reviewed): 2 issues") {
		t.Fatalf("the owed DM does not count the work that stays:\n%s", dm)
	}
}

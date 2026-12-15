package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type providerFailureProbeStub struct {
	evidence ProviderFailureProbeEvidence
	err      error
	calls    int
}

func (p *providerFailureProbeStub) Probe(context.Context) (ProviderFailureProbeEvidence, error) {
	p.calls++
	return p.evidence, p.err
}

func TestHTTPProviderFailureProbeUsesUnauthenticatedModelsEndpoint(t *testing.T) {
	var method, requestPath, authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, requestPath, authorization = r.Method, r.URL.Path, r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	probe, err := NewHTTPProviderFailureProbe(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := probe.Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet || requestPath != "/v1/models" || authorization != "" {
		t.Fatalf("request = %s %s authorization=%q", method, requestPath, authorization)
	}
	if evidence.StatusCode != http.StatusUnauthorized || evidence.CheckedAt.IsZero() {
		t.Fatalf("probe evidence = %+v", evidence)
	}
}

func TestHTTPProviderFailureProbeDoesNotFollowRedirects(t *testing.T) {
	var redirected bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			http.Redirect(w, r, "/redirected", http.StatusFound)
			return
		}
		redirected = true
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	probe, err := NewHTTPProviderFailureProbe(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := probe.Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if evidence.StatusCode != http.StatusFound || redirected {
		t.Fatalf("probe followed redirect: evidence=%+v redirected=%t", evidence, redirected)
	}
}

func TestNewHTTPProviderFailureProbeRejectsUnsafeBaseURLs(t *testing.T) {
	for _, baseURL := range []string{
		"ftp://gateway.example",
		"https://user:secret@gateway.example",
		"https://gateway.example/v1?token=secret",
		"https://gateway.example/api",
	} {
		t.Run(baseURL, func(t *testing.T) {
			if _, err := NewHTTPProviderFailureProbe(baseURL); err == nil {
				t.Fatal("expected invalid provider recovery URL")
			}
		})
	}
}

func seedProviderFailureWakeupTask(t *testing.T, f principalFixture, wakeupID pgtype.UUID, headSHA, completedAt string) string {
	t.Helper()
	agentID := f.privateAgentOwnedBy(t, f.UserID, "provider-recovery")
	payload, err := json.Marshal(map[string]string{"wakeup_id": util.UUIDToString(wakeupID), "head_sha": headSHA})
	if err != nil {
		t.Fatal(err)
	}
	taskID := f.Task(t, agentID, testutil.Cols{
		"runtime_id":     testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
		"status":         "failed",
		"failure_reason": "agent_error.provider_server_error",
		"completed_at":   testutil.Raw(completedAt),
		"context":        testutil.Raw(fmt.Sprintf("'%s'::jsonb", payload)),
	})
	f.Cleanup(t, "DELETE FROM provider_failure_recovery WHERE failed_task_id=$1", taskID)
	return taskID
}

func TestProviderFailureRecoveryRequiresCooldownAndFresh401(t *testing.T) {
	f, _ := newPrincipalFixture(t)
	wakeupID := dbid.NewV7()
	taskID := seedProviderFailureWakeupTask(t, f, wakeupID, "head-a", "now() - interval '59 minutes'")
	probe := &providerFailureProbeStub{evidence: ProviderFailureProbeEvidence{CheckedAt: time.Now().UTC(), StatusCode: http.StatusOK}}
	service := &TaskService{Queries: f.q, ProviderFailureProbe: probe}
	scope := providerFailureRecoveryScope{Kind: "issue_wakeup", TriggerID: wakeupID, ConditionKey: "head-a"}

	attempt, err := service.prepareProviderFailureRecovery(context.Background(), f.q, scope)
	if err != nil {
		t.Fatal(err)
	}
	if attempt == nil || !strings.Contains(attempt.SkipReason, "60-minute cooldown") || probe.calls != 0 {
		t.Fatalf("within-cooldown decision = %+v; probe calls=%d", attempt, probe.calls)
	}

	f.Exec(t, "UPDATE agent_task_queue SET completed_at=now()-interval '61 minutes' WHERE id=$1", taskID)
	attempt, err = service.prepareProviderFailureRecovery(context.Background(), f.q, scope)
	if err != nil {
		t.Fatal(err)
	}
	if attempt == nil || attempt.SkipReason == "" || attempt.ProbeStatus != http.StatusOK || probe.calls != 1 {
		t.Fatalf("unchanged condition decision = %+v; probe calls=%d", attempt, probe.calls)
	}

	probe.evidence.StatusCode = http.StatusUnauthorized
	probe.evidence.CheckedAt = time.Now().UTC()
	attempt, err = service.prepareProviderFailureRecovery(context.Background(), f.q, scope)
	if err != nil {
		t.Fatal(err)
	}
	if attempt == nil || attempt.FailedTaskID.String() != taskID || attempt.SkipReason != "" || probe.calls != 2 {
		t.Fatalf("recovered condition decision = %+v; probe calls=%d", attempt, probe.calls)
	}
}

func TestProviderFailureRecoveryIsScopedAndReservedOnceConcurrently(t *testing.T) {
	f, _ := newPrincipalFixture(t)
	wakeupID := dbid.NewV7()
	taskID := seedProviderFailureWakeupTask(t, f, wakeupID, "head-a", "now()-interval '61 minutes'")
	probe := &providerFailureProbeStub{evidence: ProviderFailureProbeEvidence{CheckedAt: time.Now().UTC(), StatusCode: http.StatusUnauthorized}}
	service := &TaskService{Queries: f.q, ProviderFailureProbe: probe}
	scope := providerFailureRecoveryScope{Kind: "issue_wakeup", TriggerID: wakeupID, ConditionKey: "head-a"}
	ctx := context.Background()

	snapshot, err := loadLatestProviderFailure(ctx, f.q, scope)
	if err != nil || snapshot == nil || util.UUIDToString(snapshot.ID) != taskID {
		t.Fatalf("matching trigger snapshot = %+v, err=%v", snapshot, err)
	}
	otherTrigger := providerFailureRecoveryScope{Kind: "issue_wakeup", TriggerID: dbid.NewV7(), ConditionKey: "head-a"}
	if other, err := loadLatestProviderFailure(ctx, f.q, otherTrigger); err != nil || other != nil {
		t.Fatalf("different trigger snapshot = %+v, err=%v", other, err)
	}
	otherHead := providerFailureRecoveryScope{Kind: "issue_wakeup", TriggerID: wakeupID, ConditionKey: "head-b"}
	if other, err := loadLatestProviderFailure(ctx, f.q, otherHead); err != nil || other != nil {
		t.Fatalf("different head snapshot = %+v, err=%v", other, err)
	}
	attempt, err := service.prepareProviderFailureRecovery(ctx, f.q, scope)
	if err != nil || attempt == nil || attempt.SkipReason != "" {
		t.Fatalf("eligible attempt = %+v, err=%v", attempt, err)
	}

	start := make(chan struct{})
	results := make(chan bool, 2)
	errors := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func(recoveryTaskID pgtype.UUID) {
			defer workers.Done()
			<-start
			reserved, reserveErr := service.reserveProviderFailureRecovery(ctx, f.q, attempt, pgtype.UUID{}, recoveryTaskID)
			results <- reserved
			errors <- reserveErr
		}(dbid.NewV7())
	}
	close(start)
	workers.Wait()
	close(results)
	close(errors)
	winners := 0
	for reserved := range results {
		if reserved {
			winners++
		}
	}
	for reserveErr := range errors {
		if reserveErr != nil {
			t.Fatal(reserveErr)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent reservations = %d, want exactly one", winners)
	}
}

func TestAutopilotScheduleReusesEquivalentActiveRun(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	agentID := f.privateAgentOwnedBy(t, ownerID, "active-schedule")
	autopilotID, triggerID := f.autopilotWithTrigger(t, agentID, ownerID, ownerID)
	ap, err := f.q.GetAutopilot(context.Background(), util.MustParseUUID(autopilotID))
	if err != nil {
		t.Fatal(err)
	}
	plannedAt := time.Now().UTC().Truncate(time.Second)

	first, err := f.svc.DispatchAutopilotForPlan(context.Background(), ap, util.MustParseUUID(triggerID), "schedule", nil, plannedAt)
	if err != nil {
		t.Fatal(err)
	}
	secondPlannedAt := plannedAt.Add(5 * time.Minute)
	second, err := f.svc.DispatchAutopilotForPlan(context.Background(), ap, util.MustParseUUID(triggerID), "schedule", nil, secondPlannedAt)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID {
		t.Fatalf("second occurrence reused run %s", util.UUIDToString(first.ID))
	}
	if second.Status != "skipped" || !second.ReasonCode.Valid || second.ReasonCode.String != string(dispatch.ReasonAlreadyActive) {
		t.Fatalf("second occurrence = %+v, want a distinct already-active skip", second)
	}
	if !second.PlannedAt.Valid || !second.PlannedAt.Time.Equal(secondPlannedAt) {
		t.Fatalf("second occurrence planned_at = %+v, want %s", second.PlannedAt, secondPlannedAt)
	}
	var runs int
	if err := f.Pool.QueryRow(context.Background(), "SELECT count(*) FROM autopilot_run WHERE trigger_id=$1", triggerID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Fatalf("scheduled runs = %d, want a row for each of 2 occurrences", runs)
	}
}

func TestProviderFailureOwnerNoticeIsIdempotent(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	wakeupID := dbid.NewV7()
	failedTaskID := seedProviderFailureWakeupTask(t, f, wakeupID, "head-a", "now()-interval '90 minutes'")
	recoveryTaskID := seedProviderFailureWakeupTask(t, f, wakeupID, "head-a", "now()-interval '1 minute'")
	if _, err := f.q.RecordProviderFailureRecovery(context.Background(), db.RecordProviderFailureRecoveryParams{
		FailedTaskID:     parseTestUUID(t, failedTaskID),
		TriggerKind:      "issue_wakeup",
		TriggerID:        wakeupID,
		ConditionKey:     "head-a",
		FailedAt:         pgtype.Timestamptz{Time: time.Now().UTC().Add(-90 * time.Minute), Valid: true},
		ProbeAt:          pgtype.Timestamptz{Time: time.Now().UTC().Add(-30 * time.Minute), Valid: true},
		ProbeStatus:      pgtype.Int4{Int32: http.StatusUnauthorized, Valid: true},
		ChangedCondition: providerFailureChangedState,
		RecoveryTaskID:   parseTestUUID(t, recoveryTaskID),
	}); err != nil {
		t.Fatal(err)
	}
	attempt, err := f.svc.TaskSvc.prepareProviderFailureRecovery(context.Background(), f.q, providerFailureRecoveryScope{
		Kind: "issue_wakeup", TriggerID: wakeupID, ConditionKey: "head-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempt == nil || !attempt.ReturnOwner || !strings.Contains(attempt.SkipReason, "new external condition") {
		t.Fatalf("failed recovery decision = %+v, want owner return without a new condition", attempt)
	}
	inboxEvents := 0
	f.svc.TaskSvc.Bus.Subscribe(protocol.EventInboxNew, func(events.Event) { inboxEvents++ })
	workspaceID := parseTestUUID(t, f.WorkspaceID)
	ownerIDValue := parseTestUUID(t, ownerID)
	for range 2 {
		f.svc.TaskSvc.notifyProviderFailureOwner(context.Background(), f.q, attempt, workspaceID, ownerIDValue, pgtype.UUID{})
	}
	var recipientID, noticeType, severity, title, body string
	if err := f.Pool.QueryRow(context.Background(), `SELECT recipient_id::text,type,severity,title,body FROM inbox_item WHERE id=$1`, recoveryTaskID).Scan(&recipientID, &noticeType, &severity, &title, &body); err != nil {
		t.Fatal(err)
	}
	if recipientID != ownerID || noticeType != "provider_failure_recovery_blocked" || severity != "action_required" || title == "" || !strings.Contains(body, "until its condition changes") {
		t.Fatalf("owner notice recipient=%s type=%s severity=%s title=%q body=%q", recipientID, noticeType, severity, title, body)
	}
	if inboxEvents != 1 {
		t.Fatalf("inbox events = %d, want exactly 1", inboxEvents)
	}
}

func TestAutopilotScheduleReservesOneRecoveryRun(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	agentID := f.privateAgentOwnedBy(t, ownerID, "recovery-schedule")
	autopilotID, triggerID := f.autopilotWithTrigger(t, agentID, ownerID, ownerID)
	failedRun, err := f.q.CreateAutopilotRun(context.Background(), db.CreateAutopilotRunParams{
		ID: dbid.NewV7(), AutopilotID: parseTestUUID(t, autopilotID), TriggerID: parseTestUUID(t, triggerID),
		Source: "schedule", Status: "running", TriggerPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Cleanup(t, "DELETE FROM autopilot_run WHERE id=$1", util.UUIDToString(failedRun.ID))
	failedTaskID := f.Task(t, agentID, testutil.Cols{
		"runtime_id":       testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
		"autopilot_run_id": util.UUIDToString(failedRun.ID),
		"status":           "failed",
		"failure_reason":   "agent_error.provider_server_error",
		"completed_at":     testutil.Raw("now()-interval '61 minutes'"),
	})
	f.Cleanup(t, "DELETE FROM provider_failure_recovery WHERE failed_task_id=$1", failedTaskID)
	f.Exec(t, "UPDATE autopilot_run SET status='failed',completed_at=now() WHERE id=$1", util.UUIDToString(failedRun.ID))
	probe := &providerFailureProbeStub{evidence: ProviderFailureProbeEvidence{CheckedAt: time.Now().UTC(), StatusCode: http.StatusUnauthorized}}
	f.svc.TaskSvc.ProviderFailureProbe = probe

	recoveryRun := f.dispatch(t, autopilotID, triggerID)
	if recoveryRun.Status != "running" || !recoveryRun.TaskID.Valid || probe.calls != 1 {
		t.Fatalf("recovery run = %+v; probe calls=%d", recoveryRun, probe.calls)
	}
	var recordedFailedTask, recordedRecoveryRun string
	var probeStatus int32
	if err := f.Pool.QueryRow(context.Background(), `SELECT failed_task_id,recovery_run_id,probe_status
		FROM provider_failure_recovery WHERE failed_task_id=$1`, failedTaskID).Scan(&recordedFailedTask, &recordedRecoveryRun, &probeStatus); err != nil {
		t.Fatal(err)
	}
	if recordedFailedTask != failedTaskID || recordedRecoveryRun != util.UUIDToString(recoveryRun.ID) || probeStatus != http.StatusUnauthorized {
		t.Fatalf("recovery receipt failed=%s run=%s status=%d", recordedFailedTask, recordedRecoveryRun, probeStatus)
	}
}

func TestRecurringIssueWakeupSkipsDuringCooldownAndRecoversOnce(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		failedAt    string
		probeStatus int
		wantTasks   int
		wantProbe   int
	}{
		{name: "cooldown skip", failedAt: "now()-interval '59 minutes'", probeStatus: http.StatusUnauthorized, wantTasks: 0, wantProbe: 0},
		{name: "fresh recovery", failedAt: "now()-interval '61 minutes'", probeStatus: http.StatusUnauthorized, wantTasks: 1, wantProbe: 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f, service, issueID, agentID := wakeFixture(t)
			wakeup := wakeCreate(t, f, service, issueID, WakeupInput{
				AgentID: agentID, Kind: "every", Mode: "continuous", IntervalSeconds: 3600, Instruction: "Check current status",
			})
			failedTaskID := seedProviderFailureWakeupTask(t, f, wakeup.ID, "", testCase.failedAt)
			probe := &providerFailureProbeStub{evidence: ProviderFailureProbeEvidence{CheckedAt: time.Now().UTC(), StatusCode: testCase.probeStatus}}
			service.Tasks.ProviderFailureProbe = probe
			f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id=$1", wakeup.ID)
			wakeup, err := f.q.GetIssueWakeup(context.Background(), db.GetIssueWakeupParams{ID: wakeup.ID, WorkspaceID: wakeup.WorkspaceID})
			if err != nil {
				t.Fatal(err)
			}
			if err := service.dispatch(context.Background(), wakeup); err != nil {
				t.Fatal(err)
			}
			wakeup, err = f.q.GetIssueWakeup(context.Background(), db.GetIssueWakeupParams{ID: wakeup.ID, WorkspaceID: wakeup.WorkspaceID})
			if err != nil {
				t.Fatal(err)
			}
			var taskCount int
			if err := f.Pool.QueryRow(context.Background(), `SELECT count(*) FROM agent_task_queue
				WHERE issue_id=$1 AND context->>'wakeup_id'=$2`, issueID, util.UUIDToString(wakeup.ID)).Scan(&taskCount); err != nil {
				t.Fatal(err)
			}
			if taskCount != testCase.wantTasks || probe.calls != testCase.wantProbe {
				t.Fatalf("tasks=%d probe calls=%d, want tasks=%d calls=%d", taskCount, probe.calls, testCase.wantTasks, testCase.wantProbe)
			}
			if testCase.wantTasks == 0 {
				var activityCount int
				if err := f.Pool.QueryRow(context.Background(), "SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='wakeup_skipped'", issueID).Scan(&activityCount); err != nil {
					t.Fatal(err)
				}
				if activityCount != 1 || !wakeup.LastError.Valid || !strings.Contains(wakeup.LastError.String, "provider_failure_cooldown") {
					t.Fatalf("skip not visible: activities=%d last_error=%+v", activityCount, wakeup.LastError)
				}
				return
			}
			var recordedFailedTask, recordedRecoveryTask string
			var probeAt pgtype.Timestamptz
			var probeStatus int32
			if err := f.Pool.QueryRow(context.Background(), `SELECT failed_task_id,recovery_task_id,probe_at,probe_status
				FROM provider_failure_recovery WHERE failed_task_id=$1`, failedTaskID).Scan(&recordedFailedTask, &recordedRecoveryTask, &probeAt, &probeStatus); err != nil {
				t.Fatal(err)
			}
			if recordedFailedTask != failedTaskID || !probeAt.Valid || probeStatus != http.StatusUnauthorized || recordedRecoveryTask == "" {
				t.Fatalf("recovery receipt failed=%s task=%s probe_at=%+v status=%d", recordedFailedTask, recordedRecoveryTask, probeAt, probeStatus)
			}
		})
	}
}

func TestRecurringIssueWakeupDispatchUsesOneConnection(t *testing.T) {
	f, service, issueID, agentID := wakeFixture(t)
	wakeup := wakeCreate(t, f, service, issueID, WakeupInput{
		AgentID: agentID, Kind: "every", Mode: "continuous", IntervalSeconds: 3600, Instruction: "Check current status",
	})
	f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id=$1", wakeup.ID)
	wakeup, err := f.q.GetIssueWakeup(context.Background(), db.GetIssueWakeupParams{ID: wakeup.ID, WorkspaceID: wakeup.WorkspaceID})
	if err != nil {
		t.Fatal(err)
	}
	config := f.Pool.Config().Copy()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	originalQueries, originalTxStarter := service.Tasks.Queries, service.Tasks.TxStarter
	service.Tasks.Queries, service.Tasks.TxStarter = db.New(pool), pool
	t.Cleanup(func() {
		service.Tasks.Queries, service.Tasks.TxStarter = originalQueries, originalTxStarter
	})
	if err := service.dispatch(context.Background(), wakeup); err != nil {
		t.Fatalf("dispatch on a one-connection pool: %v", err)
	}
	var taskCount int
	if err := f.Pool.QueryRow(context.Background(), "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND context->>'wakeup_id'=$2", issueID, util.UUIDToString(wakeup.ID)).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if taskCount != 1 {
		t.Fatalf("wakeup tasks = %d, want 1", taskCount)
	}
}

func TestScheduledAutopilotFailureLookupFindsIssueTasks(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	agentID := f.privateAgentOwnedBy(t, ownerID, "issue-schedule")
	autopilotID, triggerID := f.autopilotWithTrigger(t, agentID, ownerID, ownerID)
	run, err := f.q.CreateAutopilotRun(context.Background(), db.CreateAutopilotRunParams{
		ID: dbid.NewV7(), AutopilotID: parseTestUUID(t, autopilotID), TriggerID: parseTestUUID(t, triggerID),
		Source: "schedule", Status: "issue_created", TriggerPayload: []byte(`{"head_sha":"head-a"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Cleanup(t, "DELETE FROM autopilot_run WHERE id=$1", util.UUIDToString(run.ID))
	issueID := f.Issue(t, "Scheduled issue")
	if _, err := f.q.UpdateAutopilotRunIssueCreated(context.Background(), db.UpdateAutopilotRunIssueCreatedParams{
		ID: run.ID, IssueID: parseTestUUID(t, issueID),
	}); err != nil {
		t.Fatal(err)
	}
	taskID := f.Task(t, agentID, testutil.Cols{
		"issue_id":       issueID,
		"runtime_id":     testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
		"status":         "failed",
		"failure_reason": "agent_error.provider_server_error",
		"completed_at":   testutil.Raw("now()-interval '61 minutes'"),
	})
	row, err := f.q.FindLatestScheduledAutopilotTaskForTrigger(context.Background(), db.FindLatestScheduledAutopilotTaskForTriggerParams{
		TriggerID: parseTestUUID(t, triggerID), ConditionKey: "head-a",
	})
	if err != nil || util.UUIDToString(row.ID) != taskID || row.FailureReason.String != "agent_error.provider_server_error" {
		t.Fatalf("issue-task failure lookup = %+v, err=%v", row, err)
	}
	for _, scope := range []db.FindLatestScheduledAutopilotTaskForTriggerParams{
		{TriggerID: parseTestUUID(t, triggerID), ConditionKey: "head-b"},
		{TriggerID: dbid.NewV7(), ConditionKey: "head-a"},
	} {
		if _, err := f.q.FindLatestScheduledAutopilotTaskForTrigger(context.Background(), scope); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("unrelated scheduled trigger/head lookup err=%v, want no rows", err)
		}
	}
}

func TestScheduledCreateIssueAutopilotIgnoresLaterCommentAndRerunTasks(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	leaderID := f.privateAgentOwnedBy(t, ownerID, "brief-leader")
	delegateID := f.privateAgentOwnedBy(t, ownerID, "brief-delegate")
	autopilotID := f.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    f.WorkspaceID,
		"title":           "evening-brief",
		"assignee_type":   "agent",
		"assignee_id":     leaderID,
		"status":          "active",
		"execution_mode":  "create_issue",
		"created_by_type": "member",
		"created_by_id":   ownerID,
	})
	triggerID := f.trigger(t, autopilotID, "member", ownerID)

	firstRun := f.dispatch(t, autopilotID, triggerID)
	if firstRun.Status != "issue_created" || !firstRun.IssueID.Valid {
		t.Fatalf("first dispatch = %+v, want issue_created with issue_id", firstRun)
	}
	firstIssueID := util.UUIDToString(firstRun.IssueID)
	var initialTaskID string
	if err := f.Pool.QueryRow(context.Background(), `SELECT id::text FROM agent_task_queue WHERE issue_id=$1`, firstIssueID).Scan(&initialTaskID); err != nil {
		t.Fatal(err)
	}
	f.Exec(t, `UPDATE agent_task_queue SET status='completed', completed_at=now()-interval '2 hours' WHERE id=$1`, initialTaskID)
	f.Exec(t, `UPDATE autopilot_run SET status='completed', completed_at=now()-interval '2 hours' WHERE id=$1`, util.UUIDToString(firstRun.ID))

	commentID := f.Insert(t, "comment", testutil.Cols{
		"issue_id":     firstIssueID,
		"workspace_id": f.WorkspaceID,
		"author_type":  "member",
		"author_id":    ownerID,
		"content":      "delegated follow-up",
	})
	f.Task(t, delegateID, testutil.Cols{
		"issue_id":               firstIssueID,
		"runtime_id":             testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + delegateID + "')"),
		"trigger_comment_id":     commentID,
		"delegated_from_task_id": initialTaskID,
		"status":                 "failed",
		"failure_reason":         "agent_error.provider_server_error",
		"completed_at":           testutil.Raw("now()-interval '90 minutes'"),
	})
	f.Task(t, leaderID, testutil.Cols{
		"issue_id":           firstIssueID,
		"runtime_id":         testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + leaderID + "')"),
		"trigger_comment_id": commentID,
		"status":             "failed",
		"failure_reason":     "agent_error.provider_server_error",
		"completed_at":       testutil.Raw("now()-interval '85 minutes'"),
	})
	f.Task(t, leaderID, testutil.Cols{
		"issue_id":          firstIssueID,
		"runtime_id":        testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + leaderID + "')"),
		"rerun_of_task_id":  initialTaskID,
		"originator_source": "direct_human",
		"status":            "failed",
		"failure_reason":    "agent_error.provider_server_error",
		"completed_at":      testutil.Raw("now()-interval '80 minutes'"),
	})
	f.Task(t, leaderID, testutil.Cols{
		"issue_id":       firstIssueID,
		"runtime_id":     testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + leaderID + "')"),
		"status":         "failed",
		"failure_reason": "agent_error.provider_server_error",
		"created_at":     testutil.Raw("now()-interval '75 minutes'"),
		"completed_at":   testutil.Raw("now()-interval '70 minutes'"),
	})

	row, err := f.q.FindLatestScheduledAutopilotTaskForTrigger(context.Background(), db.FindLatestScheduledAutopilotTaskForTriggerParams{
		TriggerID: parseTestUUID(t, triggerID), ConditionKey: "",
	})
	if err != nil {
		t.Fatalf("FindLatestScheduledAutopilotTaskForTrigger: %v", err)
	}
	if util.UUIDToString(row.ID) != initialTaskID || row.Status != "completed" {
		t.Fatalf("latest scheduled task = %+v, want completed initial task %s", row, initialTaskID)
	}

	f.Exec(t, `UPDATE issue SET title='prior evening brief' WHERE id=$1`, firstIssueID)
	secondRun := f.dispatch(t, autopilotID, triggerID)
	if secondRun.Status != "issue_created" || !secondRun.IssueID.Valid {
		t.Fatalf("second dispatch = %+v, want issue_created (not skipped by unrelated comment/rerun failure)", secondRun)
	}
	secondIssueID := util.UUIDToString(secondRun.IssueID)
	var secondInitialTaskID string
	if err := f.Pool.QueryRow(context.Background(), `SELECT id::text FROM agent_task_queue WHERE issue_id=$1`, secondIssueID).Scan(&secondInitialTaskID); err != nil {
		t.Fatal(err)
	}
	f.Exec(t, `UPDATE agent_task_queue SET status='failed', failure_reason='agent_error.provider_server_error', completed_at=now()-interval '30 minutes' WHERE id=$1`, secondInitialTaskID)
	f.Exec(t, `UPDATE autopilot_run SET status='failed', completed_at=now()-interval '30 minutes' WHERE id=$1`, util.UUIDToString(secondRun.ID))
	secondCommentID := f.Insert(t, "comment", testutil.Cols{
		"issue_id":     secondIssueID,
		"workspace_id": f.WorkspaceID,
		"author_type":  "member",
		"author_id":    ownerID,
		"content":      "comment after failed brief",
	})
	f.Task(t, delegateID, testutil.Cols{
		"issue_id":           secondIssueID,
		"runtime_id":         testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + delegateID + "')"),
		"trigger_comment_id": secondCommentID,
		"status":             "completed",
		"completed_at":       testutil.Raw("now()-interval '10 minutes'"),
	})
	row, err = f.q.FindLatestScheduledAutopilotTaskForTrigger(context.Background(), db.FindLatestScheduledAutopilotTaskForTriggerParams{
		TriggerID: parseTestUUID(t, triggerID), ConditionKey: "",
	})
	if err != nil {
		t.Fatalf("FindLatestScheduledAutopilotTaskForTrigger after failed initial task: %v", err)
	}
	if util.UUIDToString(row.ID) != secondInitialTaskID || row.Status != "failed" {
		t.Fatalf("latest scheduled task after failed run = %+v, want failed initial task %s", row, secondInitialTaskID)
	}
}

// A scheduled run's initial task belongs to the run even after the autopilot
// was reassigned: an old provider failure must not stay "latest" just because
// the later completed runs were executed by the previous assignee.
func TestScheduledAutopilotLatestTaskSurvivesAssigneeChange(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	previousAgentID := f.privateAgentOwnedBy(t, ownerID, "brief-previous")
	currentAgentID := f.privateAgentOwnedBy(t, ownerID, "brief-current")
	autopilotID := f.Insert(t, "autopilot", testutil.Cols{
		"workspace_id":    f.WorkspaceID,
		"title":           "morning-brief",
		"assignee_type":   "agent",
		"assignee_id":     currentAgentID,
		"status":          "active",
		"execution_mode":  "create_issue",
		"created_by_type": "member",
		"created_by_id":   ownerID,
	})
	triggerID := f.trigger(t, autopilotID, "member", ownerID)

	scheduledRun := func(agentID, runStatus, taskStatus, completedAgo string) string {
		t.Helper()
		run, err := f.q.CreateAutopilotRun(context.Background(), db.CreateAutopilotRunParams{
			ID: dbid.NewV7(), AutopilotID: parseTestUUID(t, autopilotID), TriggerID: parseTestUUID(t, triggerID),
			Source: "schedule", Status: "issue_created", TriggerPayload: []byte(`{}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		f.Cleanup(t, "DELETE FROM autopilot_run WHERE id=$1", util.UUIDToString(run.ID))
		issueID := f.Issue(t, "Scheduled brief")
		if _, err := f.q.UpdateAutopilotRunIssueCreated(context.Background(), db.UpdateAutopilotRunIssueCreatedParams{
			ID: run.ID, IssueID: parseTestUUID(t, issueID),
		}); err != nil {
			t.Fatal(err)
		}
		cols := testutil.Cols{
			"issue_id":     issueID,
			"runtime_id":   testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
			"status":       taskStatus,
			"completed_at": testutil.Raw("now()-interval '" + completedAgo + "'"),
		}
		if taskStatus == "failed" {
			cols["failure_reason"] = "agent_error.provider_server_error"
		}
		taskID := f.Task(t, agentID, cols)
		f.Exec(t, `UPDATE autopilot_run SET status=$2, task_id=$3 WHERE id=$1`, util.UUIDToString(run.ID), runStatus, taskID)
		return taskID
	}

	scheduledRun(currentAgentID, "failed", "failed", "9 days")
	completedTaskID := scheduledRun(previousAgentID, "completed", "completed", "1 day")

	row, err := f.q.FindLatestScheduledAutopilotTaskForTrigger(context.Background(), db.FindLatestScheduledAutopilotTaskForTriggerParams{
		TriggerID: parseTestUUID(t, triggerID), ConditionKey: "",
	})
	if err != nil {
		t.Fatalf("FindLatestScheduledAutopilotTaskForTrigger: %v", err)
	}
	if util.UUIDToString(row.ID) != completedTaskID || row.Status != "completed" {
		t.Fatalf("latest scheduled task = %+v, want the completed task %s run by the previous assignee", row, completedTaskID)
	}

	service := &TaskService{Queries: f.q}
	attempt, err := service.prepareProviderFailureRecovery(context.Background(), f.q, providerFailureRecoveryScope{
		Kind: "autopilot_schedule", TriggerID: parseTestUUID(t, triggerID), ConditionKey: "",
	})
	if err != nil || attempt != nil {
		t.Fatalf("recovery decision = %+v, err=%v, want none: a later completed run clears the old provider failure", attempt, err)
	}
}

func TestUnconfiguredHTTPProviderFailureProbeReportsNotConfigured(t *testing.T) {
	f, _ := newPrincipalFixture(t)
	wakeupID := dbid.NewV7()
	seedProviderFailureWakeupTask(t, f, wakeupID, "head-a", "now()-interval '61 minutes'")

	probe, err := NewHTTPProviderFailureProbe("")
	if err != nil {
		t.Fatal(err)
	}
	service := &TaskService{Queries: f.q}
	if probe != nil {
		service.ProviderFailureProbe = probe
	}
	attempt, err := service.prepareProviderFailureRecovery(context.Background(), f.q, providerFailureRecoveryScope{
		Kind: "issue_wakeup", TriggerID: wakeupID, ConditionKey: "head-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempt == nil || attempt.SkipReason != "cooldown expiry alone is not recovery evidence; probe is not configured" {
		t.Fatalf("unconfigured probe decision = %+v, want not-configured skip reason", attempt)
	}

	typedNilService := &TaskService{Queries: f.q, ProviderFailureProbe: probe}
	typedAttempt, err := typedNilService.prepareProviderFailureRecovery(context.Background(), f.q, providerFailureRecoveryScope{
		Kind: "issue_wakeup", TriggerID: wakeupID, ConditionKey: "head-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if typedAttempt == nil || typedAttempt.SkipReason != "cooldown expiry alone is not recovery evidence; probe is not configured" {
		t.Fatalf("typed-nil probe decision = %+v, want not-configured skip reason", typedAttempt)
	}
}

// seedAutopilotProviderFailure fails one scheduled autopilot run with a
// provider 503 (gpt-5.6-sol, provider openai) failedAgo ago. No provider_breaker
// row exists: one 503 does not create one.
func seedAutopilotProviderFailure(t *testing.T, f principalFixture, ownerID, failedAgo string) (autopilotID, triggerID, failedTaskID string) {
	t.Helper()
	agentID := f.privateAgentOwnedBy(t, ownerID, "breaker-evidence")
	f.Exec(t, "UPDATE agent SET model='gpt-5.6-sol' WHERE id=$1", agentID)
	autopilotID, triggerID = f.autopilotWithTrigger(t, agentID, ownerID, ownerID)
	failedRun, err := f.q.CreateAutopilotRun(context.Background(), db.CreateAutopilotRunParams{
		ID: dbid.NewV7(), AutopilotID: parseTestUUID(t, autopilotID), TriggerID: parseTestUUID(t, triggerID),
		Source: "schedule", Status: "running", TriggerPayload: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Cleanup(t, "DELETE FROM autopilot_run WHERE id=$1", util.UUIDToString(failedRun.ID))
	failedTaskID = f.Task(t, agentID, testutil.Cols{
		"runtime_id":       testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
		"autopilot_run_id": util.UUIDToString(failedRun.ID),
		"status":           "failed",
		"failure_reason":   "agent_error.provider_server_error",
		"completed_at":     testutil.Raw("now()-interval '" + failedAgo + "'"),
	})
	f.Cleanup(t, "DELETE FROM provider_failure_recovery WHERE failed_task_id=$1", failedTaskID)
	f.Exec(t, "UPDATE autopilot_run SET status='failed',completed_at=now() WHERE id=$1", util.UUIDToString(failedRun.ID))
	f.Exec(t, "DELETE FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'", f.WorkspaceID)
	f.Cleanup(t, "DELETE FROM provider_breaker WHERE workspace_id=$1 AND provider='openai'", f.WorkspaceID)
	return autopilotID, triggerID, failedTaskID
}

// completeOnOtherAgent completes a task of a second agent running model, through
// the real success recorder, and returns that agent's id.
func completeOnOtherAgent(t *testing.T, f principalFixture, ownerID, model string) string {
	t.Helper()
	agentID := f.privateAgentOwnedBy(t, ownerID, "breaker-evidence-other")
	f.Exec(t, "UPDATE agent SET model=$2 WHERE id=$1", agentID, model)
	taskID := f.Task(t, agentID, testutil.Cols{
		"runtime_id":   testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agentID + "')"),
		"status":       "completed",
		"completed_at": testutil.Raw("now()"),
	})
	task, err := f.q.GetAgentTask(context.Background(), parseTestUUID(t, taskID))
	if err != nil {
		t.Fatal(err)
	}
	if err := recordProviderSuccess(context.Background(), f.q, task); err != nil {
		t.Fatal(err)
	}
	return agentID
}

// CHE-4311: no probe configured, one 503, then another agent completed a task
// on the same provider (breaker closed, last_success_at after the failure): the
// next scheduled run admits.
func TestAutopilotScheduleAdmitsOnSameProviderSuccessEvidence(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, failedTaskID := seedAutopilotProviderFailure(t, f, ownerID, "61 minutes")
	completeOnOtherAgent(t, f, ownerID, "gpt-5.6-sol")

	run := f.dispatch(t, autopilotID, triggerID)
	if run.Status != "running" || !run.TaskID.Valid {
		t.Fatalf("run = status %q task valid=%v reason=%q, want admitted", run.Status, run.TaskID.Valid, run.FailureReason.String)
	}
	var recordedRun string
	if err := f.Pool.QueryRow(context.Background(), `SELECT recovery_run_id FROM provider_failure_recovery WHERE failed_task_id=$1`, failedTaskID).Scan(&recordedRun); err != nil {
		t.Fatal(err)
	}
	if recordedRun != util.UUIDToString(run.ID) {
		t.Fatalf("recovery receipt run=%s, want %s", recordedRun, util.UUIDToString(run.ID))
	}
}

func requireCooldownSkip(t *testing.T, f principalFixture, autopilotID, triggerID, why string) {
	t.Helper()
	run := f.dispatch(t, autopilotID, triggerID)
	if run.Status != "skipped" || run.ReasonCode.String != string(dispatch.ReasonProviderFailureCooldown) {
		t.Fatalf("%s: run = status %q reason=%q, want provider_failure_cooldown skip", why, run.Status, run.ReasonCode.String)
	}
}

func TestAutopilotScheduleSkipsWithoutProviderSuccessEvidence(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, _ := seedAutopilotProviderFailure(t, f, ownerID, "61 minutes")
	requireCooldownSkip(t, f, autopilotID, triggerID, "no success recorded")
}

// Success older than the failure is not recovery evidence.
func TestAutopilotScheduleSkipsWhenProviderSuccessPredatesFailure(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, _ := seedAutopilotProviderFailure(t, f, ownerID, "61 minutes")
	completeOnOtherAgent(t, f, ownerID, "gpt-5.6-sol")
	f.Exec(t, "UPDATE provider_breaker SET last_success_at=now()-interval '90 minutes' WHERE workspace_id=$1 AND provider='openai'", f.WorkspaceID)
	requireCooldownSkip(t, f, autopilotID, triggerID, "stale success")
}

// A success on another provider is not evidence, even if that agent's model is
// edited to the failed provider afterwards.
func TestAutopilotScheduleSkipsWhenSuccessAgentModelChangedToFailedProvider(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, _ := seedAutopilotProviderFailure(t, f, ownerID, "61 minutes")
	otherAgentID := completeOnOtherAgent(t, f, ownerID, "claude-sonnet-5-5")
	f.Exec(t, "UPDATE agent SET model='gpt-5.6-sol' WHERE id=$1", otherAgentID)
	requireCooldownSkip(t, f, autopilotID, triggerID, "model edited after success")
}

// An open breaker still blocks admission despite a later success.
func TestAutopilotScheduleSkipsWhenProviderBreakerOpenDespiteSuccess(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, _ := seedAutopilotProviderFailure(t, f, ownerID, "61 minutes")
	f.Exec(t, "INSERT INTO provider_breaker (workspace_id, provider, state, next_probe_at, last_success_at) VALUES ($1,'openai','open', now()+interval '5 minutes', now())", f.WorkspaceID)
	if run := f.dispatch(t, autopilotID, triggerID); run.Status != "skipped" {
		t.Fatalf("open breaker: run status %q, want skipped", run.Status)
	}
}

// CHE-10039: one 502 must not latch a scheduled trigger forever. With no probe
// (or a failing one) and no same-provider success, the guard admits one
// recovery run once the failure is older than providerFailureUnprobedRecoveryAfter.
func requireUnprobedRecovery(t *testing.T, f principalFixture, autopilotID, triggerID, failedTaskID string) *db.AutopilotRun {
	t.Helper()
	run := f.dispatch(t, autopilotID, triggerID)
	if run.Status != "running" || !run.TaskID.Valid {
		t.Fatalf("run = status %q task valid=%v reason=%q, want one recovery run", run.Status, run.TaskID.Valid, run.FailureReason.String)
	}
	var recordedRun, changed string
	if err := f.Pool.QueryRow(context.Background(), `SELECT recovery_run_id,changed_condition FROM provider_failure_recovery WHERE failed_task_id=$1`, failedTaskID).Scan(&recordedRun, &changed); err != nil {
		t.Fatal(err)
	}
	if recordedRun != util.UUIDToString(run.ID) || changed != providerFailureElapsedState {
		t.Fatalf("recovery receipt run=%s changed=%s, want run %s changed %s", recordedRun, changed, util.UUIDToString(run.ID), providerFailureElapsedState)
	}
	return run
}

func TestAutopilotScheduleRecoversOnceWhenProbeNotConfiguredAndFailureIsOld(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, failedTaskID := seedAutopilotProviderFailure(t, f, ownerID, "7 hours")
	run := requireUnprobedRecovery(t, f, autopilotID, triggerID, failedTaskID)

	// The recovery run fails the same way: the loop stops and the owner is told.
	f.Exec(t, "UPDATE agent_task_queue SET status='failed', failure_reason='agent_error.provider_server_error', completed_at=now() WHERE id=$1", util.UUIDToString(run.TaskID))
	f.Exec(t, "UPDATE autopilot_run SET status='failed', completed_at=now() WHERE id=$1", util.UUIDToString(run.ID))
	requireCooldownSkip(t, f, autopilotID, triggerID, "failed recovery run")
}

func TestAutopilotScheduleRecoversOnceWhenProbeFailsAndFailureIsOld(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, failedTaskID := seedAutopilotProviderFailure(t, f, ownerID, "7 hours")
	probe := &providerFailureProbeStub{err: errors.New("gateway unreachable")}
	f.svc.TaskSvc.ProviderFailureProbe = probe
	requireUnprobedRecovery(t, f, autopilotID, triggerID, failedTaskID)
	if probe.calls != 1 {
		t.Fatalf("probe calls = %d, want 1", probe.calls)
	}
}

// A probe that keeps answering 502 must not latch the trigger either: past the
// threshold it admits one recovery run, and a failed recovery run stops the loop.
func TestAutopilotScheduleRecoversOnceWhenProbeAnswers502AndFailureIsOld(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, failedTaskID := seedAutopilotProviderFailure(t, f, ownerID, "7 hours")
	f.svc.TaskSvc.ProviderFailureProbe = &providerFailureProbeStub{evidence: ProviderFailureProbeEvidence{CheckedAt: time.Now().UTC(), StatusCode: http.StatusBadGateway}}
	run := requireUnprobedRecovery(t, f, autopilotID, triggerID, failedTaskID)

	f.Exec(t, "UPDATE agent_task_queue SET status='failed', failure_reason='agent_error.provider_server_error', completed_at=now() WHERE id=$1", util.UUIDToString(run.TaskID))
	f.Exec(t, "UPDATE autopilot_run SET status='failed', completed_at=now() WHERE id=$1", util.UUIDToString(run.ID))
	requireCooldownSkip(t, f, autopilotID, triggerID, "failed recovery run after probe 502")
}

// Inside the threshold a probe answer without the changed condition still skips.
func TestAutopilotScheduleSkipsWhenProbeAnswers502AndFailureIsRecent(t *testing.T) {
	f, ownerID := newPrincipalFixture(t)
	autopilotID, triggerID, _ := seedAutopilotProviderFailure(t, f, ownerID, "2 hours")
	f.svc.TaskSvc.ProviderFailureProbe = &providerFailureProbeStub{evidence: ProviderFailureProbeEvidence{CheckedAt: time.Now().UTC(), StatusCode: http.StatusBadGateway}}
	requireCooldownSkip(t, f, autopilotID, triggerID, "probe 502, recent failure")
}

// CHE-12421: a gateway whose /v1/models is healthy while the provider behind it
// fails must not look recovered. ProbeProvider exercises the provider itself,
// authenticated, and only 2xx is healthy.
func TestHTTPProviderRecoveryProbeJudgesTheProviderNotTheGateway(t *testing.T) {
	var messagesStatus int
	var gotAuth, gotMethod, gotPath, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK) // the gateway is up
			return
		}
		b, _ := io.ReadAll(r.Body)
		gotAuth, gotMethod, gotPath, gotBody = r.Header.Get("Authorization"), r.Method, r.URL.Path, string(b)
		w.WriteHeader(messagesStatus)
	}))
	defer server.Close()

	plain, err := NewHTTPProviderFailureProbe(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if plain.SupportsProvider("anthropic") {
		t.Fatal("a probe with no model and token must not claim to judge anthropic")
	}
	if probe := providerScopedProbe(plain, "anthropic"); probe != nil {
		t.Fatalf("scoped probe = %v without an inference configuration", probe)
	}
	if plain.WithRecoveryInference("claude-x", "").SupportsProvider("anthropic") || plain.WithRecoveryInference("", "tok").SupportsProvider("anthropic") {
		t.Fatal("inference probe needs both a model and a token")
	}
	probe := plain.WithRecoveryInference("claude-x", "tok")
	if probe.SupportsProvider("openai") || providerScopedProbe(probe, "openai") != nil {
		t.Fatal("the inference probe judges anthropic only")
	}
	if providerScopedProbe(probe, "anthropic") == nil {
		t.Fatal("configured probe should judge anthropic")
	}

	evidence, err := probe.Probe(context.Background())
	if err != nil || evidence.StatusCode != http.StatusOK {
		t.Fatalf("gateway probe = %+v, %v", evidence, err)
	}
	for status, healthy := range map[int]bool{200: true, 401: false, 403: false, 429: false, 502: false} {
		messagesStatus = status
		e, err := probe.ProbeProvider(context.Background(), "anthropic")
		if err != nil {
			t.Fatal(err)
		}
		if got := providerProbeHealthy(e, nil); got != healthy {
			t.Fatalf("HTTP %d from the provider route: healthy = %v, want %v (gateway /v1/models stays 200)", status, got, healthy)
		}
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/messages" || gotAuth != "Bearer tok" || !strings.Contains(gotBody, `"max_tokens":1`) || !strings.Contains(gotBody, `"model":"claude-x"`) {
		t.Fatalf("inference request = %s %s auth %q body %s", gotMethod, gotPath, gotAuth, gotBody)
	}
	if _, err := probe.ProbeProvider(context.Background(), "openai"); !errors.Is(err, errProviderRecoveryProbeNotConfigured) {
		t.Fatalf("unsupported provider err = %v", err)
	}
	// The unauthenticated gateway check never carries the inference token.
	var modelsAuth string
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { modelsAuth = r.Header.Get("Authorization") }))
	defer server2.Close()
	p2, _ := NewHTTPProviderFailureProbe(server2.URL)
	if _, err := p2.WithRecoveryInference("m", "tok").Probe(context.Background()); err != nil || modelsAuth != "" {
		t.Fatalf("gateway probe auth %q err %v, want none", modelsAuth, err)
	}
}

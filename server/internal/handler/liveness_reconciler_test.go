package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/issueworkflow"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

func livenessSetting(t *testing.T, setting string) {
	t.Helper()
	var previous string
	dbfx.QueryRow(t, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1::jsonb WHERE id = $2`, previous, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('liveness_reconciler', $1::jsonb) WHERE id = $2`, setting, testWorkspaceID)
}

type livenessFixture struct{ issue, agent string }

// newLivenessFixture is an in_progress issue owned by an agent, last touched
// 30 minutes ago, with no run, wakeup or decision wait.
func newLivenessFixture(t *testing.T, mode string) livenessFixture {
	t.Helper()
	livenessSetting(t, `{"mode":"`+mode+`"}`)
	agent := createHandlerTestAgent(t, "liveness "+t.Name(), []byte("[]"))
	issue := dbfx.Issue(t, "orphan", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": agent})
	dbfx.Cleanup(t, `DELETE FROM liveness_reconcile WHERE issue_id = $1`, issue)
	f := livenessFixture{issue: issue, agent: agent}
	f.age(t, 30)
	return f
}

func (f livenessFixture) age(t *testing.T, minutes int) {
	t.Helper()
	dbfx.Exec(t, `UPDATE issue SET updated_at = now() - make_interval(mins => $1) WHERE id = $2`, minutes, f.issue)
	dbfx.Exec(t, `UPDATE liveness_reconcile SET last_reconciled_at = now() - make_interval(mins => $1) WHERE issue_id = $2`, minutes, f.issue)
}

func (f livenessFixture) sweep(t *testing.T) {
	t.Helper()
	testHandler.SweepLiveness(context.Background())
}

func (f livenessFixture) tasks(t *testing.T) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, f.issue)
}

func (f livenessFixture) status(t *testing.T) string {
	t.Helper()
	var status string
	dbfx.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, f.issue).Scan(&status)
	return status
}

func TestLivenessReconcilerActiveEnqueuesOneRunAndIsIdempotent(t *testing.T) {
	f := newLivenessFixture(t, "active")
	f.sweep(t)
	if got := f.tasks(t); got != 1 {
		t.Fatalf("tasks after first sweep = %d, want 1", got)
	}
	f.sweep(t)
	f.sweep(t)
	if got := f.tasks(t); got != 1 {
		t.Fatalf("tasks after repeated sweeps = %d, want 1 (idempotent)", got)
	}
	var owner string
	dbfx.QueryRow(t, `SELECT agent_id::text FROM agent_task_queue WHERE issue_id = $1`, f.issue).Scan(&owner)
	if owner != f.agent {
		t.Fatalf("run owner = %s, want the assignee %s", owner, f.agent)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM liveness_reconcile WHERE issue_id = $1 AND attempts = 1 AND task_id IS NOT NULL`, f.issue); got != 1 {
		t.Fatalf("reconcile row with attempts=1 and the task = %d, want 1", got)
	}
}

func TestLivenessReconcilerShadowAndOffWriteNothing(t *testing.T) {
	for _, mode := range []string{"shadow", "off"} {
		t.Run(mode, func(t *testing.T) {
			f := newLivenessFixture(t, mode)
			var before string
			snapshot := `SELECT concat_ws('|', status, revision, updated_at, metadata) FROM issue WHERE id = $1`
			dbfx.QueryRow(t, snapshot, f.issue).Scan(&before)
			f.sweep(t)
			var after string
			dbfx.QueryRow(t, snapshot, f.issue).Scan(&after)
			if f.tasks(t) != 0 || before != after || dbfx.Count(t, `SELECT count(*) FROM liveness_reconcile WHERE issue_id = $1`, f.issue) != 0 {
				t.Fatalf("%s mode wrote: tasks=%d, issue %q -> %q", mode, f.tasks(t), before, after)
			}
		})
	}
}

func TestLivenessReconcilerLeavesNonOrphansAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f livenessFixture)
	}{
		{"younger than the orphan window", func(t *testing.T, f livenessFixture) { f.age(t, 5) }},
		{"queued run", func(t *testing.T, f livenessFixture) {
			dbfx.Task(t, f.agent, testutil.Cols{"issue_id": f.issue, "status": "queued", "runtime_id": handlerTestRuntimeID(t)})
		}},
		{"running run", func(t *testing.T, f livenessFixture) {
			dbfx.Task(t, f.agent, testutil.Cols{"issue_id": f.issue, "status": "running", "runtime_id": handlerTestRuntimeID(t)})
		}},
		{"enabled wakeup", func(t *testing.T, f livenessFixture) {
			dbfx.Insert(t, "issue_wakeup", testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issue, "agent_id": f.agent,
				"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous", "event_types": testutil.Raw(`ARRAY['comment.created']`)})
		}},
		{"paused project", func(t *testing.T, f livenessFixture) {
			p := dbfx.Project(t, "paused", testutil.Cols{"status": "paused"})
			dbfx.Exec(t, `UPDATE issue SET project_id = $2 WHERE id = $1`, f.issue, p)
			f.age(t, 30)
		}},
		{"open decision request", func(t *testing.T, f livenessFixture) {
			dbfx.Cleanup(t, `DELETE FROM decision_request WHERE issue_id = $1`, f.issue)
			dbfx.Exec(t, `INSERT INTO decision_request(workspace_id,issue_id,asking_agent_id,human_user_id,chat_session_id,escalation_class,origin,status) VALUES ($1,$2,$3,$4,gen_random_uuid(),'reversible','asked','open')`, testWorkspaceID, f.issue, f.agent, testUserID)
		}},
		{"stop line", func(t *testing.T, f livenessFixture) {
			dbfx.Exec(t, `UPDATE issue SET description = $2 WHERE id = $1`, f.issue, cheeseStopPrefix+" CHE-1\nrest")
			f.age(t, 30)
		}},
		{"member assignee", func(t *testing.T, f livenessFixture) {
			dbfx.Exec(t, `UPDATE issue SET assignee_type = 'member', assignee_id = $2 WHERE id = $1`, f.issue, testUserID)
			f.age(t, 30)
		}},
		{"status outside the agent-owned set", func(t *testing.T, f livenessFixture) {
			dbfx.Exec(t, `UPDATE issue SET status = 'in_review' WHERE id = $1`, f.issue)
			f.age(t, 30)
		}},
		{"waiting on a person", func(t *testing.T, f livenessFixture) {
			dbfx.Comment(t, f.issue, "waiting for [@Reviewer](mention://member/"+testUserID+")", testutil.Cols{"author_type": "agent", "author_id": f.agent})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLivenessFixture(t, "active")
			tc.setup(t, f)
			// Backdate any run the case added, so only the exclusion under test
			// (not a fresh clock) keeps the issue out.
			dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '30 minutes' WHERE issue_id = $1`, f.issue)
			before := f.tasks(t)
			f.sweep(t)
			if got := f.tasks(t); got != before {
				t.Fatalf("tasks %d -> %d, want no run", before, got)
			}
		})
	}
}

func TestLivenessReconcilerHoldsAfterThreeReconcilesWithoutProgress(t *testing.T) {
	f := newLivenessFixture(t, "active")
	addBlockedStatus(t)
	for i := 1; i <= livenessMaxReconciles; i++ {
		f.sweep(t)
		if got := f.tasks(t); got != i {
			t.Fatalf("after reconcile %d: tasks = %d, want %d", i, got, i)
		}
		// The run ends without moving the issue, and the wait starts over.
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '30 minutes', created_at = now() - interval '31 minutes' WHERE issue_id = $1`, f.issue)
		f.age(t, 30)
	}
	if f.status(t) != "in_progress" {
		t.Fatalf("status before the cap = %q, want in_progress", f.status(t))
	}
	f.sweep(t)
	if got := f.status(t); got != "blocked" {
		t.Fatalf("status after the cap = %q, want blocked", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue WHERE id = $1 AND metadata ->> 'blocked_reason' = $2`, f.issue, livenessBlockedReason); got != 1 {
		t.Fatal("blocked_reason is not the typed liveness hold")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE 'Liveness reconciler%'`, f.issue); got != 1 {
		t.Fatalf("hold comments = %d, want 1", got)
	}
}

func TestLivenessReconcilerStatusChangeRestartsTheCount(t *testing.T) {
	f := newLivenessFixture(t, "active")
	for i := 0; i < livenessMaxReconciles; i++ {
		f.sweep(t)
		dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now() - interval '30 minutes', created_at = now() - interval '31 minutes' WHERE issue_id = $1`, f.issue)
		f.age(t, 30)
	}
	// Progress: the issue moved to another agent-owned status.
	dbfx.Exec(t, `UPDATE issue SET status = 'todo' WHERE id = $1`, f.issue)
	f.age(t, 30)
	f.sweep(t)
	if got := f.status(t); got != "todo" {
		t.Fatalf("status = %q, want todo: a status change is progress, not a hold", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM liveness_reconcile WHERE issue_id = $1 AND attempts = 1 AND status = 'todo'`, f.issue); got != 1 {
		t.Fatal("count did not restart at 1 on the new status")
	}
}

func addBlockedStatus(t *testing.T) {
	t.Helper()
	if dbfx.Count(t, `SELECT count(*) FROM issue_status WHERE workspace_id = $1 AND key = 'blocked'`, testWorkspaceID) == 0 {
		dbfx.Insert(t, "issue_status", testutil.Cols{"workspace_id": testWorkspaceID, "key": "blocked", "name": "Blocked", "category": "started", "color": "#112233"})
	}
	if err := issueworkflow.AddToDefault(context.Background(), testHandler.Queries, util.MustParseUUID(testWorkspaceID), "blocked"); err != nil {
		t.Fatal(err)
	}
}

func TestLivenessReconcilerSettingValidation(t *testing.T) {
	for _, tc := range []struct {
		patch string
		ok    bool
	}{
		{`{"mode":"off"}`, true}, {`{"mode":"shadow"}`, true}, {`{"mode":"active","orphan_minutes":10}`, true},
		{`{"orphan_minutes":1440}`, true}, {`{"mode":"on"}`, false}, {`{"orphan_minutes":0}`, false},
		{`{"orphan_minutes":1.5}`, false}, {`{"orphan_minutes":1441}`, false}, {`{"orphan_minutes":"10"}`, false},
		{`{"after":3}`, false}, {`null`, false}, {`[]`, false},
	} {
		if err := validateLivenessReconcilerPatch([]byte(tc.patch)); (err == nil) != tc.ok {
			t.Errorf("patch %s: err = %v, want ok=%v", tc.patch, err, tc.ok)
		}
	}
	for settings, want := range map[string]livenessPolicy{
		`{}`: {livenessShadow, 10},
		`{"liveness_reconciler":{"mode":"active","orphan_minutes":20}}`: {livenessActive, 20},
		`{"liveness_reconciler":{"mode":"bogus","orphan_minutes":0}}`:   {livenessShadow, 10},
		`{"liveness_reconciler":{"mode":"off"}}`:                        {livenessOff, 10},
	} {
		if got := livenessPolicyFromSettings([]byte(settings)); got != want {
			t.Errorf("settings %s: policy %+v, want %+v", settings, got, want)
		}
	}
}

func TestWorkspaceLivenessReconcilerPatchMergesOwnerOnly(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setWorkspaceSettings(t, `{"compact_prompt":"Keep SHAs."}`)
	t.Cleanup(func() { setRuntimeTestMemberRole(t, testUserID, "owner") })

	mqUpdate(t, map[string]any{"liveness_reconciler": map[string]any{"mode": "active"}}).Want(http.StatusOK)
	mqUpdate(t, map[string]any{"liveness_reconciler": map[string]any{"orphan_minutes": 15}}).Want(http.StatusOK)
	s := mqSettings(t)
	got, _ := s["liveness_reconciler"].(map[string]any)
	if got["mode"] != "active" || got["orphan_minutes"] != float64(15) || s["compact_prompt"] != "Keep SHAs." {
		t.Fatalf("settings after two patches = %v, want both fields kept and others untouched", s)
	}
	body := mqUpdate(t, map[string]any{"liveness_reconciler": map[string]any{"mode": "loud"}}).Want(http.StatusBadRequest).Body.String()
	if !strings.Contains(body, "liveness_reconciler") {
		t.Fatalf("body %q does not name liveness_reconciler", body)
	}
	mqUpdate(t, map[string]any{"settings": map[string]any{"liveness_reconciler": map[string]any{"mode": "nope"}}}).Want(http.StatusBadRequest)

	setRuntimeTestMemberRole(t, testUserID, "admin")
	mqUpdate(t, map[string]any{"liveness_reconciler": map[string]any{"mode": "off"}}).Want(http.StatusForbidden)
}

// A stranded owner is replaced by the step's handler: the issue sits on a step
// whose workflow hands to one agent, but its assignee is another (the router
// the last decision or review return left it on).
func TestLivenessReconcilerResumesTheStepHandlerNotTheStoredAssignee(t *testing.T) {
	seedTestCatalog(t)
	resetDefaultWorkflow(t)
	handler := seededReadyAgentID(t)
	f := newLivenessFixture(t, "active")
	if f.agent == handler {
		t.Fatal("fixture agent must differ from the step handler")
	}
	wf := createTestWorkflow(t, "Liveness "+workflowTestSuffix(), "in_progress")
	setWorkflowHandoff(t, wf.ID, "in_progress", handToAgent(handler, "Implement it.")).Want(200)
	setIssueOverride(t, f.issue, wf.ID)
	f.age(t, 30)

	f.sweep(t)

	var assignee string
	dbfx.QueryRow(t, `SELECT assignee_id::text FROM issue WHERE id = $1`, f.issue).Scan(&assignee)
	if assignee != handler {
		t.Fatalf("assignee = %s, want the step handler %s", assignee, handler)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'`, f.issue, handler); got != 1 {
		t.Fatalf("queued runs for the handler = %d, want 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, f.issue, f.agent); got != 0 {
		t.Fatalf("runs for the stranded assignee = %d, want 0", got)
	}
}

// What appears between the scan and the row lock wins: the recheck under the
// lock sees it and the reconcile starts nothing and claims nothing.
func TestLivenessReconcilerRechecksUnderTheIssueLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f livenessFixture)
	}{
		{"run appeared", func(t *testing.T, f livenessFixture) {
			dbfx.Task(t, f.agent, testutil.Cols{"issue_id": f.issue, "status": "running", "runtime_id": handlerTestRuntimeID(t)})
		}},
		{"wakeup appeared", func(t *testing.T, f livenessFixture) {
			dbfx.Insert(t, "issue_wakeup", testutil.Cols{"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": f.issue, "agent_id": f.agent,
				"created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous", "event_types": testutil.Raw(`ARRAY['comment.created']`)})
		}},
		{"decision appeared", func(t *testing.T, f livenessFixture) {
			dbfx.Cleanup(t, `DELETE FROM decision_request WHERE issue_id = $1`, f.issue)
			dbfx.Exec(t, `INSERT INTO decision_request(workspace_id,issue_id,asking_agent_id,human_user_id,chat_session_id,escalation_class,origin,status) VALUES ($1,$2,$3,$4,gen_random_uuid(),'reversible','asked','open')`, testWorkspaceID, f.issue, f.agent, testUserID)
		}},
		{"project paused", func(t *testing.T, f livenessFixture) {
			p := dbfx.Project(t, "paused", testutil.Cols{"status": "paused"})
			dbfx.Exec(t, `UPDATE issue SET project_id = $2 WHERE id = $1`, f.issue, p)
		}},
		{"stop marker appeared", func(t *testing.T, f livenessFixture) {
			dbfx.Exec(t, `UPDATE issue SET description = $2 WHERE id = $1`, f.issue, cheeseStopPrefix+" CHE-1")
		}},
		{"written to again", func(t *testing.T, f livenessFixture) {
			dbfx.Exec(t, `UPDATE issue SET updated_at = now() WHERE id = $1`, f.issue)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLivenessFixture(t, "active")
			// The scan saw this issue as an orphan; then the change landed.
			tc.setup(t, f)
			dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '30 minutes' WHERE issue_id = $1`, f.issue)
			before := f.tasks(t)
			acted, err := testHandler.reconcileOrphan(context.Background(), util.MustParseUUID(testWorkspaceID), util.MustParseUUID(f.issue), livenessPolicyFromSettings([]byte(`{"liveness_reconciler":{"mode":"active"}}`)))
			if err != nil || acted {
				t.Fatalf("acted = %v, err = %v; want a quiet no-op", acted, err)
			}
			if f.tasks(t) != before || dbfx.Count(t, `SELECT count(*) FROM liveness_reconcile WHERE issue_id = $1`, f.issue) != 0 {
				t.Fatalf("a no-op reconcile wrote: tasks %d -> %d", before, f.tasks(t))
			}
		})
	}
}

// An enqueue the run limits refuse starts nothing and rolls the claim back, but
// the refusal is counted: a persistent one ends in a typed hold that names it,
// not in a retry on every sweep.
func TestLivenessReconcilerRepeatedRefusalsEndInATypedHold(t *testing.T) {
	f := newLivenessFixture(t, "active")
	addBlockedStatus(t)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.agent)
	for i := 1; i <= livenessMaxRefusals; i++ {
		f.sweep(t)
		if f.tasks(t) != 0 || f.status(t) != "in_progress" {
			t.Fatalf("refusal %d: tasks=%d status=%s, want no run and no move yet", i, f.tasks(t), f.status(t))
		}
		if got := dbfx.Count(t, `SELECT count(*) FROM liveness_reconcile WHERE issue_id = $1 AND refusals = $2 AND attempts = 0 AND last_refusal <> ''`, f.issue, i); got != 1 {
			t.Fatalf("after refusal %d the counter row is wrong", i)
		}
		f.age(t, 30)
	}
	f.sweep(t)
	if got := f.status(t); got != "blocked" {
		t.Fatalf("status after %d refusals = %q, want blocked", livenessMaxRefusals, got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM issue WHERE id = $1 AND metadata ->> 'blocked_reason' = $2`, f.issue, livenessBlockedReasonRefused); got != 1 {
		t.Fatal("blocked_reason is not the typed refusal hold")
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM comment WHERE issue_id = $1 AND author_type = 'system' AND content LIKE 'Liveness reconciler%last refusal was%'`, f.issue); got != 1 {
		t.Fatal("the hold comment does not name the refusal")
	}
	if f.tasks(t) != 0 {
		t.Fatalf("tasks = %d, want none", f.tasks(t))
	}
}

// A refusal that clears before the cap does not hold the issue.
func TestLivenessReconcilerRefusalThenSuccessStartsTheRun(t *testing.T) {
	f := newLivenessFixture(t, "active")
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, f.agent)
	f.sweep(t)
	dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = NULL WHERE id = $1`, f.agent)
	f.age(t, 30)
	f.sweep(t)
	if f.tasks(t) != 1 || f.status(t) != "in_progress" {
		t.Fatalf("tasks=%d status=%s, want one run and no hold", f.tasks(t), f.status(t))
	}
}

// A pass that stops before the end of the list resumes after its cursor, so
// persistent earlier orphans cannot starve a later one.
func TestLivenessReconcilerCursorReachesOrphansBeyondOnePass(t *testing.T) {
	oldLimit, oldPages := livenessPageLimit, livenessMaxPages
	livenessPageLimit, livenessMaxPages = 5, 1
	livenessCursors.Delete(testWorkspaceID)
	t.Cleanup(func() {
		livenessPageLimit, livenessMaxPages = oldLimit, oldPages
		livenessCursors.Delete(testWorkspaceID)
	})
	f := newLivenessFixture(t, "active")
	f.age(t, 30)
	waitingAgent := createHandlerTestAgent(t, "liveness cursor "+t.Name(), []byte("[]"))
	const waiting = 12
	for i := 0; i < waiting; i++ {
		issue := dbfx.Issue(t, "waits on a person", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": waitingAgent})
		dbfx.Exec(t, `UPDATE issue SET updated_at = now() - interval '90 minutes' WHERE id = $1`, issue)
		dbfx.Comment(t, issue, "waiting for [@Reviewer](mention://member/"+testUserID+")", testutil.Cols{"author_type": "agent", "author_id": waitingAgent})
	}
	for pass := 1; pass <= 6 && f.tasks(t) == 0; pass++ {
		f.sweep(t)
	}
	if got := f.tasks(t); got != 1 {
		t.Fatalf("tasks for the orphan behind %d person waits after six 5-row passes = %d, want 1", waiting, got)
	}
}

// Orphans beyond the first page are visited, and issues that wait on a person
// do not use up the page: a pass reads on until the page is not full.
func TestLivenessReconcilerPagesPastPersonWaits(t *testing.T) {
	f := newLivenessFixture(t, "active")
	f.age(t, 30)
	waitingAgent := createHandlerTestAgent(t, "liveness waiting "+t.Name(), []byte("[]"))
	for i := 0; i < int(livenessPageLimit)+5; i++ {
		issue := dbfx.Issue(t, "waits on a person", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": waitingAgent})
		dbfx.Exec(t, `UPDATE issue SET updated_at = now() - interval '90 minutes' WHERE id = $1`, issue)
		dbfx.Comment(t, issue, "waiting for [@Reviewer](mention://member/"+testUserID+")", testutil.Cols{"author_type": "agent", "author_id": waitingAgent})
	}
	f.sweep(t)
	if got := f.tasks(t); got != 1 {
		t.Fatalf("tasks for the orphan behind %d person waits = %d, want 1", int(livenessPageLimit)+5, got)
	}
}

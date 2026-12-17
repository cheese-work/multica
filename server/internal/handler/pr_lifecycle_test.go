package handler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// CHE-2298 c1: a merged or closed PR stops the work that only serves it
// through the shared stop gate; draft and ready are notices to a live run.

var c1Counter atomic.Int32

type c1World struct {
	secret         string
	installationID int64
	repo           string
	number         int32
	prID           string
	issueID        string
	agentID        string
	runtimeID      string
}

func newC1World(t *testing.T) c1World {
	t.Helper()
	if testHandler == nil {
		t.Skip("database not available")
	}
	n := c1Counter.Add(1)
	w := c1World{
		secret:         "c1-secret",
		installationID: 77000000 + int64(n),
		repo:           fmt.Sprintf("c1repo%d", n),
		number:         int32(990000 + n),
	}
	t.Setenv("GITHUB_WEBHOOK_SECRET", w.secret)
	ctx := context.Background()
	if _, err := testHandler.Queries.CreateGitHubInstallation(ctx, db.CreateGitHubInstallationParams{
		WorkspaceID: parseUUID(testWorkspaceID), InstallationID: w.installationID, AccountLogin: "c1-acct", AccountType: "User",
	}); err != nil {
		t.Fatalf("CreateGitHubInstallation: %v", err)
	}
	w.runtimeID = dbfx.Runtime(t, "c1-runtime", testutil.Cols{"provider": "codex"})
	w.agentID = dbfx.Agent(t, "C1 agent", w.runtimeID)
	w.issueID = dbfx.Issue(t, "c1 issue", testutil.Cols{"status": "in_progress"})
	dbfx.QueryRow(t, `
		INSERT INTO github_pull_request (workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at, head_sha, head_repo_same)
		VALUES ($1, $2, 'acme', $3, $4, 'c1 pr', 'open', 'https://example.test/pr', now(), now(), 'c1head', true)
		RETURNING id::text`, testWorkspaceID, w.installationID, w.repo, w.number).Scan(&w.prID)
	dbfx.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id, linked_by_type) VALUES ($1, $2, 'member')`, w.issueID, w.prID)
	t.Cleanup(func() {
		pool := context.Background()
		testPool.Exec(pool, `DELETE FROM task_pr_event_delivery WHERE issue_id = $1`, w.issueID)
		testPool.Exec(pool, `DELETE FROM issue_pr_event WHERE pull_request_id = $1`, w.prID)
		testPool.Exec(pool, `DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id = $1)`, w.issueID)
		testPool.Exec(pool, `DELETE FROM issue_wakeup WHERE issue_id = $1`, w.issueID)
		testPool.Exec(pool, `DELETE FROM issue_pull_request WHERE pull_request_id = $1`, w.prID)
		testPool.Exec(pool, `DELETE FROM github_pull_request WHERE id = $1`, w.prID)
		testPool.Exec(pool, `DELETE FROM github_installation WHERE installation_id = $1`, w.installationID)
	})
	return w
}

// fire sends one pull_request webhook for the world's PR.
func (w c1World) fire(t *testing.T, action, state string, merged, draft bool) {
	t.Helper()
	body := map[string]any{
		"action": action,
		"pull_request": map[string]any{
			"number": w.number, "html_url": "https://github.com/acme/" + w.repo + "/pull/1",
			"title": "c1", "body": "", "state": state, "draft": draft, "merged": merged,
			"merged_at": "2026-10-29T00:00:00Z", "closed_at": "2026-10-29T00:00:00Z",
			"created_at": "2026-10-28T00:00:00Z", "updated_at": time.Now().UTC().Add(time.Hour + time.Duration(c1Counter.Add(1))*time.Second).Format(time.RFC3339),
			"head": map[string]any{"ref": "c1/branch", "sha": "c1head", "repo": githubRepositoryForTest("acme", w.repo)},
			"user": map[string]any{"login": "octocat"},
		},
		"repository":   map[string]any{"id": 424242, "name": w.repo, "owner": map[string]any{"login": "acme"}},
		"installation": map[string]any{"id": w.installationID},
	}
	postSignedGitHubWebhook(t, w.secret, body, "")
}

// prWakeRun plants a run started by a PR wakeup receipt for the world's PR.
func (w c1World) prWakeRun(t *testing.T, status, eventType, suffix string, over ...testutil.Cols) string {
	t.Helper()
	var wakeupID string
	if err := testPool.QueryRow(t.Context(), `SELECT id::text FROM issue_wakeup WHERE issue_id = $1 AND system_rule = 'pr_checks_failed'`, w.issueID).Scan(&wakeupID); err != nil {
		dbfx.QueryRow(t, `INSERT INTO issue_wakeup (id, workspace_id, issue_id, instruction, kind, mode, event_types, system_rule)
			VALUES (gen_random_uuid(), $1, $2, 'pr', 'event', 'continuous', ARRAY[]::text[], 'pr_checks_failed')
			RETURNING id::text`, testWorkspaceID, w.issueID).Scan(&wakeupID)
	}
	cols := testutil.Cols{"issue_id": w.issueID, "runtime_id": w.runtimeID, "status": status}
	if status == "running" {
		cols["dispatched_at"] = testutil.Raw("now() - interval '5 minutes'")
		cols["started_at"] = testutil.Raw("now() - interval '4 minutes'")
	}
	for _, o := range over {
		for k, v := range o {
			cols[k] = v
		}
	}
	taskID := dbfx.Task(t, w.agentID, cols)
	dbfx.Exec(t, `INSERT INTO issue_wakeup_receipt (id, wakeup_id, revision, event_key, event_type, payload, task_id)
		VALUES (gen_random_uuid(), $1, 1, $2, $3, '{}'::jsonb, $4)`,
		wakeupID, fmt.Sprintf("github:acme/%s#%d%s", w.repo, w.number, suffix), eventType, taskID)
	return taskID
}

func (w c1World) addEvent(t *testing.T, kind string) string {
	t.Helper()
	var id string
	dbfx.QueryRow(t, `
		INSERT INTO issue_pr_event (workspace_id, issue_id, pull_request_id, kind, head_sha, base_sha, observed_at, dedupe_key)
		VALUES ($1, $2, $3, $4, 'c1head', 'base-1', now() - interval '1 hour', $4 || '|c1head|old')
		RETURNING id::text`, testWorkspaceID, w.issueID, w.prID, kind).Scan(&id)
	return id
}

func taskState(t *testing.T, taskID string) (status, reason string) {
	t.Helper()
	var r *string
	dbfx.QueryRow(t, `SELECT status, failure_reason FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status, &r)
	if r != nil {
		reason = *r
	}
	return status, reason
}

func TestPRMergedOrClosedStopsPROnlyWorkViaGate(t *testing.T) {
	for _, tc := range []struct {
		name, action, state, reason string
		merged                      bool
		kind                        string
	}{
		{"merged", "closed", "closed", "pr_merged", true, "merged"},
		{"closed", "closed", "closed", "pr_closed", false, "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newC1World(t)
			// The author run serves the issue, not only the PR; a run started by
			// a PR wake serves only the PR.
			author := dbfx.Task(t, w.agentID, testutil.Cols{
				"issue_id": w.issueID, "runtime_id": w.runtimeID, "status": "running",
				"dispatched_at": testutil.Raw("now() - interval '30 minutes'"), "started_at": testutil.Raw("now() - interval '29 minutes'"),
			})
			prRun := w.prWakeRun(t, "running", "pr.checks_failed", ":c1head")
			queuedPRRun := w.prWakeRun(t, "queued", "pr.mergeability", ":mergeability:c1head:main:dirty")
			conflict := w.addEvent(t, "conflict")

			w.fire(t, tc.action, tc.state, tc.merged, false)

			if s, r := taskState(t, prRun); s != "cancelled" || r != tc.reason {
				t.Fatalf("PR-only running run = %s/%q, want cancelled/%q", s, r, tc.reason)
			}
			if s, r := taskState(t, queuedPRRun); s != "cancelled" || r != tc.reason {
				t.Fatalf("PR-only queued run = %s/%q, want cancelled/%q", s, r, tc.reason)
			}
			if s, _ := taskState(t, author); s != "running" {
				t.Fatalf("author run = %s, want running: it serves more than the PR", s)
			}
			var eventStatus string
			dbfx.QueryRow(t, `SELECT status FROM issue_pr_event WHERE id = $1`, conflict).Scan(&eventStatus)
			if eventStatus != "superseded" {
				t.Fatalf("pending conflict event = %q, want superseded: nothing to fix on a %s PR", eventStatus, tc.name)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM issue_pr_event WHERE pull_request_id = $1 AND kind = $2`, w.prID, tc.kind); n != 1 {
				t.Fatalf("%s events recorded = %d, want 1", tc.kind, n)
			}

			// The gate holds until the daemon proves the runner stopped.
			stopGateClosedFor(t, w.issueID, prRun)

			// Cleanup still runs: the cancel-ack carries the preserved work dir
			// and opens the gate.
			var runtimeID string
			dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent_task_queue WHERE id = $1`, prRun).Scan(&runtimeID)
			ackCancelled(t, prRun, map[string]any{
				"cancel_ack_proof": auth.CancelAckProof(prRun, runtimeID),
				"durable_work_dir": "/tmp/c1-preserved",
			})
			var dir *string
			dbfx.QueryRow(t, `SELECT durable_work_dir FROM agent_task_queue WHERE id = $1`, prRun).Scan(&dir)
			if dir == nil || *dir != "/tmp/c1-preserved" {
				t.Fatalf("durable_work_dir after ack = %v, want /tmp/c1-preserved", dir)
			}
			stopGateOpen(t, w.issueID)
		})
	}
}

func TestPRMergedKeepsThePostMergeWakeRun(t *testing.T) {
	w := newC1World(t)
	postMerge := w.prWakeRun(t, "queued", "pr.merged", "")
	w.fire(t, "closed", "closed", true, false)
	if s, _ := taskState(t, postMerge); s != "queued" {
		t.Fatalf("pr.merged wake run = %s, want queued: it is the work the merge asks for", s)
	}
}

func TestPRDraftAndReadyAreNoticesOnly(t *testing.T) {
	w := newC1World(t)
	taskID := dbfx.Task(t, w.agentID, testutil.Cols{
		"issue_id": w.issueID, "runtime_id": w.runtimeID, "status": "running",
		"dispatched_at": testutil.Raw("now()"), "started_at": testutil.Raw("now()"),
	})
	dbfx.Exec(t, `INSERT INTO task_pr_event_capability (task_id, workspace_id, issue_id, capability) VALUES ($1, $2, $3, $4)`,
		taskID, testWorkspaceID, w.issueID, protocol.DaemonCapabilityTaskSupplementPREventV1)
	dbfx.Cleanup(t, `DELETE FROM task_pr_event_capability WHERE task_id = $1`, taskID)
	before := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, w.issueID)

	w.fire(t, "converted_to_draft", "open", false, true)
	w.fire(t, "ready_for_review", "open", false, false)

	var kinds []string
	rows, err := testPool.Query(t.Context(), `
		SELECT e.kind FROM task_pr_event_delivery d JOIN issue_pr_event e ON e.id = d.event_id
		WHERE d.task_id = $1 AND d.status = 'pending' ORDER BY e.observed_at, e.created_at`, taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	if len(kinds) != 2 || kinds[0] != "draft" || kinds[1] != "ready" {
		t.Fatalf("pending notices for the live run = %v, want [draft ready]", kinds)
	}
	if after := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, w.issueID); after != before {
		t.Fatalf("tasks on the issue = %d, want %d: draft/ready must not start a run", after, before)
	}
	if s, _ := taskState(t, taskID); s != "running" {
		t.Fatalf("live run = %s, want running", s)
	}
}

// A cancel that failed after the mirror committed leaves the PR merged with its
// run still running; the redelivered payload must finish the stop.
func TestPRLifecycleRetryFinishesUnfinishedStop(t *testing.T) {
	w := newC1World(t)
	prRun := w.prWakeRun(t, "running", "pr.checks_failed", "")

	w.fire(t, "closed", "closed", true, false)
	if s, r := taskState(t, prRun); s != "cancelled" || r != "pr_merged" {
		t.Fatalf("first delivery = %s/%q, want cancelled/pr_merged", s, r)
	}

	// The failed first attempt, as the retry finds it: mirror merged, run alive.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', failure_reason = NULL, completed_at = NULL WHERE id = $1`, prRun)
	w.fire(t, "closed", "closed", true, false)
	if s, r := taskState(t, prRun); s != "cancelled" || r != "pr_merged" {
		t.Fatalf("redelivery = %s/%q, want cancelled/pr_merged: the unfinished stop must be retried", s, r)
	}
}

// The unconfirmed-cleanup ack rewrites the cancelled run to failed. The gate
// must stay closed for a merged or closed PR whatever step the issue moves to.
func TestPRLifecycleHoldSurvivesRewriteAndStepChange(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		merged       bool
	}{{"merged", "pr_merged", true}, {"closed", "pr_closed", false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newC1World(t)
			prRun := w.prWakeRun(t, "running", "pr.checks_failed", "")
			w.fire(t, "closed", "closed", tc.merged, false)
			if s, r := taskState(t, prRun); s != "cancelled" || r != tc.reason {
				t.Fatalf("run = %s/%q, want cancelled/%s", s, r, tc.reason)
			}

			var runtimeID string
			dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent_task_queue WHERE id = $1`, prRun).Scan(&runtimeID)
			ackCancelled(t, prRun, map[string]any{
				"cancel_ack_proof": auth.CancelAckProof(prRun, runtimeID),
				"failure_reason":   "cleanup_unconfirmed",
				"error_message":    "cleanup failed",
			})
			if s, r := taskState(t, prRun); s != "failed" || r != "cleanup_unconfirmed" {
				t.Fatalf("run after unconfirmed ack = %s/%q, want failed/cleanup_unconfirmed", s, r)
			}

			dbfx.Exec(t, `UPDATE issue SET status = 'todo' WHERE id = $1`, w.issueID)
			stopGateClosedFor(t, w.issueID, prRun)
		})
	}
}

// A draft notice stored while no capable run was live is delivered by the next
// delivery for the PR, even though that delivery is not a state transition.
func TestPRLifecycleRetryDeliversStoredNotice(t *testing.T) {
	w := newC1World(t)
	w.fire(t, "converted_to_draft", "open", false, true)
	taskID := dbfx.Task(t, w.agentID, testutil.Cols{
		"issue_id": w.issueID, "runtime_id": w.runtimeID, "status": "running",
		"dispatched_at": testutil.Raw("now()"), "started_at": testutil.Raw("now()"),
	})
	dbfx.Exec(t, `INSERT INTO task_pr_event_capability (task_id, workspace_id, issue_id, capability) VALUES ($1, $2, $3, $4)`,
		taskID, testWorkspaceID, w.issueID, protocol.DaemonCapabilityTaskSupplementPREventV1)
	dbfx.Cleanup(t, `DELETE FROM task_pr_event_capability WHERE task_id = $1`, taskID)

	w.fire(t, "synchronize", "open", false, true)
	if n := dbfx.Count(t, `SELECT count(*) FROM task_pr_event_delivery d JOIN issue_pr_event e ON e.id = d.event_id WHERE d.task_id = $1 AND e.kind = 'draft' AND d.status = 'pending'`, taskID); n != 1 {
		t.Fatalf("pending draft notices for the live run = %d, want 1", n)
	}
}

// CHE-2298 d3: the a3 fallback and the c1 stop selector agree on pr.event
// receipts; draft and ready never start a run.

// capture stores one PR event through the production capture path.
func (w c1World) capture(t *testing.T, kind ghsnapshot.PREventKind) {
	t.Helper()
	if _, err := ghsnapshot.CapturePREvent(t.Context(), testHandler.Queries, ghsnapshot.PREventInput{
		PRID: parseUUID(w.prID), Kind: kind, HeadSHA: "c1head", BaseSHA: "base-1", ObservedAt: time.Now(),
	}); err != nil {
		t.Fatalf("capture %s: %v", kind, err)
	}
}

// tick is the scheduler pass that bridges stored PR events into wake receipts.
func tick(t *testing.T) {
	t.Helper()
	if err := (&service.IssueWakeupService{Tasks: testHandler.TaskService}).TickWorkspaces(context.Background(), parseUUID(testWorkspaceID)); err != nil {
		t.Fatalf("tick wakeup scheduler: %v", err)
	}
}

// bridgedRuns lists the issue's runs started by a pr.event receipt.
func (w c1World) bridgedRuns(t *testing.T) []string {
	t.Helper()
	rows, err := testPool.Query(t.Context(), `SELECT DISTINCT r.task_id::text FROM issue_wakeup_receipt r JOIN issue_wakeup k ON k.id = r.wakeup_id
		WHERE k.issue_id = $1 AND r.event_type = 'pr.event' AND r.task_id IS NOT NULL`, w.issueID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func (w c1World) assignAgent(t *testing.T) {
	t.Helper()
	setIssueAssigneeDirect(t, w.issueID, "agent", w.agentID)
}

func TestPREventReceiptRunStopsWhenPRMergesOrCloses(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		merged       bool
	}{{"merged", "pr_merged", true}, {"closed", "pr_closed", false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newC1World(t)
			w.assignAgent(t)
			w.capture(t, ghsnapshot.PREventConflict)
			tick(t)
			runs := w.bridgedRuns(t)
			if len(runs) != 1 {
				t.Fatalf("a3 bridge started %d runs, want 1", len(runs))
			}
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'running', dispatched_at = now(), started_at = now() WHERE id = $1`, runs[0])
			// No assignee: the merge wake would otherwise wait on the stop gate this test inspects.
			dbfx.Exec(t, `UPDATE issue SET assignee_type = NULL, assignee_id = NULL WHERE id = $1`, w.issueID)

			w.fire(t, "closed", "closed", tc.merged, false)

			if s, r := taskState(t, runs[0]); s != "cancelled" || r != tc.reason {
				t.Fatalf("pr.event run = %s/%q, want cancelled/%q", s, r, tc.reason)
			}
			stopGateClosedFor(t, w.issueID, runs[0])
			var runtimeID string
			dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent_task_queue WHERE id = $1`, runs[0]).Scan(&runtimeID)
			ackCancelled(t, runs[0], map[string]any{
				"cancel_ack_proof": auth.CancelAckProof(runs[0], runtimeID),
				"durable_work_dir": "/tmp/d3-preserved",
			})
			var dir *string
			dbfx.QueryRow(t, `SELECT durable_work_dir FROM agent_task_queue WHERE id = $1`, runs[0]).Scan(&dir)
			if dir == nil || *dir != "/tmp/d3-preserved" {
				t.Fatalf("durable_work_dir after ack = %v, want /tmp/d3-preserved", dir)
			}
			stopGateOpen(t, w.issueID)
		})
	}
}

// A legacy PR receipt run is still stopped; a run that also serves another
// purpose, another PR, or the merge itself is not.
func TestPRStopSelectsOnlyPROnlyReceipts(t *testing.T) {
	w := newC1World(t)
	legacy := w.prWakeRun(t, "running", "pr.checks_failed", ":c1head")

	mixed := w.prWakeRun(t, "running", "pr.event", "")
	dbfx.Exec(t, `UPDATE issue_wakeup_receipt SET event_key = 'pr_event:e1:a1', payload = jsonb_build_object('kind', 'conflict', 'repo_owner', 'acme', 'repo_name', $2::text, 'pr_number', $3::int) WHERE task_id = $1`, mixed, w.repo, w.number)
	dbfx.Exec(t, `INSERT INTO issue_wakeup_receipt (id, wakeup_id, revision, event_key, event_type, payload, task_id)
		SELECT gen_random_uuid(), wakeup_id, 1, 'other:1', 'comment.created', '{}'::jsonb, task_id FROM issue_wakeup_receipt WHERE task_id = $1 LIMIT 1`, mixed)

	otherPR := w.prWakeRun(t, "running", "pr.event", "")
	dbfx.Exec(t, `UPDATE issue_wakeup_receipt SET event_key = 'pr_event:e2:a1', payload = jsonb_build_object('kind', 'conflict', 'repo_owner', 'acme', 'repo_name', $2::text, 'pr_number', $3::int) WHERE task_id = $1`, otherPR, w.repo, w.number+1)

	postMerge := w.prWakeRun(t, "running", "pr.event", "")
	dbfx.Exec(t, `UPDATE issue_wakeup_receipt SET event_key = 'pr_event:e3:a1', payload = jsonb_build_object('kind', 'merged', 'repo_owner', 'acme', 'repo_name', $2::text, 'pr_number', $3::int) WHERE task_id = $1`, postMerge, w.repo, w.number)

	w.fire(t, "closed", "closed", true, false)

	if s, _ := taskState(t, legacy); s != "cancelled" {
		t.Fatalf("legacy PR receipt run = %s, want cancelled", s)
	}
	for name, id := range map[string]string{"mixed-purpose": mixed, "other-PR": otherPR, "post-merge": postMerge} {
		if s, _ := taskState(t, id); s != "running" {
			t.Fatalf("%s run = %s, want running", name, s)
		}
	}
}

// Draft and ready only notify a live run: with no run, or a run that cannot take
// the notice, they stay accepted and no run starts.
func TestPRDraftReadyNeverStartRunsThroughTheFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
	}{{"no live run", false}, {"legacy live run", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newC1World(t)
			w.assignAgent(t)
			if tc.live {
				dbfx.Task(t, w.agentID, testutil.Cols{
					"issue_id": w.issueID, "runtime_id": w.runtimeID, "status": "running",
					"dispatched_at": testutil.Raw("now()"), "started_at": testutil.Raw("now()"),
				})
			}
			before := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, w.issueID)

			w.fire(t, "converted_to_draft", "open", false, true)
			w.fire(t, "ready_for_review", "open", false, false)
			tick(t)
			tick(t)

			if after := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, w.issueID); after != before {
				t.Fatalf("tasks on the issue = %d, want %d: draft/ready must not start a run", after, before)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt r JOIN issue_wakeup k ON k.id = r.wakeup_id WHERE k.issue_id = $1 AND r.event_type = 'pr.event'`, w.issueID); n != 0 {
				t.Fatalf("pr.event receipts = %d, want 0", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM issue_pr_event WHERE pull_request_id = $1 AND kind IN ('draft','ready') AND status = 'accepted'`, w.prID); n != 2 {
				t.Fatalf("accepted draft/ready events = %d, want 2: they stay visible and undelivered", n)
			}
		})
	}
}

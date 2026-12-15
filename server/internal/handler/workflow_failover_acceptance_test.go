package handler

// CHE-11540 (plan r2 step 6): DB-backed acceptance matrix for workflow failover.
// Every case drives the real HTTP handlers against the owned *_test database and
// asserts persisted rows (issue, workflow_dispatch_decision, activity_log,
// agent_task_queue). Nothing here mocks the selector.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
)

// newAcceptanceAuthorCase is the failover review fixture with an author step on
// in_progress that routes the Anthropic author to the Google author. mutate may
// reshape the workspace settings (it runs after the author wiring).
func newAcceptanceAuthorCase(t *testing.T, mutate func(c *thirdLabCase, settings map[string]any)) thirdLabCase {
	t.Helper()
	c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
		settings["capability_routing"].(map[string]any)["default"].(map[string]any)["author"] = c.anthropicAuthor
		settings["workflow_failover"].(map[string]any)["routes"] = map[string]any{
			c.anthropicAuthor: []map[string]string{{"agent_id": c.googleAuthor, "runtime_id": agentRuntime(t, c.googleAuthor)}},
		}
		if mutate != nil {
			mutate(c, settings)
		}
	})
	setColumnHandoff(t, c.projectID, "in_progress", map[string]any{
		"handler": map[string]any{"type": "author"}, "instructions": "Implement.",
	}).Want(http.StatusOK)
	return c
}

func failoverContextTasks(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND context ? 'workflow_failover'`, issueID)
}

// failoverTaskRows is every task row on the issue in any status, deferred included.
func failoverTaskRows(t *testing.T, issueID string) map[string]string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT id::text, agent_id::text FROM agent_task_queue WHERE issue_id = $1`, issueID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, agent string
		if err := rows.Scan(&id, &agent); err != nil {
			t.Fatal(err)
		}
		out[id] = agent
	}
	return out
}

func requireSameTasks(t *testing.T, when, issueID string, want map[string]string) {
	t.Helper()
	got := failoverTaskRows(t, issueID)
	if len(got) != len(want) {
		t.Fatalf("%s: task rows %v, want exactly the fixture tasks %v", when, got, want)
	}
	for id := range want {
		if _, ok := got[id]; !ok {
			t.Fatalf("%s: fixture task %s missing from %v", when, id, got)
		}
	}
}

func failoverDecisionActivities(t *testing.T, issueID string) int {
	t.Helper()
	return dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND (action = 'workflow_failover' OR details ? 'dispatch_decision_id')`, issueID)
}

// V1: missing, disabled, unmatched config and closed primaries keep the
// baseline assignment and leave no failover trace. A healthy primary wins over
// a listed alternate.
func TestWorkflowFailoverAcceptanceV1BaselineUnchanged(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(c *thirdLabCase, settings map[string]any)
		breaker string // anthropic breaker state; "" seeds nothing
	}{
		{"key missing", func(c *thirdLabCase, s map[string]any) { delete(s, "workflow_failover") }, "open"},
		{"disabled", func(c *thirdLabCase, s map[string]any) { s["workflow_failover"].(map[string]any)["enabled"] = false }, "open"},
		{"unmatched route", func(c *thirdLabCase, s map[string]any) {
			s["workflow_failover"].(map[string]any)["routes"] = map[string]any{
				c.openaiRev: []map[string]string{{"agent_id": c.googleRev, "runtime_id": agentRuntime(t, c.googleRev)}},
			}
		}, "open"},
		{"closed primary, route listed", nil, "closed"},
		{"no breaker row, route listed", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newAcceptanceAuthorCase(t, tc.mutate)
			if tc.breaker != "" {
				seedProviderBreaker(t, "anthropic", tc.breaker)
			}
			issueID := todoIssue(t, c, "fix(router): v1 "+tc.name)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

			if status, typ, id := issueStatusAndAssignee(t, issueID); status != "in_progress" || typ != "agent" || id != c.anthropicAuthor {
				t.Fatalf("got (%s,%s,%s), want baseline anthropic author %s", status, typ, id, c.anthropicAuthor)
			}
			if _, ok := loadDecision(t, issueID); ok {
				t.Fatal("baseline path recorded a dispatch decision")
			}
			if n := failoverDecisionActivities(t, issueID); n != 0 {
				t.Fatalf("failover activity/decision-id rows = %d, want 0", n)
			}
			if n := failoverContextTasks(t, issueID); n != 0 {
				t.Fatalf("tasks with failover context = %d, want 0", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 1 {
				t.Fatalf("tasks = %d, want exactly 1 baseline task", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.anthropicAuthor); n != 1 {
				t.Fatalf("baseline task not on the primary: %d", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID); n != 0 {
				t.Fatalf("decision rows = %d, want 0", n)
			}
		})
	}
}

// V2: OpenAI is held. Every automatic status selects the configured Google
// agent on its pinned runtime: the author handler on in_progress, the routing
// agent on todo, and static agent handlers on investigating, approved and
// agent_accepted. Issue, task, activity and role evidence share one decision ID
// and the decision records the openai -> google provider keys.
func TestWorkflowFailoverAcceptanceV2AutomaticStatusesSelectConfiguredAlternate(t *testing.T) {
	c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
		settings["capability_routing"].(map[string]any)["default"].(map[string]any)["author"] = c.openaiAuthor
		settings["workflow_failover"].(map[string]any)["routes"] = map[string]any{
			c.openaiAuthor: []map[string]string{{"agent_id": c.googleAuthor, "runtime_id": agentRuntime(t, c.googleAuthor)}},
		}
		settings["background_agents"] = map[string]any{"routing": map[string]any{"agent_id": c.openaiAuthor}}
	})
	// The routing agent must be visible with a live runtime (CHE-4117).
	dbfx.Exec(t, `UPDATE agent SET visibility = 'workspace' WHERE id = $1`, c.openaiAuthor)
	dbfx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id = (SELECT runtime_id FROM agent WHERE id = $1)`, c.openaiAuthor)

	cases := []struct {
		status, handler string
	}{
		{"in_progress", "author"},
		{"todo", "routing"},
		{"investigating", "static"},
		{"approved", "static"},
		{"agent_accepted", "static"},
	}
	for _, tc := range cases {
		switch tc.status {
		case "investigating", "approved":
			createTestCustomStatus(t, tc.status, "started")
		case "agent_accepted":
			createTestCustomStatus(t, tc.status, "done")
		}
		switch tc.handler {
		case "author":
			setColumnHandoff(t, c.projectID, tc.status, map[string]any{
				"handler": map[string]any{"type": "author"}, "instructions": "Implement.",
			}).Want(http.StatusOK)
		case "routing":
			// A routing agent replaces the static handler of the column.
			setColumnHandoff(t, c.projectID, tc.status, handToAgent(c.anthropicAuthor, "Triage.")).Want(http.StatusOK)
		default:
			setColumnHandoff(t, c.projectID, tc.status, handToAgent(c.openaiAuthor, "Work "+tc.status)).Want(http.StatusOK)
		}
	}
	seedProviderBreaker(t, "openai", "open")

	for _, tc := range cases {
		t.Run(tc.status+"/"+tc.handler, func(t *testing.T) {
			issueID := dbfx.Issue(t, "fix(router): v2 "+tc.status+" "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "backlog"})
			updateIssueForTest(t, issueID, map[string]any{"status": tc.status}).Want(http.StatusOK)

			status, _, id := issueStatusAndAssignee(t, issueID)
			if status != tc.status || id != c.googleAuthor {
				t.Fatalf("got (%s,%s), want (%s,%s)", status, id, tc.status, c.googleAuthor)
			}
			d, ok := loadDecision(t, issueID)
			if !ok || d.Reason != "provider_breaker_hold" || d.Step != tc.status || d.Selected != c.googleAuthor || d.Original != c.openaiAuthor {
				t.Fatalf("decision = %+v ok=%v, want provider_breaker_hold %s %s -> %s", d, ok, tc.status, c.openaiAuthor, c.googleAuthor)
			}
			var origProv, selProv, selRuntime, taskRuntime, ctxOrig, ctxSel string
			dbfx.QueryRow(t, `SELECT original_provider, selected_provider, selected_runtime_id::text FROM workflow_dispatch_decision WHERE id = $1`, d.ID).Scan(&origProv, &selProv, &selRuntime)
			dbfx.QueryRow(t, `SELECT runtime_id::text, context->'workflow_failover'->>'original_provider', context->'workflow_failover'->>'selected_provider' FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleAuthor).Scan(&taskRuntime, &ctxOrig, &ctxSel)
			if origProv != "openai" || selProv != "google" || ctxOrig != "openai" || ctxSel != "google" {
				t.Fatalf("provider keys decision=(%s,%s) task context=(%s,%s), want openai -> google", origProv, selProv, ctxOrig, ctxSel)
			}
			if want := agentRuntime(t, c.googleAuthor); selRuntime != want || taskRuntime != want {
				t.Fatalf("runtime decision=%s task=%s, want pinned %s", selRuntime, taskRuntime, want)
			}
			if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
				t.Fatalf("task decision = %q, want %s", got, d.ID)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover' AND details->>'dispatch_decision_id' = $2`, issueID, d.ID); n != 1 {
				t.Fatalf("workflow_failover activity = %d, want 1", n)
			}
			// Author steps record a role row; routing and static handlers may not.
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'agent_id' <> $2`, issueID, c.googleAuthor); n != 0 {
				t.Fatalf("role rows for an agent other than the selected one = %d, want 0", n)
			}
			if tc.handler == "author" {
				if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'agent_id' = $2 AND details->>'dispatch_decision_id' = $3`, issueID, c.googleAuthor, d.ID); n != 1 {
					t.Fatalf("workflow_role rows carrying the decision = %d, want 1", n)
				}
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id <> $2`, issueID, c.googleAuthor); n != 0 {
				t.Fatalf("tasks on the held primary or others = %d, want 0", n)
			}
			logFailoverReadback(t, "v2-"+tc.status+"-"+tc.handler, issueID)
		})
	}
}

// V3 and V4: an openai-held reviewer routes to a healthy independent lab, never
// to the author's ID or lab. Antigravity Claude counts as Anthropic, not Google.
func TestWorkflowFailoverAcceptanceV3V4ReviewerNeverShareAuthorLab(t *testing.T) {
	cases := []struct {
		name   string
		author func(c thirdLabCase) string
		route  func(c thirdLabCase) []string // ordered alternates for the held openai reviewer
		want   func(c thirdLabCase) string
	}{
		{"V3 anthropic author skips same-lab alternate, picks google",
			func(c thirdLabCase) string { return c.anthropicAuthor },
			func(c thirdLabCase) []string { return []string{c.anthropicRev, c.googleRev} },
			func(c thirdLabCase) string { return c.googleRev }},
		{"V4 google author skips same-lab alternate, picks anthropic",
			func(c thirdLabCase) string { return c.googleAuthor },
			func(c thirdLabCase) []string { return []string{c.googleRev, c.anthropicRev} },
			func(c thirdLabCase) string { return c.anthropicRev }},
		{"V4 antigravity claude author counts as anthropic",
			func(c thirdLabCase) string { return reviewerAgent(t, "antigravity", "claude-sonnet-5-5") },
			func(c thirdLabCase) []string { return []string{c.anthropicRev, c.googleRev} },
			func(c thirdLabCase) string { return c.googleRev }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var author string
			c := newFailoverReviewCase(t, true, func(c *thirdLabCase, settings map[string]any) {
				author = tc.author(*c)
				var alts []map[string]string
				for _, id := range tc.route(*c) {
					alts = append(alts, map[string]string{"agent_id": id, "runtime_id": agentRuntime(t, id)})
				}
				settings["workflow_failover"].(map[string]any)["routes"] = map[string]any{c.openaiRev: alts}
				settings["capability_routing"].(map[string]any)["default"].(map[string]any)["reviewers"] = []string{c.openaiRev, c.anthropicRev, c.googleRev}
			})
			seedProviderBreaker(t, "openai", "open")
			issueID := c.issue(t, "fix(router): "+tc.name, author)
			updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)

			want := tc.want(c)
			if status, _, id := issueStatusAndAssignee(t, issueID); status != statusAgentReview || id != want {
				t.Fatalf("got (%s,%s), want agent_review %s", status, id, want)
			}
			if id := author; id == want {
				t.Fatalf("reviewer equals author %s", id)
			}
			d, ok := loadDecision(t, issueID)
			if !ok || d.Reason != "provider_breaker_hold" || d.Selected != want || d.Original != c.openaiRev {
				t.Fatalf("decision = %+v ok=%v", d, ok)
			}
			if got := taskDecisionID(t, issueID, want); got != d.ID {
				t.Fatalf("task decision = %q, want %s", got, d.ID)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = ANY($2::uuid[]) AND status IN ('queued','dispatched','running')`,
				issueID, []string{author, c.openaiRev}); n != 0 {
				t.Fatalf("active tasks on the author or the held reviewer = %d, want 0", n)
			}
		})
	}
}

// V5: both independent labs held, author known only from run evidence (no PR,
// no commit evidence, neither held lab authored). For static agent and
// HandlerReviewer steps, and for human and agent callers, the issue parks in
// blocked with the typed reason, no task, an idempotent repeat, reset alone
// leaves it blocked, and an explicit retry then routes one independent reviewer.
func TestWorkflowFailoverAcceptanceV5BreakerExhaustionAllCallersAndHandlers(t *testing.T) {
	for _, handler := range []string{"static agent", "reviewer handler"} {
		for _, caller := range []string{"human", "agent"} {
			t.Run(handler+"/"+caller, func(t *testing.T) {
				c := newFailoverReviewCase(t, true, nil)
				if handler == "reviewer handler" {
					setColumnHandoff(t, c.projectID, statusAgentReview, map[string]any{
						"handler": map[string]any{"type": "reviewer"}, "instructions": "Review the changes.",
					}).Want(http.StatusOK)
				}
				seedProviderBreaker(t, "openai", "open")
				seedProviderBreaker(t, "google", "open")
				issueID := c.issue(t, "fix(router): v5 "+handler+" "+caller, c.anthropicAuthor)
				if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = ANY($2::uuid[])`, issueID, []string{c.openaiRev, c.googleRev, c.openaiAuthor, c.googleAuthor}); n != 0 {
					t.Fatalf("fixture: held labs already authored %d tasks", n)
				}

				var callerTask string
				if caller == "agent" {
					callerTask = dbfx.Task(t, c.anthropicAuthor, testutil.Cols{
						"issue_id": issueID, "runtime_id": agentRuntime(t, c.anthropicAuthor), "status": "running", "workflow_step": "in_progress",
						"originator_user_id": testUserID, "accountable_user_id": testUserID,
					})
				}
				// Every task row (any status, deferred included) belongs to the
				// author/caller fixtures; none may be added until the explicit retry.
				fixtureTasks := failoverTaskRows(t, issueID)
				if len(fixtureTasks) == 0 {
					t.Fatal("fixture has no author task")
				}
				for id, agentID := range fixtureTasks {
					if agentID != c.anthropicAuthor {
						t.Fatalf("fixture task %s belongs to %s, want the anthropic author only", id, agentID)
					}
				}
				if caller == "agent" {
					agentUpdateIssue(t, issueID, c.anthropicAuthor, callerTask, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
				} else {
					updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
				}
				if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
					t.Fatalf("status = %q, want blocked", status)
				}
				d, ok := loadDecision(t, issueID)
				if !ok || d.Reason != "provider_diversity_not_satisfiable" || !d.SelectedNull || d.Step != statusAgentReview {
					t.Fatalf("decision = %+v ok=%v, want provider_diversity_not_satisfiable with no selected agent", d, ok)
				}
				var code string
				dbfx.QueryRow(t, `SELECT candidate_evidence->>'refusal_code' FROM workflow_dispatch_decision WHERE id = $1`, d.ID).Scan(&code)
				if code != reasonCodeReviewerPoolExhaustedByBreaker {
					t.Fatalf("refusal_code = %q, want %q", code, reasonCodeReviewerPoolExhaustedByBreaker)
				}
				if n := failoverTypedActivities(t, issueID); n != 1 {
					t.Fatalf("typed blocked activity (exact reason %q) = %d, want 1", failoverExhaustedReason, n)
				}
				requireSameTasks(t, "after block", issueID, fixtureTasks)

				// Repeat from blocked: same cause, nothing duplicated.
				updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
				if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID); n != 1 {
					t.Fatalf("decisions after repeat = %d, want 1", n)
				}
				if n := failoverTypedActivities(t, issueID); n != 1 {
					t.Fatalf("repeat duplicated activity: %d", n)
				}
				requireSameTasks(t, "after repeat", issueID, fixtureTasks)

				// Reset alone (the real admin route) closes the breakers but resumes nothing.
				for _, p := range []string{"openai", "google"} {
					testutil.Call(t, testHandler.ResetProviderBreaker, resetBreakerRequest(testUserID, p)).Want(http.StatusOK)
					if got := breakerState(t, p); got != "closed" {
						t.Fatalf("breaker %s after reset = %q, want closed", p, got)
					}
				}
				if status, _, _ := issueStatusAndAssignee(t, issueID); status != "blocked" {
					t.Fatalf("reset alone moved the issue to %s", status)
				}
				requireSameTasks(t, "after reset alone", issueID, fixtureTasks)

				// Explicit independent retry: one fresh reviewer task, old decision kept.
				updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
				status, typ, id := issueStatusAndAssignee(t, issueID)
				if status != statusAgentReview || typ != "agent" || id != c.openaiRev {
					t.Fatalf("retry = (%s,%s,%s), want agent_review openai reviewer %s", status, typ, id, c.openaiRev)
				}
				after := failoverTaskRows(t, issueID)
				added := 0
				for id, agentID := range after {
					if _, old := fixtureTasks[id]; old {
						continue
					}
					added++
					if agentID != c.openaiRev {
						t.Fatalf("new task %s is for %s, want the independent reviewer %s", id, agentID, c.openaiRev)
					}
				}
				if added != 1 || len(after) != len(fixtureTasks)+1 {
					t.Fatalf("retry added %d tasks (total %d, fixture %d), want exactly 1", added, len(after), len(fixtureTasks))
				}
				if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE id = $1 AND selected_agent_id IS NULL AND reason = 'provider_diversity_not_satisfiable'`, d.ID); n != 1 {
					t.Fatal("the blocked decision was overwritten or removed by the retry")
				}
			})
		}
	}
}

// V6: sticky author A is held; B authors the same candidate and completes; A
// recovers. Only C can review. A's and B's labs stay excluded even though both
// are listed as eligible alternatives, so a held C blocks with no reviewer task.
func TestWorkflowFailoverAcceptanceV6StickyAuthorFailoverThenThirdLabReview(t *testing.T) {
	for _, thirdHeld := range []bool{false, true} {
		t.Run(fmt.Sprintf("third lab held=%t", thirdHeld), func(t *testing.T) {
			c := newAcceptanceAuthorCase(t, func(c *thirdLabCase, settings map[string]any) {
				settings["capability_routing"].(map[string]any)["default"].(map[string]any)["reviewers"] = []string{c.openaiRev, c.anthropicRev, c.googleRev}
				// The held C reviewer may fail over to A's or B's lab: both are listed.
				settings["workflow_failover"].(map[string]any)["routes"].(map[string]any)[c.openaiRev] = []map[string]string{
					{"agent_id": c.anthropicRev, "runtime_id": agentRuntime(t, c.anthropicRev)},
					{"agent_id": c.googleRev, "runtime_id": agentRuntime(t, c.googleRev)},
				}
			})
			// A blocked -> in_progress re-entry stays in the same candidate round
			// (only returns from review or pre-work steps reset it, CHE-11089), so
			// A's and B's labs are both active authors of the one candidate.
			issueID := dbfx.Issue(t, "fix(router): v6 sticky "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "blocked"})
			seedStickyAuthor(t, issueID, c.anthropicAuthor)
			// A really authored: a completed run plus its role row.
			dbfx.Task(t, c.anthropicAuthor, testutil.Cols{"issue_id": issueID, "runtime_id": agentRuntime(t, c.anthropicAuthor), "status": "completed", "applied_model": "claude-sonnet-5-5"})
			dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('role', 'author', 'status', 'in_progress', 'agent_id', $3::text))`,
				testWorkspaceID, issueID, c.anthropicAuthor)
			seedProviderBreaker(t, "anthropic", "open")

			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
			if _, _, id := issueStatusAndAssignee(t, issueID); id != c.googleAuthor {
				t.Fatalf("author after failover = %s, want google %s", id, c.googleAuthor)
			}
			var sticky string
			dbfx.QueryRow(t, `SELECT assignee_id::text FROM issue_step_assignee WHERE issue_id = $1 AND status_key = '$author'`, issueID).Scan(&sticky)
			if sticky != c.googleAuthor {
				t.Fatalf("sticky author = %s, want %s", sticky, c.googleAuthor)
			}
			for _, authorID := range []string{c.anthropicAuthor, c.googleAuthor} {
				if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'agent_id' = $2`, issueID, authorID); n < 1 {
					t.Fatalf("workflow_role evidence for author %s missing", authorID)
				}
			}
			// B's actual task completes, A's provider recovers, then the PR goes to review.
			dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'completed', completed_at = now(), applied_model = 'gemini-3.1-pro' WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleAuthor)
			dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = 'anthropic'`, testWorkspaceID)
			if thirdHeld {
				seedProviderBreaker(t, "openai", "open")
			}
			fixtureTasks := failoverTaskRows(t, issueID)

			updateIssueForTest(t, issueID, map[string]any{"status": statusAgentReview}).Want(http.StatusOK)
			status, _, id := issueStatusAndAssignee(t, issueID)
			if thirdHeld {
				if status != "blocked" {
					t.Fatalf("status = %q assignee=%s, want blocked (only the OpenAI lab is independent and it is held); anthropicRev=%s googleRev=%s openaiRev=%s", status, id, c.anthropicRev, c.googleRev, c.openaiRev)
				}
				if n := failoverTypedActivities(t, issueID); n != 1 {
					t.Fatalf("typed blocked activity = %d, want 1", n)
				}
				requireSameTasks(t, "after blocked review", issueID, fixtureTasks)
				return
			}
			if status != statusAgentReview || id != c.openaiRev {
				t.Fatalf("got (%s,%s), want agent_review third-lab openai reviewer %s", status, id, c.openaiRev)
			}
		})
	}
}

// V8: health and gate failures of the configured alternate, through the real
// handler. A rejected alternate keeps the held primary waitable and records
// no_healthy_fallback; the admitted ones reroute. DB state is the only input.
func TestWorkflowFailoverAcceptanceV8AlternateHealthMatrix(t *testing.T) {
	type tc struct {
		name     string
		prepare  func(t *testing.T, c thirdLabCase)
		settings func(c *thirdLabCase, s map[string]any)
		reroute  bool
	}
	cases := []tc{
		{name: "healthy, no breaker row", reroute: true},
		{name: "closed row", prepare: func(t *testing.T, c thirdLabCase) { seedProviderBreaker(t, "google", "closed") }, reroute: true},
		{name: "half_open probe due admitted (claim gate decides)", prepare: func(t *testing.T, c thirdLabCase) {
			seedProviderBreaker(t, "google", "half_open")
			dbfx.Exec(t, `UPDATE provider_breaker SET next_probe_at = now() - interval '1 minute' WHERE workspace_id = $1 AND provider = 'google'`, testWorkspaceID)
		}, reroute: true},
		{name: "open before probe due", prepare: func(t *testing.T, c thirdLabCase) { seedProviderBreaker(t, "google", "open") }},
		{name: "half_open before probe due", prepare: func(t *testing.T, c thirdLabCase) { seedProviderBreaker(t, "google", "half_open") }},
		{name: "draining", prepare: func(t *testing.T, c thirdLabCase) { seedProviderBreaker(t, "google", "draining") }},
		{name: "provider hold", settings: func(c *thirdLabCase, s map[string]any) {
			s["provider_holds"] = []map[string]string{{"provider": "google", "text": "CHE-11540 hold"}}
		}},
		{name: "agent scheduling paused", prepare: func(t *testing.T, c thirdLabCase) {
			dbfx.Exec(t, `UPDATE agent SET scheduling_paused_at = now() WHERE id = $1`, c.googleAuthor)
		}},
		{name: "archived", prepare: func(t *testing.T, c thirdLabCase) {
			dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, c.googleAuthor)
		}},
		{name: "runtime offline", prepare: func(t *testing.T, c thirdLabCase) {
			dbfx.Exec(t, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, agentRuntime(t, c.googleAuthor))
		}},
		{name: "runtime moved (binding mismatch)", prepare: func(t *testing.T, c thirdLabCase) {
			dbfx.Exec(t, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, c.googleAuthor, agentRuntime(t, c.openaiAuthor))
		}},
		{name: "unknown model", prepare: func(t *testing.T, c thirdLabCase) {
			dbfx.Exec(t, `UPDATE agent SET model = 'unresolvable-che-11540-model' WHERE id = $1`, c.googleAuthor)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newAcceptanceAuthorCase(t, tc.settings)
			seedProviderBreaker(t, "anthropic", "open")
			if tc.prepare != nil {
				tc.prepare(t, c)
			}
			issueID := todoIssue(t, c, "fix(router): v8 "+tc.name)
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)

			_, _, id := issueStatusAndAssignee(t, issueID)
			d, ok := loadDecision(t, issueID)
			if !ok {
				t.Fatal("a held primary must always record a decision")
			}
			if tc.reroute {
				if id != c.googleAuthor || d.Reason != "provider_breaker_hold" {
					t.Fatalf("got assignee=%s decision=%+v, want reroute to %s", id, d, c.googleAuthor)
				}
				return
			}
			if id != c.anthropicAuthor || d.Reason != "no_healthy_fallback" || d.Selected != c.anthropicAuthor {
				t.Fatalf("got assignee=%s decision=%+v, want waitable primary %s with no_healthy_fallback", id, d, c.anthropicAuthor)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleAuthor); n != 0 {
				t.Fatalf("rejected alternate received %d tasks", n)
			}
			if got := taskDecisionID(t, issueID, c.anthropicAuthor); got != d.ID {
				t.Fatalf("held primary task decision = %q, want exhaustion decision %s", got, d.ID)
			}
		})
	}
}

// V8: a workspace scheduling pause is not capacity an alternate can bypass.
func TestWorkflowFailoverAcceptanceV8WorkspacePauseIsNotBypassed(t *testing.T) {
	c := newAcceptanceAuthorCase(t, nil)
	seedProviderBreaker(t, "anthropic", "open")
	dbfx.Exec(t, `UPDATE workspace SET scheduling_paused_at = now() WHERE id = $1`, testWorkspaceID)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET scheduling_paused_at = NULL WHERE id = $1`, testWorkspaceID)
	})
	issueID := todoIssue(t, c, "fix(router): v8 workspace pause")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	if _, _, id := issueStatusAndAssignee(t, issueID); id == c.googleAuthor {
		t.Fatal("alternate selected while the workspace is scheduling-paused")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`, issueID, c.googleAuthor); n != 0 {
		t.Fatalf("alternate received %d tasks under a workspace pause", n)
	}
}

// taskContextJSON is the stored queue context of the one task an agent holds on
// the issue.
func taskContextJSON(t *testing.T, issueID, agentID string) string {
	t.Helper()
	var ctxJSON string
	dbfx.QueryRow(t, `SELECT context::text FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`, issueID, agentID).Scan(&ctxJSON)
	return ctxJSON
}

func taskStatusFor(t *testing.T, issueID, agentID string) string {
	t.Helper()
	var s string
	dbfx.QueryRow(t, `SELECT status FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2 ORDER BY created_at DESC LIMIT 1`, issueID, agentID).Scan(&s)
	return s
}

// Ordinary runtime consumer: the real TaskService claims the rerouted task from
// the selected agent's runtime, starts and completes it, and the stored queue
// context (decision attribution included) is untouched. A baseline task with no
// failover context follows the same lifecycle (legacy execution continues).
func TestWorkflowFailoverAcceptanceRuntimeConsumerPreservesContext(t *testing.T) {
	c := newAcceptanceAuthorCase(t, nil)
	seedProviderBreaker(t, "anthropic", "open")
	ctx := context.Background()
	svc := testHandler.TaskService

	issueID := todoIssue(t, c, "fix(router): consumer")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleAuthor {
		t.Fatalf("decision = %+v ok=%v, want reroute to %s", d, ok, c.googleAuthor)
	}
	before := taskContextJSON(t, issueID, c.googleAuthor)

	claimed, err := svc.ClaimTaskForRuntime(ctx, util.MustParseUUID(agentRuntime(t, c.googleAuthor)))
	if err != nil || claimed == nil {
		t.Fatalf("claim on the selected runtime = (%v, %v), want the rerouted task", claimed, err)
	}
	if got := util.UUIDToString(claimed.AgentID); got != c.googleAuthor {
		t.Fatalf("claimed agent = %s, want %s", got, c.googleAuthor)
	}
	var claimedCtx struct {
		Failover struct {
			DecisionID string `json:"dispatch_decision_id"`
			Selected   string `json:"selected_agent_id"`
			Original   string `json:"original_agent_id"`
			Reason     string `json:"failover_reason"`
		} `json:"workflow_failover"`
	}
	if err := json.Unmarshal(claimed.Context, &claimedCtx); err != nil {
		t.Fatalf("claimed context is not JSON: %v", err)
	}
	if f := claimedCtx.Failover; f.DecisionID != d.ID || f.Selected != c.googleAuthor || f.Original != c.anthropicAuthor || f.Reason != "provider_breaker_hold" {
		t.Fatalf("claimed failover context = %+v, want decision %s", f, d.ID)
	}
	if _, err := svc.StartTask(ctx, claimed.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := svc.CompleteTask(ctx, claimed.ID, []byte(`{"output":"done"}`), "", "", "", false, "", ""); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if after := taskContextJSON(t, issueID, c.googleAuthor); after != before {
		t.Fatalf("queue context changed across claim/start/complete:\nbefore %s\nafter  %s", before, after)
	}
	if s := taskStatusFor(t, issueID, c.googleAuthor); s != "completed" {
		t.Fatalf("task status = %q, want completed", s)
	}
}

// The claim-time breaker gate stays authoritative after selection: a breaker
// that opens on the selected provider holds the queued task without losing it
// or its attribution, and closing the breaker releases it.
func TestWorkflowFailoverAcceptanceClaimGateHoldsAfterSelection(t *testing.T) {
	c := newAcceptanceAuthorCase(t, nil)
	seedProviderBreaker(t, "anthropic", "open")
	ctx := context.Background()
	svc := testHandler.TaskService
	issueID := todoIssue(t, c, "fix(router): claim gate")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	d, _ := loadDecision(t, issueID)
	googleRT := util.MustParseUUID(agentRuntime(t, c.googleAuthor))

	seedProviderBreaker(t, "google", "open") // opens after the selection committed
	if got, err := svc.ClaimTaskForRuntime(ctx, googleRT); err != nil || got != nil {
		t.Fatalf("claim under a breaker opened after selection = (%v, %v), want nothing", got, err)
	}
	if s := taskStatusFor(t, issueID, c.googleAuthor); s != "queued" {
		t.Fatalf("held task status = %q, want queued", s)
	}
	if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
		t.Fatalf("held task lost its attribution: %q", got)
	}
	dbfx.Exec(t, `DELETE FROM provider_breaker WHERE workspace_id = $1 AND provider = 'google'`, testWorkspaceID)
	if got, err := svc.ClaimTaskForRuntime(ctx, googleRT); err != nil || got == nil {
		t.Fatalf("claim after the breaker closed = (%v, %v), want the held task", got, err)
	}
}

// A held primary with no healthy alternate stays waitable: its task is queued
// with the exhaustion decision and is not claimable while the breaker holds.
func TestWorkflowFailoverAcceptanceExhaustedWorkStaysWaitableAtClaim(t *testing.T) {
	c := newAcceptanceAuthorCase(t, nil)
	seedProviderBreaker(t, "anthropic", "open")
	seedProviderBreaker(t, "google", "open")
	issueID := todoIssue(t, c, "fix(router): exhausted claim")
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	d, ok := loadDecision(t, issueID)
	if !ok || d.Reason != "no_healthy_fallback" {
		t.Fatalf("decision = %+v ok=%v", d, ok)
	}
	if got, err := testHandler.TaskService.ClaimTaskForRuntime(context.Background(), util.MustParseUUID(agentRuntime(t, c.anthropicAuthor))); err != nil || got != nil {
		t.Fatalf("claim of held work = (%v, %v), want nothing", got, err)
	}
	// An enqueue under a held breaker parks as deferred (existing waitable-hold
	// behaviour, unchanged by failover); it must not be active or claimable.
	if s := taskStatusFor(t, issueID, c.anthropicAuthor); s != "queued" && s != "deferred" {
		t.Fatalf("held task status = %q, want queued or deferred", s)
	}
	if got := taskDecisionID(t, issueID, c.anthropicAuthor); got != d.ID {
		t.Fatalf("held task decision = %q, want exhaustion decision %s", got, d.ID)
	}
}

// V7: the System 1 route producer (POST /api/issues/{id}/route) uses the same
// final decision as update, with attribution on the decision, activity and task.
func TestWorkflowFailoverAcceptanceV7System1RouteUsesSameDecision(t *testing.T) {
	c := newAcceptanceAuthorCase(t, nil)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, "fix(router): v7 system1 route")
	req := withURLParam(newRequest("POST", "/api/issues/"+issueID+"/route", map[string]any{
		"status": "in_progress", "reason": "CHE-11540 acceptance", "confidence": 0.9,
	}), "id", issueID)
	testutil.Call(t, testHandler.RouteIssue, req).Want(http.StatusOK)

	status, _, id := issueStatusAndAssignee(t, issueID)
	if status != "in_progress" || id != c.googleAuthor {
		t.Fatalf("route produced (%s,%s), want in_progress google author %s", status, id, c.googleAuthor)
	}
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleAuthor || d.Reason != "provider_breaker_hold" {
		t.Fatalf("decision = %+v ok=%v", d, ok)
	}
	if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
		t.Fatalf("task decision = %q, want %s", got, d.ID)
	}
}

// injectInsertFailure makes inserts into table that match when (a SQL boolean
// over NEW) raise, until the returned drop runs. The condition is always scoped
// to one fixture issue, so concurrent tests are unaffected.
func injectInsertFailure(t *testing.T, name, table, when string) (drop func()) {
	t.Helper()
	fn := "che11540_inject_" + name
	dbfx.Exec(t, `CREATE OR REPLACE FUNCTION `+fn+`() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected `+name+` failure'; END $$ LANGUAGE plpgsql`)
	dbfx.Exec(t, `CREATE TRIGGER `+fn+` BEFORE INSERT ON `+table+` FOR EACH ROW WHEN (`+when+`) EXECUTE FUNCTION `+fn+`()`)
	dropped := false
	drop = func() {
		if dropped {
			return
		}
		dropped = true
		dbfx.Exec(t, `DROP TRIGGER IF EXISTS `+fn+` ON `+table)
		dbfx.Exec(t, `DROP FUNCTION IF EXISTS `+fn+`()`)
	}
	t.Cleanup(drop)
	return drop
}

// failoverFixtureWithHistory is an author-failover case whose issue already has
// sticky author A and A's role row, so rollbacks can prove history is intact.
func failoverFixtureWithHistory(t *testing.T, title string) (thirdLabCase, string, int) {
	t.Helper()
	c := newAcceptanceAuthorCase(t, nil)
	seedProviderBreaker(t, "anthropic", "open")
	issueID := todoIssue(t, c, title)
	seedStickyAuthor(t, issueID, c.anthropicAuthor)
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('role', 'author', 'status', 'in_progress', 'agent_id', $3::text))`,
		testWorkspaceID, issueID, c.anthropicAuthor)
	return c, issueID, dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID)
}

func requireNoHandoffResidue(t *testing.T, c thirdLabCase, issueID string, rolesBefore int, revBefore int64) {
	t.Helper()
	if st, _, id := issueStatusAndAssignee(t, issueID); st != "todo" || id == c.googleAuthor {
		t.Fatalf("state after rollback = (%s,%s), want unchanged todo", st, id)
	}
	if rev := issueRevision(t, issueID); rev != revBefore {
		t.Fatalf("revision %d -> %d, want rolled back", revBefore, rev)
	}
	if _, ok := loadDecision(t, issueID); ok {
		t.Fatal("decision row survived the rollback")
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
		t.Fatalf("tasks after rollback = %d, want 0 (no anonymous alternate task)", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover'`, issueID); n != 0 {
		t.Fatalf("workflow_failover activity after rollback = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID); n != rolesBefore {
		t.Fatalf("workflow_role rows %d -> %d, author history must be intact", rolesBefore, n)
	}
	var sticky string
	dbfx.QueryRow(t, `SELECT assignee_id::text FROM issue_step_assignee WHERE issue_id = $1 AND status_key = '$author'`, issueID).Scan(&sticky)
	if sticky != c.anthropicAuthor {
		t.Fatalf("sticky author after rollback = %s, want original %s", sticky, c.anthropicAuthor)
	}
}

func requireOneAttributedRetry(t *testing.T, c thirdLabCase, issueID string, rolesBefore int) {
	t.Helper()
	d, ok := loadDecision(t, issueID)
	if !ok || d.Selected != c.googleAuthor {
		t.Fatalf("retry decision = %+v ok=%v, want selected %s", d, ok, c.googleAuthor)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID); n != 1 {
		t.Fatalf("decisions after retry = %d, want 1", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 1 {
		t.Fatalf("tasks after retry = %d, want exactly 1", n)
	}
	if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
		t.Fatalf("retry task decision = %q, want %s", got, d.ID)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID); n <= rolesBefore {
		t.Fatalf("workflow_role rows after retry = %d, want more than %d", n, rolesBefore)
	}
}

// V9 (update path): a failure persisting the workflow_failover activity rolls the
// whole handoff back, and the same move then succeeds with one attributed task.
func TestWorkflowFailoverAcceptanceV9ActivityInsertFailureRollsBackUpdate(t *testing.T) {
	c, issueID, rolesBefore := failoverFixtureWithHistory(t, "fix(router): v9 activity "+workflowTestSuffix())
	revBefore := issueRevision(t, issueID)
	drop := injectInsertFailure(t, "activity", "activity_log", fmt.Sprintf(`NEW.issue_id = '%s' AND NEW.action = 'workflow_failover'`, issueID))
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusInternalServerError)
	requireNoHandoffResidue(t, c, issueID, rolesBefore, revBefore)
	drop()
	updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	requireOneAttributedRetry(t, c, issueID, rolesBefore)
}

// logFailoverReadback prints a bounded, workspace-scoped readback of the
// decision, activity, role and task rows linked to one fixture issue, so the
// -v log carries the AC4 receipts. Ids are shortened; no credentials, content
// or settings are read.
func logFailoverReadback(t *testing.T, label, issueID string) {
	t.Helper()
	short := func(s string) string {
		if len(s) > 8 {
			return s[:8]
		}
		return s
	}
	var lines []string
	rows, err := testPool.Query(context.Background(), `
		SELECT 'decision', d.id::text, d.reason, COALESCE(d.selected_agent_id::text, '')
		FROM workflow_dispatch_decision d JOIN issue i ON i.id = d.issue_id
		WHERE d.issue_id = $1 AND i.workspace_id = $2
		UNION ALL
		SELECT 'activity', COALESCE(a.details->>'dispatch_decision_id', ''), a.action, COALESCE(a.details->>'agent_id', '')
		FROM activity_log a WHERE a.issue_id = $1 AND a.workspace_id = $2 AND a.action IN ('workflow_failover', 'workflow_role')
		UNION ALL
		SELECT 'task', COALESCE(q.context->'workflow_failover'->>'dispatch_decision_id', ''), q.status, q.agent_id::text
		FROM agent_task_queue q WHERE q.issue_id = $1
		UNION ALL
		SELECT 'intent', COALESCE(h.task_id::text, ''), h.state, h.target_type
		FROM issue_handoff_dispatch h WHERE h.issue_id = $1
		LIMIT 50`, issueID, testWorkspaceID)
	if err != nil {
		t.Fatalf("readback: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, a, b, c string
		if err := rows.Scan(&kind, &a, &b, &c); err != nil {
			t.Fatalf("readback scan: %v", err)
		}
		lines = append(lines, fmt.Sprintf("%s(%s,%s,%s)", kind, short(a), b, short(c)))
	}
	t.Logf("READBACK %s issue=%s %v", label, short(issueID), lines)
}

// V9 (update path): the handoff commits its decision, activity and a pending
// handoff intent first; the run enqueue (task row and its role row, one
// transaction) runs after. When that enqueue fails the caller gets a blocked
// internal_error outcome, the intent stays pending, and no task or new role row
// exists. Once the fault is gone the recovery sweep, with no re-assignment,
// makes exactly one task and role carrying the original decision, and a second
// sweep adds nothing.
func TestWorkflowFailoverAcceptanceV9EnqueueFailureOnUpdateRecoversThroughSweep(t *testing.T) {
	for _, tc := range []struct{ name, table, when string }{
		{"role", "activity_log", `NEW.issue_id = '%s' AND NEW.action = 'workflow_role' AND NEW.details->>'dispatch_decision_id' IS NOT NULL`},
		{"queue", "agent_task_queue", `NEW.issue_id = '%s' AND NEW.context ? 'workflow_failover'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, issueID, rolesBefore := failoverFixtureWithHistory(t, "fix(router): v9 "+tc.name+" "+workflowTestSuffix())
			t.Cleanup(func() {
				testPool.Exec(context.Background(), `DELETE FROM issue_handoff_dispatch WHERE issue_id = $1`, issueID)
			})
			drop := injectInsertFailure(t, tc.name, tc.table, fmt.Sprintf(tc.when, issueID))
			var resp IssueResponse
			updateIssueForTest(t, issueID, map[string]any{"status": "in_progress"}).Want(http.StatusOK).JSON(&resp)

			if resp.RunOutcome == nil || resp.RunOutcome.Status != DispatchBlocked || resp.RunOutcome.ReasonCode != ReasonInternalError {
				t.Fatalf("run_outcome = %+v, want status %s reason %s", resp.RunOutcome, DispatchBlocked, ReasonInternalError)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
				t.Fatalf("tasks after failed enqueue = %d, want 0 (no anonymous or partial run)", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID); n != rolesBefore {
				t.Fatalf("workflow_role rows %d -> %d, the role row must roll back with its task", rolesBefore, n)
			}
			d, ok := loadDecision(t, issueID)
			if !ok || d.Selected != c.googleAuthor {
				t.Fatalf("committed decision = %+v ok=%v, want selected %s", d, ok, c.googleAuthor)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_failover' AND details->>'dispatch_decision_id' = $2`, issueID, d.ID); n != 1 {
				t.Fatalf("workflow_failover activity = %d, want 1", n)
			}
			var sticky string
			dbfx.QueryRow(t, `SELECT assignee_id::text FROM issue_step_assignee WHERE issue_id = $1 AND status_key = '$author'`, issueID).Scan(&sticky)
			if sticky != c.googleAuthor {
				t.Fatalf("sticky author = %s, want the committed handoff target %s", sticky, c.googleAuthor)
			}
			intent := wantOneIntent(t, issueID)
			if intent.State != "pending" || intent.TaskID != "" {
				t.Fatalf("intent after failed enqueue = %+v, want one pending intent with no task", intent)
			}

			drop()
			dueIntent(t, intent.ID)
			sweepHandoffs()
			sweepHandoffs()

			after := wantOneIntent(t, issueID)
			if after.ID != intent.ID || after.State != "dispatched" || after.TaskID == "" {
				t.Fatalf("intent after the sweep = %+v, want the same intent dispatched with a task", after)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 1 {
				t.Fatalf("tasks after two sweeps = %d, want exactly 1", n)
			}
			var taskAgent string
			dbfx.QueryRow(t, `SELECT agent_id::text FROM agent_task_queue WHERE id = $1`, after.TaskID).Scan(&taskAgent)
			if taskAgent != c.googleAuthor {
				t.Fatalf("recovered task agent = %s, want %s", taskAgent, c.googleAuthor)
			}
			if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
				t.Fatalf("recovered task decision = %q, want the original decision %s", got, d.ID)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role' AND details->>'dispatch_decision_id' = $2`, issueID, d.ID); n != 1 {
				t.Fatalf("role rows carrying the original decision = %d, want 1", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM workflow_dispatch_decision WHERE issue_id = $1`, issueID); n != 1 {
				t.Fatalf("decisions after recovery = %d, want 1 (no new selection)", n)
			}
			logFailoverReadback(t, "v9-update-recovery-"+tc.name, issueID)
		})
	}
}

// V9 (workflow-edge path): the move and its run share one transaction, so a role
// or attributed-queue insert failure rolls the whole move back and a fresh
// attempt commits one attributed task.
func TestWorkflowFailoverAcceptanceV9EdgeMoveRollsBackOnRoleOrQueueFailure(t *testing.T) {
	for _, tc := range []struct{ name, table, when string }{
		{"role", "activity_log", `NEW.issue_id = '%s' AND NEW.action = 'workflow_role' AND NEW.details->>'dispatch_decision_id' IS NOT NULL`},
		{"queue", "agent_task_queue", `NEW.issue_id = '%s' AND NEW.context ? 'workflow_failover'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newAcceptanceAuthorCase(t, nil)
			setColumnHandoff(t, c.projectID, "in_review", map[string]any{
				"handler": map[string]any{"type": "author"}, "instructions": "Fix review findings.",
			}).Want(http.StatusOK)
			seedProviderBreaker(t, "anthropic", "open")
			ctx := context.Background()
			issueID := dbfx.Issue(t, "fix(router): v9 edge "+tc.name+" "+workflowTestSuffix(), testutil.Cols{"project_id": c.projectID, "status": "in_progress"})
			seedStickyAuthor(t, issueID, c.anthropicAuthor)
			rolesBefore := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID)
			revBefore := issueRevision(t, issueID)

			move := func() error {
				issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
				if err != nil {
					t.Fatal(err)
				}
				tx, err := testHandler.TxStarter.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				m, err := testHandler.moveIssueOnEdgeTx(ctx, testHandler.Queries.WithTx(tx), issue, "in_review", "ci_green_advance", nil, true, nil)
				if err != nil {
					return err
				}
				if err := tx.Commit(ctx); err != nil {
					return err
				}
				m.AfterCommit(ctx)
				return nil
			}
			drop := injectInsertFailure(t, "edge"+tc.name, tc.table, fmt.Sprintf(tc.when, issueID))
			if err := move(); err == nil {
				t.Fatalf("edge move with a failing %s insert committed", tc.name)
			}
			if st, _, id := issueStatusAndAssignee(t, issueID); st != "in_progress" || id == c.googleAuthor {
				t.Fatalf("state after rollback = (%s,%s), want unchanged in_progress", st, id)
			}
			if rev := issueRevision(t, issueID); rev != revBefore {
				t.Fatalf("revision %d -> %d, want rolled back", revBefore, rev)
			}
			if _, ok := loadDecision(t, issueID); ok {
				t.Fatal("decision row survived the rollback")
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 0 {
				t.Fatalf("tasks after rollback = %d, want 0", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action IN ('workflow_failover','workflow_role') AND created_at > now() - interval '1 hour' AND details->>'agent_id' IS DISTINCT FROM $2`, issueID, c.anthropicAuthor); n != 0 {
				t.Fatalf("failover/role residue after rollback = %d", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'workflow_role'`, issueID); n != rolesBefore {
				t.Fatalf("workflow_role rows %d -> %d", rolesBefore, n)
			}
			drop()
			if err := move(); err != nil {
				t.Fatalf("fresh edge move: %v", err)
			}
			d, ok := loadDecision(t, issueID)
			if !ok || d.Selected != c.googleAuthor || d.Step != "in_review" {
				t.Fatalf("edge decision = %+v ok=%v, want in_review -> %s", d, ok, c.googleAuthor)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID); n != 1 {
				t.Fatalf("tasks after retry = %d, want 1", n)
			}
			if got := taskDecisionID(t, issueID, c.googleAuthor); got != d.ID {
				t.Fatalf("edge task decision = %q, want %s", got, d.ID)
			}
		})
	}
}

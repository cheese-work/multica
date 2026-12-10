package handler

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

type blockedInReviewFixture struct {
	projectID   string
	workflowID  string
	issueID     string
	authorID    string
	reviewerID  string
	sameLabID   string
	blockedTask string
	headSHA     string
}

func newBlockedInReviewFixture(t *testing.T) blockedInReviewFixture {
	t.Helper()
	seedTestCatalog(t)
	if dbfx.Count(t, `SELECT count(*) FROM issue_status WHERE workspace_id = $1 AND key = 'agent_review'`, testWorkspaceID) == 0 {
		createTestCustomStatus(t, "agent_review", "started")
	}
	suffix := workflowTestSuffix()
	headSHA := "89abd2d3682d599bf0854facbf6ff4c52c538282"

	googleRuntime := dbfx.Runtime(t, "blocked-gate-google-"+suffix, testutil.Cols{"provider": "agy"})
	claudeRuntime := dbfx.Runtime(t, "blocked-gate-claude-"+suffix, testutil.Cols{"provider": "claude"})

	authorID := createHandlerTestAgent(t, "blocked-gate-author-"+suffix, nil)
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1, model = 'gemini-4-hydrogen-high' WHERE id = $2`, googleRuntime, authorID)

	reviewerID := createHandlerTestAgent(t, "blocked-gate-reviewer-"+suffix, nil)
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1, model = 'claude-opus-4-5' WHERE id = $2`, claudeRuntime, reviewerID)

	sameLabID := createHandlerTestAgent(t, "blocked-gate-samelab-"+suffix, nil)
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $1, model = 'gemini-4-neon-high' WHERE id = $2`, googleRuntime, sameLabID)

	runtimeID := googleRuntime

	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo", "edges": []map[string]any{
			{"to": "in_progress", "guard": "agent_done"},
		}},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": authorID}, "instructions": "Implement it.", "edges": []map[string]any{
			{"to": "agent_review", "guard": "agent_done"},
			{"to": "in_review", "guard": "agent_done"},
			{"to": "blocked", "guard": "agent_done"},
		}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": reviewerID}, "instructions": "Review it.", "edges": []map[string]any{
			{"to": "in_review", "guard": "agent_verdict(PASS)"},
			{"to": "in_progress", "guard": "agent_verdict(CHANGES)"},
			{"to": "blocked", "guard": "agent_done"},
		}},
		{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": testUserID}, "instructions": "Human merge."},
		{"status_key": "blocked", "handler": map[string]any{"type": "agent", "id": authorID}, "instructions": "Unblock.", "edges": []map[string]any{
			{"to": "in_progress", "guard": "agent_done"},
			{"to": "done", "guard": "pr.all_merged"},
			{"to": "done", "guard": "agent_done"},
		}},
	}
	wf := createTestWorkflowSteps(t, "Blocked Gate "+suffix, steps)
	projectID := createWorkflowTestProject(t, "Blocked Gate Project "+suffix)
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	issueID := dbfx.Issue(t, "feat(gate): blocked to in_review "+suffix, testutil.Cols{
		"project_id": projectID, "status": "blocked", "assignee_type": "agent", "assignee_id": authorID,
	})
	authorTask := dbfx.Task(t, authorID, testutil.Cols{
		"issue_id": issueID, "runtime_id": runtimeID, "status": "completed", "workflow_step": "in_progress", "completed_at": testutil.Raw("now()"),
	})
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('task_id', $3::text, 'role', 'author', 'status', 'in_progress'))`,
		testWorkspaceID, issueID, authorTask)

	blockedTask := dbfx.Task(t, authorID, testutil.Cols{
		"issue_id": issueID, "runtime_id": runtimeID, "status": "running", "workflow_step": "blocked",
		"started_at": testutil.Raw("now()"), "originator_user_id": testUserID, "accountable_user_id": testUserID,
	})

	installID := time.Now().UnixNano()%9000000 + 1000000
	prID := dbfx.Insert(t, "github_pull_request", testutil.Cols{
		"workspace_id": testWorkspaceID, "installation_id": installID,
		"repo_owner": "acme", "repo_name": "multica", "pr_number": int32(installID % 100000),
		"title": "PR for blocked gate", "state": "open",
		"html_url":      fmt.Sprintf("https://github.com/acme/multica/pull/%d", installID%100000),
		"pr_created_at": testutil.Raw("now()"), "pr_updated_at": testutil.Raw("now()"),
		"head_sha": headSHA, "snapshot_head_sha": headSHA,
		"snapshot_fetched_at": testutil.Raw("now()"), "checks_rollup_state": "SUCCESS",
	})
	dbfx.InsertNoID(t, "issue_pull_request", testutil.Cols{"issue_id": issueID, "pull_request_id": prID}, "issue_id = $1 AND pull_request_id = $2", issueID, prID)

	return blockedInReviewFixture{
		projectID: projectID, workflowID: wf.ID, issueID: issueID,
		authorID: authorID, reviewerID: reviewerID, sameLabID: sameLabID,
		blockedTask: blockedTask, headSHA: headSHA,
	}
}

func (f blockedInReviewFixture) postReviewerComment(t *testing.T, agentID, step, role, content string, at time.Time) string {
	t.Helper()
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID)
	task := dbfx.Task(t, agentID, testutil.Cols{
		"issue_id": f.issueID, "runtime_id": runtimeID, "status": "completed", "workflow_step": step, "completed_at": at,
	})
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'workflow_role', jsonb_build_object('task_id', $3::text, 'role', $4::text, 'status', $5::text))`,
		testWorkspaceID, f.issueID, task, role, step)
	return dbfx.Insert(t, "comment", testutil.Cols{
		"workspace_id": testWorkspaceID, "issue_id": f.issueID,
		"author_type": "agent", "author_id": agentID, "content": content, "type": "comment",
		"created_at": at, "updated_at": at, "source_task_id": task,
	})
}

func (f blockedInReviewFixture) recordPassActivity(t *testing.T, agentID, headSHA string, at time.Time) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
		VALUES ($1, $2, 'agent', $3, 'review_passed', jsonb_build_object('findings', '[]', 'head_sha', $4::text), $5)`,
		testWorkspaceID, f.issueID, agentID, headSHA, at)
}

func TestBlockedToInReviewAtomicAllowedWithVerifiedReviewComment(t *testing.T) {
	f := newBlockedInReviewFixture(t)
	// Exact CHE-11806 Opus comment shape when agent_review -> blocked moved via agent_done.
	comment := fmt.Sprintf("**Verdict: PASS (logic). Moved to `blocked` (step 7): flaky test re-running.** Signer: reviewer (Anthropic).\n**Confidence:** 90%%.\n**Head SHA:** `%s`", f.headSHA)
	f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", comment, time.Now().Add(-time.Minute))

	agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	status, typ, id := issueStatusAndAssignee(t, f.issueID)
	if status != "in_review" || typ != "member" || id != testUserID {
		t.Fatalf("after atomic blocked -> in_review: status=%q assignee=(%s,%s), want in_review/(member,%s)", status, typ, id, testUserID)
	}
}

func TestBlockedToInReviewAtomicAllowedWithReviewPassedActivity(t *testing.T) {
	f := newBlockedInReviewFixture(t)
	f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))

	agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusOK)

	if status, _, _ := issueStatusAndAssignee(t, f.issueID); status != "in_review" {
		t.Fatalf("status = %q, want in_review", status)
	}
}

func TestBlockedToInReviewRefusedWhenGatePreconditionsFail(t *testing.T) {
	cases := map[string]func(t *testing.T, f blockedInReviewFixture){
		"missing cross-lab PASS": func(t *testing.T, f blockedInReviewFixture) {},
		"same-lab reviewer PASS": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.sameLabID, "agent_review", "reviewer", "**Verdict: PASS** — head `"+f.headSHA+"`", time.Now().Add(-time.Minute))
		},
		"author self-PASS": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.authorID, "agent_review", "reviewer", "**Verdict: PASS** — head `"+f.headSHA+"`", time.Now().Add(-time.Minute))
		},
		"PASS on stale head SHA": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", "**Verdict: PASS** — head `deadbeef`", time.Now().Add(-time.Minute))
		},
		"PASS withdrawn by later CHANGES": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", "**Verdict: PASS** — head `"+f.headSHA+"`", time.Now().Add(-2*time.Minute))
			f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", "Verdict: CHANGES\nHead SHA: "+f.headSHA, time.Now().Add(-time.Minute))
		},
		"draft PR": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))
			dbfx.Exec(t, `UPDATE github_pull_request SET state = 'draft' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID)
		},
		"failing CI check": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))
			dbfx.Exec(t, `UPDATE github_pull_request SET checks_rollup_state = 'FAILURE' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID)
		},
		"stale checks snapshot": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))
			dbfx.Exec(t, `UPDATE github_pull_request SET snapshot_head_sha = 'oldhead' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID)
		},
		"delivery stop line on issue": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))
			dbfx.Exec(t, `UPDATE issue SET description = $2 WHERE id = $1`, f.issueID, cheeseStopPrefix+" 01a0.")
		},
		"author lab unknown": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))
			unknownRuntime := dbfx.Runtime(t, "blocked-gate-unknown-"+workflowTestSuffix(), testutil.Cols{"provider": "unknown"})
			dbfx.Exec(t, `UPDATE agent SET runtime_id = $1, model = 'mystery-model' WHERE id = $2`, unknownRuntime, f.authorID)
			dbfx.Exec(t, `UPDATE agent_task_queue SET runtime_id = $1 WHERE issue_id = $2 AND agent_id = $3`, unknownRuntime, f.issueID, f.authorID)
		},
	}

	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newBlockedInReviewFixture(t)
			setup(t, f)
			agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusBadRequest)
			if status, _, _ := issueStatusAndAssignee(t, f.issueID); status != "blocked" {
				t.Fatalf("status = %q after refused transition, want blocked", status)
			}
		})
	}
}

func TestNonGateMultiHopFromBlockedStaysFenced(t *testing.T) {
	f := newBlockedInReviewFixture(t)
	f.recordPassActivity(t, f.reviewerID, f.headSHA, time.Now().Add(-time.Minute))

	// Direct non-gate jump blocked -> agent_review has no edge and is not the verified in_review gate.
	agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "agent_review"}).Want(http.StatusBadRequest)

	// Hand off blocked -> in_progress to another agent, then try a second hop in the same run.
	otherAuthor := createHandlerTestAgent(t, "blocked-other-author-"+workflowTestSuffix(), nil)
	dbfx.Exec(t, `UPDATE issue_workflow SET steps = jsonb_set(steps, '{2,handler}', jsonb_build_object('type','agent','id',$2::text)) WHERE id = $1`, f.workflowID, otherAuthor)

	agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_progress"}).Want(http.StatusOK)
	// Same outgoing run (whose workflow_step remained "blocked") must still be refused with 409 workflow_step_moved.
	body := agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusConflict).Map()
	if body["code"] != "workflow_step_moved" {
		t.Fatalf("second hop error code = %v, want workflow_step_moved", body["code"])
	}
}

func (f blockedInReviewFixture) detachPRs(t *testing.T) {
	t.Helper()
	dbfx.Exec(t, `DELETE FROM issue_pull_request WHERE issue_id = $1`, f.issueID)
}

func (f blockedInReviewFixture) setPRState(t *testing.T, state string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE github_pull_request SET state = $2 WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID, state)
}

func (f blockedInReviewFixture) openDecision(t *testing.T, status string) {
	t.Helper()
	var rid string
	dbfx.QueryRow(t, `INSERT INTO decision_request (workspace_id, issue_id, asking_agent_id, human_user_id, chat_session_id, ask, ask_json, escalation_class, status, origin)
		VALUES ($1, $2, $3, $4, gen_random_uuid(), 'Pick', '{"options":[{"label":"Proceed"},{"label":"Hold"}]}', 'reversible', $5, 'asked') RETURNING id::text`,
		testWorkspaceID, f.issueID, f.authorID, testUserID, status).Scan(&rid)
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM decision_request WHERE id = $1`, rid) })
}

const headlessPass = "**Verdict: PASS (ops).** Cross-lab review of the readback; no PR in scope.\n**Confidence:** 90%."

// CHE-12129: a non-PR ops issue and a post-merge ops issue have no open PR to
// gate on, so the verified cross-lab PASS alone opens blocked -> in_review.
func TestBlockedToInReviewNoOpenPRAllowedWithVerifiedPass(t *testing.T) {
	type setup func(t *testing.T, f blockedInReviewFixture)
	passes := map[string]setup{
		"activity verdict": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.reviewerID, "", time.Now().Add(-time.Minute))
		},
		"reviewer-task comment verdict without head": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", headlessPass, time.Now().Add(-time.Minute))
		},
	}
	shapes := map[string]setup{
		"zero linked PRs": func(t *testing.T, f blockedInReviewFixture) { f.detachPRs(t) },
		"all linked PRs merged": func(t *testing.T, f blockedInReviewFixture) {
			f.setPRState(t, "merged")
		},
		"answered decision does not block": func(t *testing.T, f blockedInReviewFixture) {
			f.detachPRs(t)
			f.openDecision(t, "answered")
		},
	}
	for shape, prep := range shapes {
		for pass, verdict := range passes {
			t.Run(shape+"/"+pass, func(t *testing.T) {
				f := newBlockedInReviewFixture(t)
				prep(t, f)
				verdict(t, f)
				agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusOK)
				if status, _, _ := issueStatusAndAssignee(t, f.issueID); status != "in_review" {
					t.Fatalf("status = %q, want in_review", status)
				}
			})
		}
	}
}

func TestBlockedToInReviewNoOpenPRRefusedWhenGatePreconditionsFail(t *testing.T) {
	pass := func(t *testing.T, f blockedInReviewFixture) {
		f.recordPassActivity(t, f.reviewerID, "", time.Now().Add(-time.Minute))
	}
	cases := map[string]func(t *testing.T, f blockedInReviewFixture){
		"no verdict at all": func(t *testing.T, f blockedInReviewFixture) {},
		"same-lab reviewer PASS activity": func(t *testing.T, f blockedInReviewFixture) {
			f.recordPassActivity(t, f.sameLabID, "", time.Now().Add(-time.Minute))
		},
		"same-lab reviewer PASS comment": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.sameLabID, "agent_review", "reviewer", headlessPass, time.Now().Add(-time.Minute))
		},
		"author self-PASS comment": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.authorID, "agent_review", "reviewer", headlessPass, time.Now().Add(-time.Minute))
		},
		"latest verdict CHANGES (activity)": func(t *testing.T, f blockedInReviewFixture) {
			pass(t, f)
			dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details)
				VALUES ($1, $2, 'agent', $3, 'review_changes_requested', jsonb_build_object('findings', '[]'))`, testWorkspaceID, f.issueID, f.reviewerID)
		},
		"PASS withdrawn by later CHANGES comment": func(t *testing.T, f blockedInReviewFixture) {
			f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", headlessPass, time.Now().Add(-2*time.Minute))
			f.postReviewerComment(t, f.reviewerID, "agent_review", "reviewer", "**Verdict: CHANGES.** Readback missing.", time.Now().Add(-time.Minute))
		},
		"open P1 finding": func(t *testing.T, f blockedInReviewFixture) {
			dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
				VALUES ($1, $2, 'agent', $3, 'review_passed', jsonb_build_object('findings', '[{"severity":"P1","summary":"x"}]', 'head_sha', ''), now() - interval '1 minute')`,
				testWorkspaceID, f.issueID, f.reviewerID)
		},
		"PASS voided by return to in_progress": func(t *testing.T, f blockedInReviewFixture) {
			pass(t, f)
			dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details)
				VALUES ($1, $2, 'system', 'status_changed', jsonb_build_object('from', 'blocked', 'to', 'in_progress'))`, testWorkspaceID, f.issueID)
		},
		"delivery stop line on issue": func(t *testing.T, f blockedInReviewFixture) {
			pass(t, f)
			dbfx.Exec(t, `UPDATE issue SET description = $2 WHERE id = $1`, f.issueID, cheeseStopPrefix+" 01a0.")
		},
		"open decision request": func(t *testing.T, f blockedInReviewFixture) {
			pass(t, f)
			f.openDecision(t, "open")
		},
		"closed unmerged PR closed after the PASS": func(t *testing.T, f blockedInReviewFixture) {
			pass(t, f)
			f.setPRState(t, "closed")
			dbfx.Exec(t, `UPDATE github_pull_request SET pr_updated_at = now() WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID)
		},
	}
	for name, setup := range cases {
		for _, shape := range []string{"zero PRs", "merged PR"} {
			if shape == "zero PRs" && name == "closed unmerged PR closed after the PASS" {
				continue // needs a linked PR
			}
			t.Run(name+"/"+shape, func(t *testing.T) {
				f := newBlockedInReviewFixture(t)
				if shape == "zero PRs" {
					f.detachPRs(t)
				} else {
					f.setPRState(t, "merged")
				}
				setup(t, f)
				agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusBadRequest)
				if status, _, _ := issueStatusAndAssignee(t, f.issueID); status != "blocked" {
					t.Fatalf("status = %q after refused transition, want blocked", status)
				}
			})
		}
	}
}

func TestBlockedToInReviewClosedUnmergedPRAllowedWhenPassPostdatesClose(t *testing.T) {
	f := newBlockedInReviewFixture(t)
	f.setPRState(t, "closed")
	dbfx.Exec(t, `UPDATE github_pull_request SET pr_updated_at = now() - interval '1 hour' WHERE id IN (SELECT pull_request_id FROM issue_pull_request WHERE issue_id = $1)`, f.issueID)
	f.recordPassActivity(t, f.reviewerID, "", time.Now().Add(-time.Minute))
	agentUpdateIssue(t, f.issueID, f.authorID, f.blockedTask, map[string]any{"status": "in_review"}).Want(http.StatusOK)
	if status, _, _ := issueStatusAndAssignee(t, f.issueID); status != "in_review" {
		t.Fatalf("status = %q, want in_review", status)
	}
}

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-7668: the intake_simple and qa_proof entry guards, through the status write.

func intakeSteps(mode string) []map[string]any {
	g := gate("intake_simple", mode)
	g["param"] = "1"
	return []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "entry": []map[string]any{g}},
		{"status_key": "blocked"},
	}
}

func qaSteps(mode string) []map[string]any {
	return []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress"},
		{"status_key": "in_review", "entry": []map[string]any{gate("qa_proof", mode)}},
		{"status_key": "blocked"},
	}
}

const simpleIntakeComment = "Intake\nEstimate: 1h\nRepos: 1\nSchema change: no\nSecurity change: no\nHuman decision: no"

func addGateComment(t *testing.T, issueID, authorType, authorID, content, at string) {
	t.Helper()
	dbfx.Insert(t, "comment", testutil.Cols{"issue_id": issueID, "workspace_id": testWorkspaceID, "author_type": authorType, "author_id": authorID, "content": content, "created_at": at})
}

// markEntered stores the move that put the issue on its current step.
func markEntered(t *testing.T, issueID, status, at string) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details, created_at) VALUES ($1,$2,'member','status_changed',jsonb_build_object('from','todo','to',$3::text),$4)`,
		testWorkspaceID, issueID, status, at)
}

func intakeCalls(t *testing.T, issueID string) (n int, call, estimate string) {
	t.Helper()
	n = activityCount(t, issueID, "intake_call")
	if n > 0 {
		dbfx.QueryRow(t, `SELECT details->>'call', COALESCE(details->>'estimate','') FROM activity_log WHERE issue_id=$1 AND action='intake_call' ORDER BY created_at DESC, id DESC LIMIT 1`, issueID).Scan(&call, &estimate)
	}
	return n, call, estimate
}

func TestIntakeSimpleGateBlocksAndLogsRejected(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 7668001, intakeSteps("block"))
	c.enter(t, "todo")
	addGateComment(t, c.issueID, "member", testUserID, "Intake\nEstimate: 3h\nRepos: 1\nSchema change: no\nSecurity change: no\nHuman decision: no", "2026-01-01T00:00:00Z")

	res := testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_progress"}), "id", c.issueID)))
	res.Want(http.StatusConflict)
	if got := failedGuards(t, res); len(got) != 1 || got[0] != "intake_simple" {
		t.Fatalf("failed guards = %v; body %s", got, res.Text())
	}
	wantIssueStatus(t, c.issueID, "todo")
	if n, call, est := intakeCalls(t, c.issueID); n != 1 || call != "rejected" || est != "3h" {
		t.Fatalf("intake_call rows=%d call=%q estimate=%q, want one rejected 3h even though the write was refused", n, call, est)
	}
}

func TestIntakeSimpleGatePassesASimpleIssue(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 7668002, intakeSteps("block"))
	c.enter(t, "todo")
	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), simpleIntakeComment, "2026-01-01T00:00:00Z")

	testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_progress"}), "id", c.issueID))).Want(http.StatusOK)
	wantIssueStatus(t, c.issueID, "in_progress")
	if n, call, est := intakeCalls(t, c.issueID); n != 1 || call != "simple" || est != "1h" {
		t.Fatalf("intake_call rows=%d call=%q estimate=%q, want one simple 1h", n, call, est)
	}
}

func TestIntakeSimpleGateReadsTheIssueDescriptionAndNewestComment(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 7668003, intakeSteps("block"))
	c.enter(t, "todo")
	dbfx.Exec(t, `UPDATE issue SET description=$2 WHERE id=$1`, c.issueID, "Estimate: 5h\nRepos: 1\nSchema change: no\nSecurity change: no\nHuman decision: no")
	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), "Estimate: 1h", "2026-01-01T00:00:00Z")

	testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_progress"}), "id", c.issueID))).Want(http.StatusOK)
}

func TestIntakeSimpleGateOpenDecisionRequestFails(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 7668004, intakeSteps("block"))
	c.enter(t, "todo")
	addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), simpleIntakeComment, "2026-01-01T00:00:00Z")
	session := dbfx.ChatSession(t, handlerTestAgentID(t), testutil.Cols{"creator_id": testUserID})
	id := dbfx.Insert(t, "decision_request", testutil.Cols{"workspace_id": testWorkspaceID, "issue_id": c.issueID, "asking_agent_id": handlerTestAgentID(t), "human_user_id": testUserID, "chat_session_id": session, "ask": "Pick?", "escalation_class": "reversible", "origin": "asked", "status": "open"})
	t.Cleanup(func() { dbfx.Exec(t, `DELETE FROM decision_request WHERE id=$1`, id) })

	res := testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_progress"}), "id", c.issueID)))
	res.Want(http.StatusConflict)
	if n, call, _ := intakeCalls(t, c.issueID); n != 1 || call != "rejected" {
		t.Fatalf("intake_call rows=%d call=%q, want one rejected", n, call)
	}
}

func TestIntakeSimpleGateModes(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for i, tc := range []struct {
		mode      string
		want      int
		wantCalls int
		warnings  int
	}{
		{"off", http.StatusOK, 0, 0},
		{"warn", http.StatusOK, 1, 1},
		{"block", http.StatusConflict, 1, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			c := newEdgeCase(t, int64(7668010+i), intakeSteps(tc.mode))
			c.enter(t, "todo")
			addGateComment(t, c.issueID, "agent", handlerTestAgentID(t), "Estimate: 1h\nRepos: 2\nSchema change: no\nSecurity change: no\nHuman decision: no", "2026-01-01T00:00:00Z")
			testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_progress"}), "id", c.issueID))).Want(tc.want)
			if n, _, _ := intakeCalls(t, c.issueID); n != tc.wantCalls {
				t.Fatalf("intake_call rows = %d, want %d", n, tc.wantCalls)
			}
			if n := activityCount(t, c.issueID, "entry_gate_warning"); n != tc.warnings {
				t.Fatalf("warning rows = %d, want %d", n, tc.warnings)
			}
		})
	}
}

func TestIntakeSimpleGateMemberOverride(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	c := newEdgeCase(t, 7668020, intakeSteps("block"))
	c.enter(t, "todo")
	addGateComment(t, c.issueID, "member", testUserID, "Estimate: 1h\nRepos: 2\nSchema change: no\nSecurity change: no\nHuman decision: no", "2026-01-01T00:00:00Z")

	putIssue(t, c.issueID, map[string]any{"status": "in_progress"}).Want(http.StatusConflict)
	putIssue(t, c.issueID, map[string]any{"status": "in_progress", "entry_gate_override_reason": "two repos, one is docs only"}).Want(http.StatusOK)
	if n := activityCount(t, c.issueID, "entry_gate_override"); n != 1 {
		t.Fatalf("override rows = %d, want 1", n)
	}
	if n, call, _ := intakeCalls(t, c.issueID); n != 2 || call != "rejected" {
		t.Fatalf("intake_call rows=%d call=%q: every evaluation writes one, both rejected", n, call)
	}
}

// setPostCloseWork sets the post_close_work metadata through the metadata
// endpoint, as the exiting agent in a run (byAgent) or as a member.
func setPostCloseWork(t *testing.T, issueID string, value any, byAgent bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"value": value})
	if err != nil {
		t.Fatal(err)
	}
	req := withURLParams(newRequest("PUT", "/api/issues/"+issueID+"/metadata/post_close_work", json.RawMessage(raw)), "id", issueID, "key", "post_close_work")
	if byAgent {
		req = asAgentTask(t, req)
	} else {
		req.Header.Set("X-Actor-Source", "interactive_jwt")
	}
	testutil.Call(t, testHandler.SetIssueMetadataKey, req).Want(http.StatusOK)
}

func qaWrite(t *testing.T, c edgeCase, actor ...func(*http.Request) *http.Request) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_review"}), "id", c.issueID)
	return testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, req))
}

func TestQAProofGate(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const entered = "2026-01-02T00:00:00Z"
	agent := handlerTestAgentID(t)
	for i, tc := range []struct {
		name  string
		setup func(t *testing.T, issueID string)
		want  int
	}{
		{"url proof and post_close_work", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "Done.\nQA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "none", true)
		}, http.StatusOK},
		{"fenced proof", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA:\n```\nok  github.com/x/y 0.4s\n```", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "docs follow-up", true)
		}, http.StatusOK},
		{"missing post_close_work", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
		}, http.StatusConflict},
		{"non-string post_close_work", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, 7, true)
		}, http.StatusConflict},
		{"post_close_work set by another actor", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "none", false)
		}, http.StatusConflict},
		{"post_close_work changed by another actor after the agent set it", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "none", true)
			setPostCloseWork(t, id, "deploy to C00", false)
		}, http.StatusConflict},
		{"post_close_work written without a recorded setter", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			dbfx.Exec(t, `UPDATE issue SET metadata=jsonb_build_object('post_close_work','none') WHERE id=$1`, id)
		}, http.StatusConflict},
		{"post_close_work set by the agent over another actor's value", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "none", false)
			setPostCloseWork(t, id, "docs follow-up", true)
		}, http.StatusOK},
		{"post_close_work set by the agent to the value another actor already set", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "none", false)
			setPostCloseWork(t, id, "none", true)
		}, http.StatusOK},
		{"QA before the step was entered", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "QA: https://example.com/run/1", "2026-01-01T01:00:00Z")
			setPostCloseWork(t, id, "none", true)
		}, http.StatusConflict},
		{"QA by another author", func(t *testing.T, id string) {
			addGateComment(t, id, "member", testUserID, "QA: https://example.com/run/1", "2026-01-02T01:00:00Z")
			setPostCloseWork(t, id, "none", true)
		}, http.StatusConflict},
		{"no QA at all", func(t *testing.T, id string) {
			setPostCloseWork(t, id, "none", true)
		}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newEdgeCase(t, int64(7668030+i), qaSteps("block"))
			c.enter(t, "in_progress")
			markEntered(t, c.issueID, "in_progress", entered)
			tc.setup(t, c.issueID)
			res := qaWrite(t, c)
			res.Want(tc.want)
			if tc.want == http.StatusConflict {
				if got := failedGuards(t, res); len(got) != 1 || got[0] != "qa_proof" {
					t.Fatalf("failed guards = %v; body %s", got, res.Text())
				}
				wantIssueStatus(t, c.issueID, "in_progress")
			}
		})
	}
}

func TestQAProofGateWarnAndOffAndOverride(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for i, tc := range []struct {
		mode string
		want int
	}{{"off", http.StatusOK}, {"warn", http.StatusOK}, {"block", http.StatusConflict}} {
		t.Run(tc.mode, func(t *testing.T) {
			c := newEdgeCase(t, int64(7668040+i), qaSteps(tc.mode))
			c.enter(t, "in_progress")
			qaWrite(t, c).Want(tc.want)
		})
	}
	c := newEdgeCase(t, 7668045, qaSteps("block"))
	c.enter(t, "in_progress")
	putIssue(t, c.issueID, map[string]any{"status": "in_review", "entry_gate_override_reason": "proof is in the PR"}).Want(http.StatusOK)
}

// CHE-12995: the red_proof entry guard, through the status write and through
// the PR-fact edges.

func redSteps(mode string) []map[string]any {
	return []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "entry": []map[string]any{gate("red_proof", mode)}},
		{"status_key": "agent_review"},
		{"status_key": "blocked"},
	}
}

func redWrite(t *testing.T, c edgeCase) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest("PUT", "/api/issues/"+c.issueID, map[string]any{"status": "in_progress"}), "id", c.issueID)
	return testutil.Call(t, testHandler.UpdateIssue, asAgentTask(t, req))
}

const redProofComment = "Reproduced.\nRED:\n```\n--- FAIL: TestX (0.01s)\n```\nBase: 3df5044a93"

func TestRedProofGate(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	createTestCustomStatus(t, "agent_review", "started")
	agent := handlerTestAgentID(t)
	for i, tc := range []struct {
		name  string
		from  string
		setup func(t *testing.T, issueID string)
		want  int
	}{
		{"no comment at all", "todo", func(t *testing.T, id string) {}, http.StatusConflict},
		{"RED line without the base sha", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "RED: https://example.com/run/1", "2026-01-02T01:00:00Z")
		}, http.StatusConflict},
		{"hex only in the artifact url", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "RED: https://ci.example.com/run/3df5044a93", "2026-01-02T01:00:00Z")
		}, http.StatusConflict},
		{"sha without a RED line", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "Base: 3df5044a93\nfails", "2026-01-02T01:00:00Z")
		}, http.StatusConflict},
		{"line and sha in different comments", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "RED: https://example.com/run/1", "2026-01-02T01:00:00Z")
			addGateComment(t, id, "agent", agent, "Base: 3df5044a93", "2026-01-02T01:01:00Z")
		}, http.StatusConflict},
		{"proof with a fenced block", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, redProofComment, "2026-01-02T01:00:00Z")
		}, http.StatusOK},
		{"proof with a url", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "RED: https://example.com/run/1\nBase: 3df5044a93", "2026-01-02T01:00:00Z")
		}, http.StatusOK},
		{"proof left by another author", "todo", func(t *testing.T, id string) {
			addGateComment(t, id, "member", testUserID, redProofComment, "2026-01-02T01:00:00Z")
		}, http.StatusOK},
		// A review return: agent_review -> in_progress. The proof is older than
		// the newest entry into the step, and the guard reads the whole history.
		{"review return with older proof", "agent_review", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, redProofComment, "2026-01-01T01:00:00Z")
			markEntered(t, id, "in_progress", "2026-01-02T00:00:00Z")
			markEntered(t, id, "agent_review", "2026-01-03T00:00:00Z")
		}, http.StatusOK},
		{"review return without proof", "agent_review", func(t *testing.T, id string) {
			markEntered(t, id, "agent_review", "2026-01-03T00:00:00Z")
		}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newEdgeCase(t, int64(12995010+i), redSteps("block"))
			c.enter(t, tc.from)
			tc.setup(t, c.issueID)
			res := redWrite(t, c)
			res.Want(tc.want)
			if tc.want == http.StatusConflict {
				if got := failedGuards(t, res); len(got) != 1 || got[0] != "red_proof" {
					t.Fatalf("failed guards = %v; body %s", got, res.Text())
				}
				wantIssueStatus(t, c.issueID, tc.from)
			} else {
				wantIssueStatus(t, c.issueID, "in_progress")
			}
		})
	}
}

func TestRedProofGateWarnAndOffAndOverride(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	createTestCustomStatus(t, "agent_review", "started")
	for i, tc := range []struct {
		mode string
		want int
	}{{"off", http.StatusOK}, {"warn", http.StatusOK}, {"block", http.StatusConflict}} {
		t.Run(tc.mode, func(t *testing.T) {
			c := newEdgeCase(t, int64(12995040+i), redSteps(tc.mode))
			c.enter(t, "todo")
			redWrite(t, c).Want(tc.want)
		})
	}
	c := newEdgeCase(t, 12995045, redSteps("block"))
	c.enter(t, "todo")
	putIssue(t, c.issueID, map[string]any{"status": "in_progress", "entry_gate_override_reason": "proof is in the PR"}).Want(http.StatusOK)
}

// The pr.checks_red edge sends an issue in review back to the fix step. It is a
// system move, which skips entry gates, so the move itself meets red_proof.
func TestRedProofGateHoldsOnThePRChecksRedEdge(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	agent := handlerTestAgentID(t)
	for i, tc := range []struct {
		name  string
		setup func(t *testing.T, issueID string)
		want  string
	}{
		{"no proof: stays in review", func(t *testing.T, id string) {}, "in_review"},
		{"hex only in the artifact: stays in review", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, "RED: https://ci.example.com/run/3df5044a93", "2026-01-01T01:00:00Z")
		}, "in_review"},
		{"old proof: moves to the fix step", func(t *testing.T, id string) {
			addGateComment(t, id, "agent", agent, redProofComment, "2026-01-01T01:00:00Z")
		}, "in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prNum := int32(129950 + i)
			installationID := int64(1299500 + i)
			c := newEdgeCase(t, installationID, []map[string]any{
				{"status_key": "in_progress", "entry": []map[string]any{gate("red_proof", "block")}},
				{"status_key": "in_review", "edges": []map[string]any{
					{"to": "in_progress", "guard": "pr.checks_red", "timeout": "72h", "on_timeout": "blocked"},
				}},
				{"status_key": "blocked"},
			})
			linkedPRForWakeup(t, c.fx, installationID, prNum, "edge-r")
			ctx := context.Background()
			if _, err := testPool.Exec(ctx, `UPDATE github_pull_request SET checks_rollup_state='FAILURE', snapshot_head_sha=head_sha WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum); err != nil {
				t.Fatal(err)
			}
			if _, err := testPool.Exec(ctx, `INSERT INTO github_pull_request_check_run (pr_id, head_sha, ordinal, name, status, conclusion, red_cause)
				SELECT id, head_sha, 0, 'backend-tests', 'completed', 'failure', 'pr' FROM github_pull_request WHERE workspace_id=$1 AND pr_number=$2`, testWorkspaceID, prNum); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, c.issueID)
			c.enter(t, "in_review")
			tickEdges(t)
			if got := c.status(t); got != tc.want {
				t.Fatalf("issue is %s, want %s", got, tc.want)
			}
		})
	}
}

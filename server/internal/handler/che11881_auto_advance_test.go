package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/integrations/ghsnapshot"
	"github.com/multica-ai/multica/server/internal/testutil"
)

type stubGitHubPRServer struct {
	mu                 sync.Mutex
	headSHA            string
	isDraft            bool
	mergeable          bool
	mergeStateStatus   string
	baseRef            string
	prAuthor           string
	files              []string
	labels             []string
	codeownersContent  string
	codeownersStatus   int
	requestedReviewers []string
	alreadyReviewing   []string
	undraftCalls       int
	failUndraft        bool
	failReviewRequest  bool
}

func newStubGitHubPRServer(headSHA string) *stubGitHubPRServer {
	return &stubGitHubPRServer{
		headSHA:           headSHA,
		isDraft:           true,
		mergeable:         true,
		mergeStateStatus:  "CLEAN",
		baseRef:           "main",
		prAuthor:          "author-bot",
		files:             []string{"server/internal/handler/app.go"},
		codeownersContent: "* @alice\n",
		codeownersStatus:  http.StatusOK,
	}
}

func (s *stubGitHubPRServer) handler(t *testing.T, installationID int64) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/app/installations/%d/access_tokens", installationID):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "ghs_test_token",
				"repositories": []map[string]any{{
					"name":  "widget",
					"owner": map[string]any{"login": "acme"},
				}},
			})
			return
		case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var req struct {
				Query     string            `json:"query"`
				Variables map[string]string `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.failUndraft {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"message":"graphql refused"}`))
				return
			}
			s.undraftCalls++
			s.isDraft = false
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"markPullRequestReadyForReview": map[string]any{
						"pullRequest": map[string]any{
							"id":      req.Variables["id"],
							"isDraft": false,
						},
					},
				},
			})
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/widget/pulls/") && strings.HasSuffix(r.URL.Path, "/files"):
			s.mu.Lock()
			defer s.mu.Unlock()
			out := make([]map[string]any, 0, len(s.files))
			for _, f := range s.files {
				out = append(out, map[string]any{"filename": f})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/widget/pulls/") && strings.HasSuffix(r.URL.Path, "/reviews"):
			s.mu.Lock()
			defer s.mu.Unlock()
			out := make([]map[string]any, 0, len(s.alreadyReviewing))
			for _, u := range s.alreadyReviewing {
				out = append(out, map[string]any{"user": map[string]any{"login": u}, "state": "COMMENTED"})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/acme/widget/pulls/") && strings.HasSuffix(r.URL.Path, "/requested_reviewers"):
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.failReviewRequest {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"review request failed"}`))
				return
			}
			var body struct {
				Reviewers     []string `json:"reviewers"`
				TeamReviewers []string `json:"team_reviewers"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.requestedReviewers = append(s.requestedReviewers, body.Reviewers...)
			for _, team := range body.TeamReviewers {
				s.requestedReviewers = append(s.requestedReviewers, "acme/"+team)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"requested_reviewers": body.Reviewers})
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/widget/pulls/"):
			s.mu.Lock()
			defer s.mu.Unlock()
			lbls := make([]map[string]any, 0, len(s.labels))
			for _, l := range s.labels {
				lbls = append(lbls, map[string]any{"name": l})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"node_id":             "PR_kwDO12345",
				"state":               "open",
				"draft":               s.isDraft,
				"mergeable":           s.mergeable,
				"mergeable_state":     s.mergeStateStatus,
				"head":                map[string]any{"sha": s.headSHA},
				"base":                map[string]any{"ref": s.baseRef},
				"user":                map[string]any{"login": s.prAuthor},
				"labels":              lbls,
				"requested_reviewers": []any{},
				"requested_teams":     []any{},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widget/contents/.github/CODEOWNERS":
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.codeownersStatus != http.StatusOK {
				w.WriteHeader(s.codeownersStatus)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(s.codeownersContent))
			return
		case r.Method == http.MethodGet && (r.URL.Path == "/repos/acme/widget/contents/CODEOWNERS" || r.URL.Path == "/repos/acme/widget/contents/docs/CODEOWNERS"):
			w.WriteHeader(http.StatusNotFound)
			return
		default:
			http.NotFound(w, r)
		}
	}
}

type autoAdvanceFixture struct {
	fx             prMergeWebhookFixture
	projectID      string
	workflowID     string
	authorAgent    string
	reviewerAgent  string
	reviewerTaskID string
	mergedAgent    string
	installationID int64
	prNumber       int32
	stub           *stubGitHubPRServer
}

func newAutoAdvanceFixture(t *testing.T, installationID int64, prNumber int32, headSHA string, inReviewAgent bool) autoAdvanceFixture {
	t.Helper()
	seedTestCatalog(t)
	createTestCustomStatus(t, "agent_review", "started")
	createTestCustomStatus(t, "merged", "started")

	fx := newPRMergeWebhookFixture(t, installationID)
	// Point githubAPIBase to our stub GitHub API server + configure App key.
	stub := newStubGitHubPRServer(headSHA)
	pemBytes, _ := generateTestRSAKeyPEM(t)
	t.Setenv("GITHUB_APP_ID", "22222")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pemBytes))
	srv := httptest.NewServer(stub.handler(t, installationID))
	t.Cleanup(srv.Close)
	oldBase := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { githubAPIBase = oldBase })

	// Create cross-lab author (google / gemini) and reviewer (anthropic / claude) + merged handler.
	authorAgent := createHandlerTestAgent(t, "auto-adv-author-"+workflowTestSuffix(), nil)
	dbfx.Exec(t, `UPDATE agent SET model = 'gemini-2.5-pro' WHERE id = $1`, authorAgent)
	reviewerAgent := createHandlerTestAgent(t, "auto-adv-reviewer-"+workflowTestSuffix(), nil)
	dbfx.Exec(t, `UPDATE agent SET model = 'claude-opus-4-6' WHERE id = $1`, reviewerAgent)
	mergedAgent := createHandlerTestAgent(t, "auto-adv-merged-"+workflowTestSuffix(), nil)

	inReviewStep := map[string]any{
		"status_key": "in_review",
		"handler":    map[string]any{"type": "member", "id": testUserID},
		"edges": []map[string]any{
			{"to": "merged", "guard": "pr.merged", "timeout": "336h", "on_timeout": "blocked"},
		},
	}
	if inReviewAgent {
		mergerAgent := createHandlerTestAgent(t, "auto-adv-merger-"+workflowTestSuffix(), nil)
		inReviewStep["handler"] = map[string]any{"type": "agent", "id": mergerAgent}
	}

	steps := []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "todo"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "agent", "id": authorAgent}, "edges": []map[string]any{
			{"to": "agent_review", "guard": "pr.checks_green", "timeout": "336h", "on_timeout": "blocked"},
			{"to": "agent_review", "guard": "agent_done"},
		}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "reviewer", "id": reviewerAgent}, "edges": []map[string]any{
			{"to": "in_review", "guard": "agent_verdict(PASS)"},
			{"to": "in_progress", "guard": "agent_verdict(CHANGES)"},
		}},
		inReviewStep,
		{"status_key": "merged", "handler": map[string]any{"type": "agent", "id": mergedAgent}, "edges": []map[string]any{
			{"to": "done", "guard": "agent_done"},
		}},
		{"status_key": "blocked"},
		{"status_key": "done"},
	}
	setWorkspacePRMergeStatusForTest(t, "none")
	wf := createTestWorkflowSteps(t, "Auto advance "+workflowTestSuffix(), steps)
	projectID := createWorkflowTestProject(t, "Auto advance project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID}).Want(http.StatusOK)

	dbfx.Exec(t, `UPDATE issue SET project_id=$2, status='in_progress', assignee_type='agent', assignee_id=$3, creator_type='member', creator_id=$4, requested_by_id=$4 WHERE id=$1`,
		fx.child.ID, projectID, authorAgent, testUserID)

	runtimeID := handlerTestRuntimeID(t)
	// Seed author task on in_progress so IssueAuthors identifies authorAgent.
	dbfx.Task(t, authorAgent, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": fx.child.ID, "status": "completed", "workflow_step": "in_progress",
	})
	// Seed completed/running reviewer task so VerifiedSigners accepts its verdict comment.
	reviewerTaskID := dbfx.Task(t, reviewerAgent, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": fx.child.ID, "status": "completed", "workflow_step": "agent_review",
	})

	// Seed linked draft PR with an earlier updated_at so simulated 2026-04-29 webhooks are not rejected as out-of-order.
	pr := linkedPRForWakeup(t, fx, installationID, prNumber, headSHA)
	dbfx.Exec(t, `UPDATE github_pull_request SET state = 'draft', snapshot_base_ref = 'main', base_ref = 'main', default_branch = 'main', pr_updated_at = '2026-04-28T00:00:00Z' WHERE id = $1`, pr.ID)
	dbfx.Exec(t, `UPDATE workspace SET settings = COALESCE(settings,'{}'::jsonb) || jsonb_build_object('github_review_authors', jsonb_build_object($2::text, $3::text)) WHERE id = $1`,
		testWorkspaceID, fmt.Sprintf("acme/widget#%d", prNumber), authorAgent)

	setWorkspacePRWakeSetting(t, "github_enabled", true)

	return autoAdvanceFixture{
		fx:             fx,
		projectID:      projectID,
		workflowID:     wf.ID,
		authorAgent:    authorAgent,
		reviewerAgent:  reviewerAgent,
		reviewerTaskID: reviewerTaskID,
		mergedAgent:    mergedAgent,
		installationID: installationID,
		prNumber:       prNumber,
		stub:           stub,
	}
}

func (f autoAdvanceFixture) seedCrossLabPassComment(t *testing.T, agentID, taskID, headSHA string) string {
	t.Helper()
	var commentID string
	err := testPool.QueryRow(context.Background(), `
		INSERT INTO comment (workspace_id, issue_id, author_type, author_id, source_task_id, content, type)
		VALUES ($1, $2, 'agent', $3, $4, $5, 'comment')
		RETURNING id::text`,
		testWorkspaceID, f.fx.child.ID, agentID, taskID,
		fmt.Sprintf("**Verdict: PASS** on head `%s`\n\nAll checks verified.", headSHA),
	).Scan(&commentID)
	if err != nil {
		t.Fatalf("seed PASS comment: %v", err)
	}
	return commentID
}

// Verification Case 1: CI green + cross-lab PASS on exact head -> server undrafts,
// requests CODEOWNERS, arms conflict watch, moves issue to in_review (including from
// CI-blocked state) with 0 LLM runs and posts receipt comment.
func TestAutoAdvanceToInReview_FromCIGreenAndBlockedState(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const head = "1111111111111111111111111111111111111111"

	for _, startStatus := range []string{"in_progress", "agent_review", "blocked"} {
		t.Run("from_"+startStatus, func(t *testing.T) {
			inst := int64(771000)
			prNum := int32(7710)
			switch startStatus {
			case "agent_review":
				inst, prNum = 771001, 7711
			case "blocked":
				inst, prNum = 771002, 7712
			}
			f := newAutoAdvanceFixture(t, inst, prNum, head, false)
			if startStatus == "blocked" {
				dbfx.Exec(t, `UPDATE issue SET status='blocked', metadata='{"blocked_on":"pr:checks"}'::jsonb WHERE id=$1`, f.fx.child.ID)
			} else if startStatus == "agent_review" {
				dbfx.Exec(t, `UPDATE issue SET status='agent_review', assignee_type='agent', assignee_id=$2 WHERE id=$1`, f.fx.child.ID, f.reviewerAgent)
			}
			passCommentID := f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
			runsBefore := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, f.fx.child.ID)

			snap := newGreenSnapshot(head)
			snap.contexts(buildDone)
			refresh := startSnapshotRefresh(t, inst, prNum, snap.get)
			refresh()

			status, assigneeType, assigneeID := issueStatusAndAssignee(t, f.fx.child.ID)
			if status != "in_review" || assigneeType != "member" || assigneeID != testUserID {
				t.Fatalf("status=%q assignee=%s/%s, want in_review member/%s", status, assigneeType, assigneeID, testUserID)
			}
			if runsAfter := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1`, f.fx.child.ID); runsAfter != runsBefore {
				t.Fatalf("LLM runs increased from %d to %d, want 0 new runs", runsBefore, runsAfter)
			}
			f.stub.mu.Lock()
			undrafts, reviewers := f.stub.undraftCalls, append([]string{}, f.stub.requestedReviewers...)
			f.stub.mu.Unlock()
			if undrafts != 1 {
				t.Fatalf("undraft calls = %d, want 1", undrafts)
			}
			if len(reviewers) != 1 || reviewers[0] != "alice" {
				t.Fatalf("requested reviewers = %v, want [alice]", reviewers)
			}
			// Conflict watch must be armed.
			conflictWatches := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup WHERE issue_id=$1 AND enabled=true AND disabled_at IS NULL AND kind='event' AND condition='{"type":"pull_request","event":"conflicts"}'::jsonb`, f.fx.child.ID)
			if conflictWatches != 1 {
				t.Fatalf("conflict watch count = %d, want 1", conflictWatches)
			}
			// Concise system receipt comment must name head_sha and verdict ID.
			var receipt string
			dbfx.QueryRow(t, `SELECT content FROM comment WHERE issue_id=$1 AND author_type='system' ORDER BY created_at DESC LIMIT 1`, f.fx.child.ID).Scan(&receipt)
			if !strings.Contains(receipt, head) || !strings.Contains(receipt, passCommentID) {
				t.Fatalf("system receipt comment %q must contain head %q and verdict ID %q", receipt, head, passCommentID)
			}
		})
	}
}

// Verification Case 1b: Triggered immediately when cross-lab PASS verdict comment is
// posted via CreateComment on an already-green PR head.
func TestAutoAdvanceToInReview_TriggeredOnPassCommentOverAlreadyGreenCI(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const head = "2222222222222222222222222222222222222222"
	const inst, prNum = int64(771003), int32(7713)
	f := newAutoAdvanceFixture(t, inst, prNum, head, false)

	// Set PR snapshot & CheckRun already green in DB.
	snap := newGreenSnapshot(head)
	snap.contexts(buildDone)
	startSnapshotRefresh(t, inst, prNum, snap.get)()
	// Restore issue back to agent_review so CreateComment triggers auto-advance.
	dbfx.Exec(t, `UPDATE issue SET status='agent_review', assignee_type='agent', assignee_id=$2 WHERE id=$1`, f.fx.child.ID, f.reviewerAgent)

	// CreateComment with real agent task token headers.
	req := newRequest("POST", "/api/issues/"+f.fx.child.ID+"/comments", map[string]any{
		"content": fmt.Sprintf("**Verdict: PASS** on head `%s`\n\nVerified cleanly.", head),
	})
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.reviewerAgent)
	req.Header.Set("X-Task-ID", f.reviewerTaskID)
	testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", f.fx.child.ID)).Want(http.StatusCreated)

	if got := issueStatusForTest(t, f.fx.child.ID); got != "in_review" {
		t.Fatalf("status after PASS comment on green head = %q, want in_review", got)
	}
	f.stub.mu.Lock()
	undrafts := f.stub.undraftCalls
	f.stub.mu.Unlock()
	if undrafts != 1 {
		t.Fatalf("undraft calls = %d, want 1", undrafts)
	}
}

// Verification Case 1c: Agent-merge class (CHE-10482) skips CODEOWNERS review request.
func TestAutoAdvanceToInReview_AgentMergeClassSkipsCodeowners(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const head = "3333333333333333333333333333333333333333"
	const inst, prNum = int64(771004), int32(7714)
	f := newAutoAdvanceFixture(t, inst, prNum, head, true)
	f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)

	snap := newGreenSnapshot(head)
	snap.contexts(buildDone)
	startSnapshotRefresh(t, inst, prNum, snap.get)()

	if got := issueStatusForTest(t, f.fx.child.ID); got != "in_review" {
		t.Fatalf("status = %q, want in_review", got)
	}
	f.stub.mu.Lock()
	reviewers := append([]string{}, f.stub.requestedReviewers...)
	f.stub.mu.Unlock()
	if len(reviewers) != 0 {
		t.Fatalf("agent-merge class requested reviewers %v, want none", reviewers)
	}
}

// Verification Case 2: Missing PASS, same-lab PASS, stale head SHA, voided PASS,
// pending/failed/unmatched-cancelled CheckRun, StatusContext-only without CheckRun,
// non-CI blocked reason, or GitHub undraft refusal all fail closed.
func TestAutoAdvanceToInReview_FailClosedNegatives(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const head = "4444444444444444444444444444444444444444"
	const staleHead = "5555555555555555555555555555555555555555"

	cases := []struct {
		name  string
		setup func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot)
	}{
		{
			name:  "missing PASS verdict",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {},
		},
		{
			name: "same-lab PASS verdict violates RGS-1",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				sameLabAgent := createHandlerTestAgent(t, "same-lab-"+workflowTestSuffix(), nil)
				dbfx.Exec(t, `UPDATE agent SET model='gemini-2.5-flash' WHERE id=$1`, sameLabAgent)
				task := dbfx.Task(t, sameLabAgent, testutil.Cols{
					"runtime_id": handlerTestRuntimeID(t), "issue_id": f.fx.child.ID, "status": "completed", "workflow_step": "agent_review",
				})
				f.seedCrossLabPassComment(t, sameLabAgent, task, head)
			},
		},
		{
			name: "stale PASS for older head SHA",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, staleHead)
			},
		},
		{
			name: "voided PASS due to return to in_progress",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
				dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details, created_at)
					VALUES ($1, $2, 'system', 'status_changed', '{"from":"agent_review","to":"in_progress"}'::jsonb, clock_timestamp() + interval '1 second')`,
					testWorkspaceID, f.fx.child.ID)
			},
		},
		{
			name: "pending check run",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
				snap.contexts(buildDone, buildRunning)
				snap.set(t, f.prNumber, head, "PENDING")
			},
		},
		{
			name: "unmatched cancelled check run",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
				snap.contexts(buildDone, ghsnapshot.CheckContext{Name: "e2e", Status: "completed", Conclusion: "cancelled"})
				snap.set(t, f.prNumber, head, "FAILURE")
			},
		},
		{
			name: "StatusContext only without CheckRun",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
				snap.contexts(ghsnapshot.CheckContext{Name: "ci/status", Status: "completed", Conclusion: "success", IsStatusContext: true})
			},
		},
		{
			name: "blocked on non-CI reason",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
				dbfx.Exec(t, `UPDATE issue SET status='blocked', metadata='{"blocked_on":"pr:conflicts"}'::jsonb WHERE id=$1`, f.fx.child.ID)
			},
		},
		{
			name: "GitHub API undraft refusal fails closed",
			setup: func(t *testing.T, f autoAdvanceFixture, snap *greenSnapshot) {
				f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)
				f.stub.mu.Lock()
				f.stub.failUndraft = true
				f.stub.mu.Unlock()
			},
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := int64(772000 + idx)
			prNum := int32(7720 + idx)
			f := newAutoAdvanceFixture(t, inst, prNum, head, false)
			snap := newGreenSnapshot(head)
			snap.contexts(buildDone)
			tc.setup(t, f, snap)

			startStatus := issueStatusForTest(t, f.fx.child.ID)
			startSnapshotRefresh(t, inst, prNum, snap.get)()

			if got := issueStatusForTest(t, f.fx.child.ID); got == "in_review" {
				t.Fatalf("status moved to in_review when %q should fail closed (start=%q)", tc.name, startStatus)
			}
		})
	}
}

// Verification Case 3: Ordinary PR merged to main with 0 open children and no post-merge
// marker auto-closes directly to done, skips merged LLM run, posts receipt, disables PR watch.
func TestAutoCloseMergedToDone_OrdinaryPRSkipsMergedRunAndDisablesWakeup(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const inst, prNum = int64(773000), int32(7730)
	f := newAutoAdvanceFixture(t, inst, prNum, "6666666666666666666666666666666666666666", false)
	setWorkspacePRMergeStatusForTest(t, "merged")

	// Move issue to in_review and arm an active --until-pr conflicts wakeup.
	dbfx.Exec(t, `UPDATE issue SET status='in_review', assignee_type='member', assignee_id=$2 WHERE id=$1`, f.fx.child.ID, testUserID)
	dbfx.Exec(t, `INSERT INTO issue_wakeup (id, workspace_id, issue_id, agent_id, created_by, instruction, kind, mode, condition, enabled)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, 'Watch conflicts', 'event', 'continuous', '{"type":"pull_request","event":"conflicts"}'::jsonb, true)`,
		testWorkspaceID, f.fx.child.ID, f.authorAgent, testUserID)

	// Add a closed child issue (should still allow auto-close since open_children == 0).
	createChildIssue(t, "closed child", "done", f.fx.child.ID)

	payload := map[string]any{
		"action": "closed",
		"pull_request": map[string]any{
			"number":           prNum,
			"html_url":         fmt.Sprintf("https://github.com/acme/widget/pull/%d", prNum),
			"title":            f.fx.child.Identifier + ": clean work",
			"body":             "Closes " + f.fx.child.Identifier,
			"state":            "closed",
			"draft":            false,
			"merged":           true,
			"merged_at":        "2026-04-29T00:00:00Z",
			"closed_at":        "2026-04-29T00:00:00Z",
			"merge_commit_sha": fmt.Sprintf("merge%d", prNum),
			"created_at":       "2026-04-28T00:00:00Z",
			"updated_at":       "2026-04-29T00:00:00Z",
			"head":             map[string]any{"ref": "feat/clean", "sha": "6666666666666666666666666666666666666666", "repo": githubRepositoryForTest("acme", "widget")},
			"base":             map[string]any{"ref": "main"},
			"user":             map[string]any{"login": "octocat"},
		},
		"repository": map[string]any{
			"id": 424242, "full_name": "acme/widget", "fork": false, "name": "widget",
			"default_branch": "main",
			"owner":          map[string]any{"login": "acme"},
		},
		"installation": map[string]any{"id": inst},
	}
	postSignedGitHubWebhook(t, f.fx.secret, payload, "").Want(http.StatusAccepted)

	if got := issueStatusForTest(t, f.fx.child.ID); got != "done" {
		t.Fatalf("status = %q, want done", got)
	}
	if mergedRuns := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, f.fx.child.ID, f.mergedAgent); mergedRuns != 0 {
		t.Fatalf("merged agent runs = %d, want 0", mergedRuns)
	}
	if liveConflictWatches := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup WHERE issue_id=$1 AND enabled=true AND system_rule IS NULL`, f.fx.child.ID); liveConflictWatches != 0 {
		t.Fatalf("live non-system wakeups after auto-close = %d, want 0", liveConflictWatches)
	}
	var receipt string
	dbfx.QueryRow(t, `SELECT content FROM comment WHERE issue_id=$1 AND author_type='system' ORDER BY created_at DESC LIMIT 1`, f.fx.child.ID).Scan(&receipt)
	if !strings.Contains(receipt, fmt.Sprintf("#%d", prNum)) || !strings.Contains(receipt, "main") || !strings.Contains(receipt, "auto-closed done") {
		t.Fatalf("receipt %q missing PR #%d / default branch / auto-closed done", receipt, prNum)
	}
}

// Verification Case 4: Merged to non-default branch, OR open sub-issue, OR Post-merge /
// post_merge_required / supersedes / stacked-PR marker falls back to merged agent handler.
func TestAutoCloseMergedToDone_FailClosedFallbacksToMergedAgent(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	cases := []struct {
		name    string
		baseRef string
		body    string
		setup   func(t *testing.T, f autoAdvanceFixture)
	}{
		{
			name:    "non-default base branch",
			baseRef: "feat/stack-parent",
		},
		{
			name: "open sub-issue exists",
			setup: func(t *testing.T, f autoAdvanceFixture) {
				createChildIssue(t, "still open child", "in_progress", f.fx.child.ID)
			},
		},
		{
			name: "Post-merge heading in description",
			setup: func(t *testing.T, f autoAdvanceFixture) {
				dbfx.Exec(t, `UPDATE issue SET description = E'Details\n\n## Post-merge\nDeploy to staging' WHERE id=$1`, f.fx.child.ID)
			},
		},
		{
			name: "Post-merge colon line in description",
			setup: func(t *testing.T, f autoAdvanceFixture) {
				dbfx.Exec(t, `UPDATE issue SET description = E'Details\nPost-merge: rotate token' WHERE id=$1`, f.fx.child.ID)
			},
		},
		{
			name: "metadata post_merge_required true",
			setup: func(t *testing.T, f autoAdvanceFixture) {
				dbfx.Exec(t, `UPDATE issue SET metadata = '{"post_merge_required":true}'::jsonb WHERE id=$1`, f.fx.child.ID)
			},
		},
		{
			name: "supersedes marker in PR body",
			body: "Closes %s\nSupersedes #401",
		},
		{
			name: "stacked PR marker in PR body",
			body: "Closes %s\nStacked on #402",
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := int64(774000 + idx)
			prNum := int32(7740 + idx)
			f := newAutoAdvanceFixture(t, inst, prNum, fmt.Sprintf("77777777777777777777777777777777777777%02d", idx), false)
			setWorkspacePRMergeStatusForTest(t, "merged")
			dbfx.Exec(t, `UPDATE issue SET status='in_review', assignee_type='member', assignee_id=$2 WHERE id=$1`, f.fx.child.ID, testUserID)
			if tc.setup != nil {
				tc.setup(t, f)
			}

			base := "main"
			if tc.baseRef != "" {
				base = tc.baseRef
			}
			body := "Closes " + f.fx.child.Identifier
			if tc.body != "" {
				body = fmt.Sprintf(tc.body, f.fx.child.Identifier)
			}
			payload := map[string]any{
				"action": "closed",
				"pull_request": map[string]any{
					"number":           prNum,
					"html_url":         fmt.Sprintf("https://github.com/acme/widget/pull/%d", prNum),
					"title":            f.fx.child.Identifier + ": fallback case",
					"body":             body,
					"state":            "closed",
					"draft":            false,
					"merged":           true,
					"merged_at":        "2026-04-29T00:00:00Z",
					"closed_at":        "2026-04-29T00:00:00Z",
					"merge_commit_sha": fmt.Sprintf("merge%d", prNum),
					"created_at":       "2026-04-28T00:00:00Z",
					"updated_at":       "2026-04-29T00:00:00Z",
					"head":             map[string]any{"ref": fmt.Sprintf("feat/fb-%d", prNum), "sha": fmt.Sprintf("77777777777777777777777777777777777777%02d", idx), "repo": githubRepositoryForTest("acme", "widget")},
					"base":             map[string]any{"ref": base},
					"user":             map[string]any{"login": "octocat"},
				},
				"repository": map[string]any{
					"id": 424242, "full_name": "acme/widget", "fork": false, "name": "widget",
					"default_branch": "main",
					"owner":          map[string]any{"login": "acme"},
				},
				"installation": map[string]any{"id": inst},
			}
			postSignedGitHubWebhook(t, f.fx.secret, payload, "").Want(http.StatusAccepted)

			gotStatus, assigneeType, assigneeID := issueStatusAndAssignee(t, f.fx.child.ID)
			if gotStatus != "merged" || assigneeType != "agent" || assigneeID != f.mergedAgent {
				t.Fatalf("status=%q assignee=%s/%s, want merged agent/%s", gotStatus, assigneeType, assigneeID, f.mergedAgent)
			}
			if runs := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, f.fx.child.ID, f.mergedAgent); runs != 1 {
				t.Fatalf("merged handler runs = %d, want 1", runs)
			}
		})
	}
}

// Round 1 Finding 1: prior round review_changes_requested activity row older than the
// new head's cross-lab PASS comment must not block Part A auto-advance.
func TestAutoAdvanceToInReview_SucceedsAfterPriorChangesRound(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const oldHead = "8888888888888888888888888888888888888881"
	const newHead = "8888888888888888888888888888888888888882"
	const inst, prNum = int64(775001), int32(7751)
	f := newAutoAdvanceFixture(t, inst, prNum, newHead, false)

	// Seed a round-1 CHANGES verdict row created 10 minutes before the PASS comment.
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details, created_at)
		VALUES ($1, $2, 'agent', $3, 'review_changes_requested', jsonb_build_object('head_sha', $4::text), now() - interval '10 minutes')`,
		testWorkspaceID, f.fx.child.ID, f.reviewerAgent, oldHead)

	// Seed round-2 PASS comment on newHead.
	f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, newHead)

	snap := newGreenSnapshot(newHead)
	snap.contexts(buildDone)
	startSnapshotRefresh(t, inst, prNum, snap.get)()

	if got := issueStatusForTest(t, f.fx.child.ID); got != "in_review" {
		t.Fatalf("status after round-2 PASS following prior CHANGES = %q, want in_review", got)
	}
}

// Round 1 Finding 2: posting a PASS comment via CreateComment that advances Part A
// must still run triggerTasksForComment so @agent mentions enqueue runs.
func TestAutoAdvanceToInReview_PassCommentStillTriggersMentions(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	const head = "9999999999999999999999999999999999999991"
	const inst, prNum = int64(775002), int32(7752)
	f := newAutoAdvanceFixture(t, inst, prNum, head, false)

	helperAgent := createHandlerTestAgent(t, "pass-helper-"+workflowTestSuffix(), nil)
	snap := newGreenSnapshot(head)
	snap.contexts(buildDone)
	startSnapshotRefresh(t, inst, prNum, snap.get)()
	dbfx.Exec(t, `UPDATE issue SET status='agent_review', assignee_type='agent', assignee_id=$2 WHERE id=$1`, f.fx.child.ID, f.reviewerAgent)

	req := newRequest("POST", "/api/issues/"+f.fx.child.ID+"/comments", map[string]any{
		"content": fmt.Sprintf("**Verdict: PASS** on head `%s`\n\n[@helper](mention://agent/%s) log audit receipt.", head, helperAgent),
	})
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Agent-ID", f.reviewerAgent)
	req.Header.Set("X-Task-ID", f.reviewerTaskID)

	var resp struct {
		TriggerOutcomes []map[string]any `json:"trigger_outcomes"`
	}
	testutil.Call(t, testHandler.CreateComment, withURLParam(req, "id", f.fx.child.ID)).Want(http.StatusCreated).JSON(&resp)

	if got := issueStatusForTest(t, f.fx.child.ID); got != "in_review" {
		t.Fatalf("status = %q, want in_review", got)
	}
	if enqueued := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, f.fx.child.ID, helperAgent); enqueued != 1 {
		t.Fatalf("helper runs queued from @mention on PASS comment = %d, want 1 (outcomes=%v)", enqueued, resp.TriggerOutcomes)
	}
}

func setWorkspaceModeSettingForTest(t *testing.T, key, mode string) {
	t.Helper()
	var previous []byte
	dbfx.QueryRow(t, `SELECT settings FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE workspace SET settings = $1 WHERE id = $2`, previous, testWorkspaceID)
	})
	if mode == "" {
		dbfx.Exec(t, `UPDATE workspace SET settings = settings - $2::text WHERE id = $1`, testWorkspaceID, key)
		return
	}
	dbfx.Exec(t, `UPDATE workspace SET settings = COALESCE(settings, '{}'::jsonb) || jsonb_build_object($2::text, jsonb_build_object('mode', $3::text)) WHERE id = $1`, testWorkspaceID, key, mode)
}

// Round 1 Finding 3a: Part A respects workspace auto_advance_in_review off/warn modes.
func TestAutoAdvanceToInReview_WorkspaceModeOffAndWarn(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for idx, mode := range []string{"off", "warn"} {
		t.Run(mode, func(t *testing.T) {
			head := fmt.Sprintf("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa%02d", idx)
			inst := int64(775100 + idx)
			prNum := int32(7760 + idx)
			f := newAutoAdvanceFixture(t, inst, prNum, head, false)
			setWorkspaceModeSettingForTest(t, "auto_advance_in_review", mode)
			f.seedCrossLabPassComment(t, f.reviewerAgent, f.reviewerTaskID, head)

			snap := newGreenSnapshot(head)
			snap.contexts(buildDone)
			startSnapshotRefresh(t, inst, prNum, snap.get)()

			if got := issueStatusForTest(t, f.fx.child.ID); got == "in_review" {
				t.Fatalf("mode=%q moved issue to in_review, want blocked from advancing", mode)
			}
			f.stub.mu.Lock()
			undrafts := f.stub.undraftCalls
			f.stub.mu.Unlock()
			if undrafts != 0 {
				t.Fatalf("mode=%q called GitHub undraft %d times, want 0", mode, undrafts)
			}
			wantWould := 0
			if mode == "warn" {
				wantWould = 1
			}
			if gotWould := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='auto_advance_in_review_would_advance'`, f.fx.child.ID); gotWould != wantWould {
				t.Fatalf("mode=%q would_advance activity count = %d, want %d", mode, gotWould, wantWould)
			}
		})
	}
}

// Round 1 Finding 3b: Part B respects workspace merged_auto_close off/warn modes.
func TestAutoCloseMergedToDone_WorkspaceModeOffAndWarn(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	for idx, mode := range []string{"off", "warn"} {
		t.Run(mode, func(t *testing.T) {
			head := fmt.Sprintf("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb%02d", idx)
			inst := int64(775200 + idx)
			prNum := int32(7770 + idx)
			f := newAutoAdvanceFixture(t, inst, prNum, head, false)
			setWorkspacePRMergeStatusForTest(t, "merged")
			setWorkspaceModeSettingForTest(t, "merged_auto_close", mode)
			dbfx.Exec(t, `UPDATE issue SET status='in_review', assignee_type='member', assignee_id=$2 WHERE id=$1`, f.fx.child.ID, testUserID)

			payload := map[string]any{
				"action": "closed",
				"pull_request": map[string]any{
					"number":           prNum,
					"html_url":         fmt.Sprintf("https://github.com/acme/widget/pull/%d", prNum),
					"title":            f.fx.child.Identifier + ": mode " + mode,
					"body":             "Closes " + f.fx.child.Identifier,
					"state":            "closed",
					"draft":            false,
					"merged":           true,
					"merged_at":        "2026-04-29T00:00:00Z",
					"closed_at":        "2026-04-29T00:00:00Z",
					"merge_commit_sha": fmt.Sprintf("merge%d", prNum),
					"created_at":       "2026-04-28T00:00:00Z",
					"updated_at":       "2026-04-29T00:00:00Z",
					"head":             map[string]any{"ref": fmt.Sprintf("feat/mode-%d", prNum), "sha": head, "repo": githubRepositoryForTest("acme", "widget")},
					"base":             map[string]any{"ref": "main"},
					"user":             map[string]any{"login": "octocat"},
				},
				"repository": map[string]any{
					"id": 424242, "full_name": "acme/widget", "fork": false, "name": "widget",
					"default_branch": "main",
					"owner":          map[string]any{"login": "acme"},
				},
				"installation": map[string]any{"id": inst},
			}
			postSignedGitHubWebhook(t, f.fx.secret, payload, "").Want(http.StatusAccepted)

			if got := issueStatusForTest(t, f.fx.child.ID); got != "merged" {
				t.Fatalf("mode=%q status = %q, want merged", mode, got)
			}
			if runs := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, f.fx.child.ID, f.mergedAgent); runs != 1 {
				t.Fatalf("mode=%q merged agent runs = %d, want 1", mode, runs)
			}
			wantWould := 0
			if mode == "warn" {
				wantWould = 1
			}
			if gotWould := dbfx.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action='auto_close_would_close'`, f.fx.child.ID); gotWould != wantWould {
				t.Fatalf("mode=%q auto_close_would_close count = %d, want %d", mode, gotWould, wantWould)
			}
		})
	}
}

func TestValidateAutoAdvanceAndMergedAutoCloseSettings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings any
		wantErr  bool
	}{
		{"unset uses default", map[string]any{}, false},
		{"auto_advance_in_review off", map[string]any{"auto_advance_in_review": map[string]any{"mode": "off"}}, false},
		{"auto_advance_in_review warn", map[string]any{"auto_advance_in_review": map[string]any{"mode": "warn"}}, false},
		{"auto_advance_in_review block", map[string]any{"auto_advance_in_review": map[string]any{"mode": "block"}}, false},
		{"auto_advance_in_review invalid", map[string]any{"auto_advance_in_review": map[string]any{"mode": "invalid"}}, true},
		{"merged_auto_close off", map[string]any{"merged_auto_close": map[string]any{"mode": "off"}}, false},
		{"merged_auto_close extra key", map[string]any{"merged_auto_close": map[string]any{"mode": "warn", "extra": 1}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAutoAdvanceAndMergedAutoCloseSettings(tc.settings)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateAutoAdvanceAndMergedAutoCloseSettings(%v) error = %v, wantErr %v", tc.settings, err, tc.wantErr)
			}
		})
	}
}

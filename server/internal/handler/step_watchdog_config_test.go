package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/db/generated"
)

// setWatchdogMode configures step_watchdog.mode for the test workspace and
// restores the prior settings when the test ends.
func setWatchdogMode(t *testing.T, mode string) {
	t.Helper()
	var previous string
	dbfx.QueryRow(t, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1::jsonb WHERE id = $2`, previous, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || jsonb_build_object('step_watchdog', COALESCE(settings->'step_watchdog', '{}'::jsonb) || jsonb_build_object('mode', $1::text)) WHERE id = $2`, mode, testWorkspaceID)
}

func TestStepWatchdogSettingsPatchContract(t *testing.T) {
	setWorkspaceSettings(t, `{"compact_prompt":"keep"}`)

	// Governed write sets mode + after_minutes.
	patch := map[string]any{"step_watchdog": map[string]any{"mode": "on", "after_minutes": 5}}
	req, body := fileSettings(t, http.StatusCreated, map[string]any{
		"workspace_id": testWorkspaceID, "settings": patch,
		"base_sha256": liveSettingsDigest(t, "step_watchdog"), "after_sha256": patchDigest(t, patch),
	})
	if body == "" {
		t.Fatal("empty response")
	}
	_, keyID := req.action.enrollPasskey(t)
	req.approveOwner(t, withVerifier(func(context.Context, *db.Queries, ApprovalClaim) (pgtype.UUID, error) {
		return parseUUID(keyID), nil
	}), http.StatusOK)

	got := storedSettings(t)
	if string(got["compact_prompt"]) != `"keep"` {
		t.Fatalf("unrelated key changed: %v", got)
	}
	if p := stepWatchdogPolicyFromSettings(mustMarshalSettings(t, got)); p.Mode != "on" || p.AfterMinutes != 5 || p.Threshold() != 5*time.Minute {
		t.Fatalf("policy after governed set = %+v", p)
	}

	// Object merge preserves after_minutes when patching only mode.
	merged := map[string]any{"step_watchdog": map[string]any{"mode": "off", "after_minutes": 5}}
	mergeReq, _ := fileSettings(t, http.StatusCreated, map[string]any{
		"workspace_id": testWorkspaceID, "settings": map[string]any{"step_watchdog": map[string]any{"mode": "off"}},
		"base_sha256": liveSettingsDigest(t, "step_watchdog"), "after_sha256": patchDigest(t, merged),
	})
	mergeReq.approveOwner(t, withVerifier(acceptingVerifier), http.StatusOK)
	if got := liveSettingsDigest(t, "step_watchdog"); got != patchDigest(t, merged) {
		t.Fatalf("merged digest mismatch; stored=%s", storedSettings(t)["step_watchdog"])
	}

	// Explicit null removes the key and restores defaults (shadow, 30 min).
	rmPatch := map[string]any{"step_watchdog": nil}
	rmReq, _ := fileSettings(t, http.StatusCreated, map[string]any{
		"workspace_id": testWorkspaceID, "settings": rmPatch,
		"base_sha256": liveSettingsDigest(t, "step_watchdog"), "after_sha256": patchDigest(t, rmPatch),
	})
	rmReq.approveOwner(t, withVerifier(acceptingVerifier), http.StatusOK)
	stored := storedSettings(t)
	if _, present := stored["step_watchdog"]; present {
		t.Fatalf("step_watchdog survived null removal: %s", stored["step_watchdog"])
	}
	if p := stepWatchdogPolicyFromSettings(mustMarshalSettings(t, stored)); p.Mode != "shadow" || p.AfterMinutes != 30 || p.Threshold() != 30*time.Minute {
		t.Fatalf("default policy after removal = %+v", p)
	}

	// Reject unknown fields, fractional/out-of-range after_minutes, invalid modes, and non-objects.
	for name, bad := range map[string]any{
		"unknown field":          map[string]any{"mode": "on", "extra": 1},
		"after_hours rejected":   map[string]any{"after_hours": 4},
		"statuses rejected":      map[string]any{"statuses": []string{"in_progress"}},
		"fractional minutes":     map[string]any{"after_minutes": 5.5},
		"below min minutes":      map[string]any{"after_minutes": 4},
		"above max minutes":      map[string]any{"after_minutes": 4321},
		"string minutes":         map[string]any{"after_minutes": "5"},
		"bool minutes":           map[string]any{"after_minutes": true},
		"null minutes":           map[string]any{"after_minutes": nil},
		"invalid mode act":       map[string]any{"mode": "act"},
		"invalid mode uppercase": map[string]any{"mode": "ON"},
		"empty mode":             map[string]any{"mode": ""},
		"null mode":              map[string]any{"mode": nil},
		"string step_watchdog":   "on",
		"array step_watchdog":    []any{},
		"number step_watchdog":   5,
	} {
		t.Run(name, func(t *testing.T) {
			p := map[string]any{"step_watchdog": bad}
			after := strings.Repeat("0", 64)
			if name != "fractional minutes" {
				after = patchDigest(t, p)
			}
			_, errBody := fileSettings(t, http.StatusBadRequest, map[string]any{
				"workspace_id": testWorkspaceID, "settings": p,
				"base_sha256": liveSettingsDigest(t, "step_watchdog"), "after_sha256": after,
			})
			mustContain(t, errBody, "invalid_params")
		})
	}
}

func TestWorkspaceStepWatchdogOrdinaryAndMachineWrite(t *testing.T) {
	ctx := context.Background()
	ws, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, ws.Settings, testWorkspaceID)
	})
	others := map[string]any{"compact_prompt": "Keep SHAs.", "idle_started_guard": map[string]any{"mode": "act", "after_hours": float64(4)}}
	seeded, _ := json.Marshal(others)
	dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, seeded, testWorkspaceID)

	patch := func(body map[string]any, want int) (map[string]any, string) {
		t.Helper()
		req := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body), "id", testWorkspaceID)
		rec := testutil.Call(t, testHandler.UpdateWorkspace, req).Want(want)
		stored, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(stored.Settings, &out); err != nil {
			t.Fatal(err)
		}
		return out, rec.Body.String()
	}

	// Owner ordinary PATCH on dedicated field merges cleanly and preserves idle_started_guard.
	settings, _ := patch(map[string]any{"step_watchdog": map[string]any{"mode": "on", "after_minutes": 5}}, http.StatusOK)
	if want := map[string]any{"mode": "on", "after_minutes": float64(5)}; !reflect.DeepEqual(settings["step_watchdog"], want) {
		t.Fatalf("step_watchdog = %v, want %v", settings["step_watchdog"], want)
	}
	if !reflect.DeepEqual(settings["idle_started_guard"], others["idle_started_guard"]) {
		t.Fatalf("idle_started_guard mutated: %v", settings["idle_started_guard"])
	}

	// Partial PATCH on dedicated field preserves after_minutes.
	settings, _ = patch(map[string]any{"step_watchdog": map[string]any{"mode": "shadow"}}, http.StatusOK)
	if want := map[string]any{"mode": "shadow", "after_minutes": float64(5)}; !reflect.DeepEqual(settings["step_watchdog"], want) {
		t.Fatalf("partial patch step_watchdog = %v, want %v", settings["step_watchdog"], want)
	}

	// Range endpoints 5 and 4320 succeed; out-of-range, fractional, unknown, and null objects fail.
	for _, valid := range []float64{5, 4320} {
		settings, _ = patch(map[string]any{"step_watchdog": map[string]any{"after_minutes": valid}}, http.StatusOK)
		if got := settings["step_watchdog"].(map[string]any)["after_minutes"]; got != valid {
			t.Fatalf("after_minutes = %v, want %v", got, valid)
		}
	}
	for _, invalid := range []any{
		nil, "on", 42, []any{},
		map[string]any{"mode": "act"},
		map[string]any{"after_minutes": 4},
		map[string]any{"after_minutes": 4321},
		map[string]any{"after_minutes": 5.5},
		map[string]any{"extra": true},
	} {
		patch(map[string]any{"step_watchdog": invalid}, http.StatusBadRequest)
	}

	// Ordinary full-settings write also validates step_watchdog and rejects null/bad shapes.
	patch(map[string]any{"settings": map[string]any{"step_watchdog": nil}}, http.StatusBadRequest)
	patch(map[string]any{"settings": map[string]any{"step_watchdog": map[string]any{"after_minutes": 5.5}}}, http.StatusBadRequest)
	patch(map[string]any{"settings": map[string]any{"compact_prompt": "Keep SHAs.", "step_watchdog": map[string]any{"mode": "off", "after_minutes": 30}}}, http.StatusOK)

	// Non-owner interactive member/admin cannot use step_watchdog field.
	admin := dbfx.User(t, "step-watchdog-admin", "sw-admin-"+uuid.NewString()[:8]+"@example.com")
	dbfx.Member(t, testWorkspaceID, admin, "admin")
	adminReq := withURLParam(newRequestAs(admin, http.MethodPatch, "/api/workspaces/"+testWorkspaceID, map[string]any{"step_watchdog": map[string]any{"mode": "on"}}), "id", testWorkspaceID)
	testutil.Call(t, testHandler.UpdateWorkspace, adminReq).Want(http.StatusForbidden)

	// Machine actor is refused with passkey_action_required on both dedicated field and settings blob.
	vf := newVoteFixture(t)
	for name, body := range map[string]map[string]any{
		"dedicated field": {"step_watchdog": map[string]any{"mode": "on", "after_minutes": 5}},
		"settings blob":   {"settings": map[string]any{"step_watchdog": map[string]any{"mode": "on", "after_minutes": 5}}},
	} {
		t.Run("machine "+name, func(t *testing.T) {
			w := httptest.NewRecorder()
			testHandler.UpdateWorkspace(w, asAgentActor(withURLParam(newRequestAs(testUserID, http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body), "id", testWorkspaceID), vf.writerID, vf.taskID))
			wantPasskeyRequired(t, w, "workspace.settings.patch")
		})
	}
}

func TestStepWatchdogPolicyPrecedenceAndRange(t *testing.T) {
	for _, tc := range []struct {
		name        string
		settings    string
		wantMode    string
		wantMinutes int
		wantMutate  bool
	}{
		{"absent", `{}`, "shadow", 30, false},
		{"null step_watchdog", `{"step_watchdog":null}`, "shadow", 30, false},
		{"invalid mode falls back to shadow", `{"step_watchdog":{"mode":"act","after_minutes":5}}`, "shadow", 5, false},
		{"on without after_minutes keeps 30", `{"idle_started_guard":{"mode":"act","after_hours":4},"step_watchdog":{"mode":"on"}}`, "on", 30, true},
		{"on with min 5", `{"step_watchdog":{"mode":"on","after_minutes":5}}`, "on", 5, true},
		{"on with max 4320", `{"step_watchdog":{"mode":"on","after_minutes":4320}}`, "on", 4320, true},
		{"out of range falls back to 30", `{"step_watchdog":{"mode":"on","after_minutes":4}}`, "on", 30, true},
		{"fractional falls back to 30", `{"step_watchdog":{"mode":"on","after_minutes":5.5}}`, "on", 30, true},
		{"off with 5 minutes never mutates", `{"step_watchdog":{"mode":"off","after_minutes":5}}`, "off", 5, false},
		{"shadow with 5 minutes never mutates", `{"step_watchdog":{"mode":"shadow","after_minutes":5}}`, "shadow", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := stepWatchdogPolicyFromSettings([]byte(tc.settings))
			if p.Mode != tc.wantMode || p.AfterMinutes != tc.wantMinutes || p.CanMutate() != tc.wantMutate {
				t.Fatalf("policy = %+v (CanMutate=%v), want mode=%s min=%d mutate=%v", p, p.CanMutate(), tc.wantMode, tc.wantMinutes, tc.wantMutate)
			}
		})
	}
}

func TestStepWatchdogCorrectedCandidatesAndUpgradeParity(t *testing.T) {
	ctx := context.Background()
	addWorkflowStatuses(t)
	author := createHandlerTestAgent(t, "sw-author-"+uuid.NewString()[:8], []byte("[]"))
	reviewer := createHandlerTestAgent(t, "sw-reviewer-"+uuid.NewString()[:8], []byte("[]"))
	human := dbfx.User(t, "sw-human", "sw-human-"+uuid.NewString()[:8]+"@example.com")
	dbfx.Member(t, testWorkspaceID, human, "member")

	wf := createTestWorkflowSteps(t, "SW-Corrected-"+workflowTestSuffix(), []map[string]any{
		{"status_key": "backlog"},
		{"status_key": "in_progress", "handler": map[string]any{"type": "author"}},
		{"status_key": "agent_review", "handler": map[string]any{"type": "agent", "id": reviewer}},
		{"status_key": "in_review", "handler": map[string]any{"type": "member", "id": human}},
		{"status_key": "todo"}, // no handler
	})
	projectID := createWorkflowTestProject(t, "SW Corrected Project")
	setProjectWorkflow(t, projectID, map[string]any{"workflow_id": wf.ID})

	seedIssue := func(status string, age time.Duration, over ...testutil.Cols) string {
		cols := testutil.Cols{
			"status": status, "project_id": projectID,
			"assignee_type": "agent", "assignee_id": author,
			"created_at": time.Now().Add(-age - time.Hour),
		}
		for _, o := range over {
			for k, v := range o {
				cols[k] = v
			}
		}
		issueID := dbfx.Issue(t, "sw issue "+status, cols)
		task := dbfx.Task(t, author, testutil.Cols{"issue_id": issueID, "status": "completed", "runtime_id": handlerTestRuntimeID(t)})
		dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - make_interval(secs => $1), completed_at = now() - make_interval(secs => $1) WHERE id = $2`, age.Seconds(), task)
		return issueID
	}

	addPR := func(issueID, state, rollup string, prNum int) {
		head := "head" + uuid.NewString()[:8]
		pr := dbfx.Insert(t, "github_pull_request", testutil.Cols{
			"workspace_id": testWorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r",
			"pr_number": prNum, "title": "t", "state": state, "html_url": "https://example.test/pr",
			"pr_created_at": testutil.Raw("now()"), "pr_updated_at": testutil.Raw("now()"), "checks_rollup_state": rollup,
			// A usable snapshot: current head, fetched now (CHE-11669 protects only usable waits in agent_review).
			"head_sha": head, "snapshot_head_sha": head, "snapshot_fetched_at": testutil.Raw("now()"),
		})
		dbfx.InsertNoID(t, "issue_pull_request", testutil.Cols{"issue_id": issueID, "pull_request_id": pr}, "issue_id = $1", issueID)
	}

	addWakeup := func(issueID string, cols testutil.Cols) {
		base := testutil.Cols{
			"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID, "issue_id": issueID,
			"agent_id": author, "created_by": testUserID, "instruction": "resume", "kind": "event", "mode": "continuous",
		}
		for k, v := range cols {
			base[k] = v
		}
		dbfx.Insert(t, "issue_wakeup", base)
	}

	// Gap 1 (CHE-11393 shape): 5h old, task.failed-only wakeup, 0 active tasks.
	gap1 := seedIssue("in_progress", 5*time.Hour)
	addWakeup(gap1, testutil.Cols{"event_types": testutil.Raw(`ARRAY['task.failed']`)})

	// Gap 2 (CHE-11545 shape): 5h old, agent_review, draft PR with FAILURE + pr_merged rule.
	gap2 := seedIssue("agent_review", 5*time.Hour, testutil.Cols{"assignee_id": reviewer})
	addPR(gap2, "draft", "FAILURE", 91001)
	addWakeup(gap2, testutil.Cols{"system_rule": "pr_merged"})

	// Real continuations and exclusions that corrected query MUST NOT pick up.
	mixedEvent := seedIssue("in_progress", 5*time.Hour)
	addWakeup(mixedEvent, testutil.Cols{"event_types": testutil.Raw(`ARRAY['task.failed','issue.status_changed']`)})

	agentCommentWake := seedIssue("in_progress", 5*time.Hour)
	addWakeup(agentCommentWake, testutil.Cols{"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "agent", "filter_actor_id": author})

	memberCommentWake := seedIssue("in_progress", 5*time.Hour)
	addWakeup(memberCommentWake, testutil.Cols{"event_types": testutil.Raw(`ARRAY['comment.created']`), "filter_actor_type": "member", "filter_actor_id": human})

	memberMentionWait := seedIssue("in_progress", 5*time.Hour)
	cMember := dbfx.Comment(t, memberMentionWait, "Need decision [human](mention://member/"+human+")", testutil.Cols{"author_type": "agent", "author_id": author})
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '5 hours' WHERE id = $1`, cMember)

	plainTextAgentHandoff := seedIssue("in_progress", 5*time.Hour)
	cAgent := dbfx.Comment(t, plainTextAgentHandoff, "Handing off to [reviewer](mention://agent/"+reviewer+") without status change", testutil.Cols{"author_type": "agent", "author_id": author})
	dbfx.Exec(t, `UPDATE comment SET created_at = now() - interval '5 hours' WHERE id = $1`, cAgent)

	deferredTask := seedIssue("in_progress", 5*time.Hour)
	dbfx.Task(t, author, testutil.Cols{"issue_id": deferredTask, "status": "deferred", "runtime_id": handlerTestRuntimeID(t)})

	pendingPR := seedIssue("agent_review", 5*time.Hour, testutil.Cols{"assignee_id": reviewer})
	addPR(pendingPR, "draft", "PENDING", 91002)
	addWakeup(pendingPR, testutil.Cols{"system_rule": "pr_merged"})

	humanReview := seedIssue("in_review", 5*time.Hour, testutil.Cols{"assignee_type": "member", "assignee_id": human})
	nonHandler := seedIssue("todo", 5*time.Hour)
	cheeseStop := seedIssue("in_progress", 5*time.Hour, testutil.Cols{"description": cheeseStopPrefix + " CHE-1\nbody"})
	selfStrStop := seedIssue("in_progress", 5*time.Hour, testutil.Cols{"metadata": `{"delivery_stop":"stopped"}`})
	parentStop := dbfx.Issue(t, "stopped parent", testutil.Cols{"metadata": `{"delivery_stop":"stopped"}`})
	childOfStopped := seedIssue("in_progress", 5*time.Hour, testutil.Cols{"parent_issue_id": parentStop})

	// Un-acked superseded run closes service.StopGate and stays excluded.
	stopGateClosed := seedIssue("in_progress", 5*time.Hour)
	supRun := supersededRun(t, author, handlerTestRuntimeID(t), stopGateClosed, "in_progress")
	dbfx.Exec(t, `UPDATE agent_task_queue SET created_at = now() - interval '5 hours', dispatched_at = now() - interval '5 hours', started_at = now() - interval '5 hours', completed_at = now() - interval '5 hours' WHERE id = $1`, supRun)

	// Short-window (10 min) orphan: excluded by legacy 4h scan and default 30m, caught by after_minutes=5.
	shortGap1 := seedIssue("in_progress", 10*time.Minute)
	addWakeup(shortGap1, testutil.Cols{"event_types": testutil.Raw(`ARRAY['task.failed']`)})

	// V12: historical rows in issue_step_watchdog_action must not emit comments/intents/tasks.
	for _, action := range []string{"would_act", "block_budget", "redispatch", "notify_only", "notify"} {
		histIssue := seedIssue("in_progress", 5*time.Hour)
		dbfx.Insert(t, "issue_step_watchdog_action", testutil.Cols{
			"id": testutil.Raw("gen_random_uuid()"), "workspace_id": testWorkspaceID,
			"issue_id": histIssue, "occurrence_key": "created:" + histIssue + ":" + action, "action": action,
		})
	}

	pausedProjectID := createWorkflowTestProject(t, "SW Paused Project")
	setProjectWorkflow(t, pausedProjectID, map[string]any{"workflow_id": wf.ID})
	dbfx.Exec(t, `UPDATE project SET status = 'paused' WHERE id = $1`, pausedProjectID)
	pausedProjectIssue := seedIssue("in_progress", 5*time.Hour, testutil.Cols{"project_id": pausedProjectID})

	withOpenChild := seedIssue("in_progress", 5*time.Hour)
	// CHE-12237: only an open child with a live continuation keeps its parent quiet.
	liveChild := dbfx.Issue(t, "open child", testutil.Cols{"parent_issue_id": withOpenChild, "status": "in_progress"})
	dbfx.Task(t, author, testutil.Cols{"issue_id": liveChild, "status": "running", "runtime_id": handlerTestRuntimeID(t)})

	withOpenDecision := seedIssue("in_progress", 5*time.Hour)
	decisionSession := dbfx.Insert(t, "chat_session", testutil.Cols{"workspace_id": testWorkspaceID, "agent_id": author, "creator_id": testUserID, "title": "sw open decision"})
	decisionPing := dbfx.Insert(t, "chat_message", testutil.Cols{"chat_session_id": decisionSession, "role": "assistant", "content": "Approve?", "message_kind": "decision_request", "sent_via": "task_token"})
	dbfx.Insert(t, "decision_request", testutil.Cols{
		"workspace_id": testWorkspaceID, "issue_id": withOpenDecision,
		"asking_agent_id": author, "human_user_id": testUserID,
		"chat_session_id": decisionSession, "ping_message_id": decisionPing, "ask": "Approve?",
		"escalation_class": "reversible", "origin": "asked", "status": "open",
	})

	// Genuinely eligible legacy control (no wakeup, no PR, 5h old).
	legacyControl := seedIssue("in_progress", 5*time.Hour)

	// 1. Upgrade parity: legacy act + step_watchdog absent/off/shadow MUST NOT touch gap1 or gap2!
	for _, sw := range []string{``, `,"step_watchdog":{"mode":"off","after_minutes":5}`, `,"step_watchdog":{"mode":"shadow","after_minutes":5}`} {
		t.Run("upgrade parity "+sw, func(t *testing.T) {
			idleGuardSetting(t, `{"mode":"act","after_hours":4}`)
			if sw != "" {
				dbfx.Exec(t, `UPDATE workspace SET settings = settings || $1::jsonb WHERE id = $2`, `{`+sw[1:]+`}`, testWorkspaceID)
			}
			legacyRows, err := testHandler.Queries.ListIdleStartedGuardIssues(ctx, db.ListIdleStartedGuardIssuesParams{
				WorkspaceID: parseUUID(testWorkspaceID), Statuses: idleGuardDefaultStatuses, AfterSeconds: 4 * 3600,
			})
			if err != nil {
				t.Fatal(err)
			}
			legacyIDs := map[string]bool{}
			for _, r := range legacyRows {
				legacyIDs[uuidToString(r.ID)] = true
			}
			if legacyIDs[gap1] || legacyIDs[gap2] {
				t.Fatalf("legacy query leaked corrected candidates: gap1=%v gap2=%v", legacyIDs[gap1], legacyIDs[gap2])
			}
			if !legacyIDs[legacyControl] {
				t.Fatalf("legacy query dropped eligible legacy control")
			}
		})
	}

	// 2. Corrected candidates in shadow vs on mode.
	idleGuardSetting(t, `{"mode":"act","after_hours":4}`)
	setWatchdogMode(t, "shadow")
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog,after_minutes}', '5') WHERE id = $1`, testWorkspaceID)

	ws, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	shadowFindings, shadowPolicy, err := testHandler.checkCorrectedStepWatchdogIssues(ctx, ws.ID, ws.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if shadowPolicy.CanMutate() {
		t.Fatal("shadow policy must not allow mutation")
	}
	found := map[string]bool{}
	for _, f := range shadowFindings {
		found[uuidToString(f.IssueID)] = true
		if f.CanMutate {
			t.Fatalf("shadow finding %s marked CanMutate", uuidToString(f.IssueID))
		}
	}
	for _, want := range []string{gap1, gap2, legacyControl, plainTextAgentHandoff, shortGap1} {
		if !found[want] {
			t.Errorf("corrected scan missed %s", want)
		}
	}
	for _, reject := range []string{mixedEvent, agentCommentWake, memberCommentWake, memberMentionWait, deferredTask, pendingPR, humanReview, nonHandler, cheeseStop, selfStrStop, childOfStopped, stopGateClosed, pausedProjectIssue, withOpenChild, withOpenDecision} {
		if found[reject] {
			t.Errorf("corrected scan erroneously included excluded issue %s", reject)
		}
	}

	// Legacy object delivery_stop metadata is also held by stepWatchdogAgentStepScope.
	objStopScope, err := stepWatchdogAgentStepScope(ctx, testHandler.Queries, db.Issue{
		ID:          parseUUID(uuid.NewString()),
		WorkspaceID: parseUUID(testWorkspaceID),
		Metadata:    []byte(`{"delivery_stop":{"state":"stopped"}}`),
	})
	if err != nil || objStopScope {
		t.Fatalf("object delivery_stop scope = (%v, %v), want (false, nil)", objStopScope, err)
	}

	// Default after_minutes (30m) must not include the 10-minute shortGap1.
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog}', '{"mode":"on"}'::jsonb) WHERE id = $1`, testWorkspaceID)
	wsDefaultMin, _ := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	defaultMinFindings, defaultMinPolicy, err := testHandler.checkCorrectedStepWatchdogIssues(ctx, wsDefaultMin.ID, wsDefaultMin.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if defaultMinPolicy.AfterMinutes != stepWatchdogDefaultMinutes {
		t.Fatalf("default after_minutes = %d, want %d", defaultMinPolicy.AfterMinutes, stepWatchdogDefaultMinutes)
	}
	for _, f := range defaultMinFindings {
		if uuidToString(f.IssueID) == shortGap1 {
			t.Fatalf("10-minute issue triggered under 30-minute default threshold")
		}
	}

	// V12: checking corrected issues across off/shadow/on creates zero comments, handoff intents, or tasks.
	var commentsBefore, intentsBefore, tasksBefore int
	dbfx.QueryRow(t, `SELECT count(*) FROM comment WHERE workspace_id = $1`, testWorkspaceID).Scan(&commentsBefore)
	dbfx.QueryRow(t, `SELECT count(*) FROM issue_handoff_dispatch WHERE workspace_id = $1`, testWorkspaceID).Scan(&intentsBefore)
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id = $1)`, testWorkspaceID).Scan(&tasksBefore)

	// Switching step_watchdog to on enables CanMutate on corrected findings; off returns none.
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog}', '{"mode":"on","after_minutes":5}'::jsonb) WHERE id = $1`, testWorkspaceID)
	wsOn, _ := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	onFindings, onPolicy, err := testHandler.checkCorrectedStepWatchdogIssues(ctx, wsOn.ID, wsOn.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if !onPolicy.CanMutate() || len(onFindings) == 0 || !onFindings[0].CanMutate {
		t.Fatalf("on policy/findings did not mark CanMutate: policy=%+v findings=%d", onPolicy, len(onFindings))
	}
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{step_watchdog}', '{"mode":"off","after_minutes":5}'::jsonb) WHERE id = $1`, testWorkspaceID)
	wsOff, _ := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	offFindings, _, err := testHandler.checkCorrectedStepWatchdogIssues(ctx, wsOff.ID, wsOff.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if len(offFindings) != 0 {
		t.Fatalf("off mode returned %d findings, want 0", len(offFindings))
	}

	var commentsAfter, intentsAfter, tasksAfter int
	dbfx.QueryRow(t, `SELECT count(*) FROM comment WHERE workspace_id = $1`, testWorkspaceID).Scan(&commentsAfter)
	dbfx.QueryRow(t, `SELECT count(*) FROM issue_handoff_dispatch WHERE workspace_id = $1`, testWorkspaceID).Scan(&intentsAfter)
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id = $1)`, testWorkspaceID).Scan(&tasksAfter)
	if commentsAfter != commentsBefore || intentsAfter != intentsBefore || tasksAfter != tasksBefore {
		t.Fatalf("V12 mutation leak: comments %d->%d intents %d->%d tasks %d->%d", commentsBefore, commentsAfter, intentsBefore, intentsAfter, tasksBefore, tasksAfter)
	}
}

func mustMarshalSettings(t *testing.T, m map[string]json.RawMessage) []byte {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

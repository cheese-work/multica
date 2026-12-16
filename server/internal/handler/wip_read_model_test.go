package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-13096 (CHE-12905 PR 3, server half): the read model, resume endpoint,
// wip_owner filter and wip_cap patch field the web UI of CHE-12945 renders.

type wipHoldView struct {
	Reason   string `json:"reason"`
	Scope    string `json:"scope"`
	Since    string `json:"since"`
	Limit    *int   `json:"limit"`
	InFlight *int64 `json:"in_flight"`
	TaskID   string `json:"task_id"`
}

type wipParkedView struct {
	ParkedAt   string  `json:"parked_at"`
	From       string  `json:"from"`
	IdleSince  string  `json:"idle_since"`
	TTLHours   float64 `json:"ttl_hours"`
	OwnerID    string  `json:"owner_id"`
	ActivityID string  `json:"activity_id"`
}

type wipState struct {
	StartedAt *string        `json:"started_at"`
	OwnerID   *string        `json:"owner_id"`
	Hold      *wipHoldView   `json:"hold"`
	Parked    *wipParkedView `json:"parked"`
}

type wipIssueView struct {
	ID     string    `json:"id"`
	Status string    `json:"status"`
	WIP    *wipState `json:"wip"`
}

func getWIPIssue(t *testing.T, issueID string) wipIssueView {
	t.Helper()
	var got wipIssueView
	req := withURLParam(newRequest(http.MethodGet, "/api/issues/"+issueID, nil), "id", issueID)
	testutil.Call(t, testHandler.GetIssue, req).Want(http.StatusOK).JSON(&got)
	if got.WIP == nil {
		t.Fatalf("issue %s: the detail carries no wip object", issueID)
	}
	return got
}

func listWIPIssues(t *testing.T, query string) map[string]wipIssueView {
	t.Helper()
	var list struct {
		Issues []wipIssueView `json:"issues"`
	}
	testutil.Call(t, testHandler.ListIssues, newRequest(http.MethodGet, "/api/issues?"+query, nil)).Want(http.StatusOK).JSON(&list)
	byID := make(map[string]wipIssueView, len(list.Issues))
	for _, issue := range list.Issues {
		if issue.WIP == nil {
			t.Fatalf("list %q: issue %s carries no wip object", query, issue.ID)
		}
		byID[issue.ID] = issue
	}
	return byID
}

// holdRun queues a run of issueID for agentID and stamps the hold the claim
// path writes (MarkWIPHeldTasks), so the test reads it back through the API.
func holdRun(t *testing.T, f wipStartFixture, issueID string) string {
	t.Helper()
	var runtimeID string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, f.agentID).Scan(&runtimeID)
	taskID := dbfx.Task(t, f.agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "queued"})
	dbfx.Exec(t, `UPDATE agent_task_queue SET context = jsonb_build_object('wip_hold', jsonb_build_object(
		'reason', 'wip_cap', 'scope', 'owner', 'since', '2026-12-15T01:02:03Z'::timestamptz, 'limit', 1, 'in_flight', 1)) WHERE id = $1`, taskID)
	return taskID
}

func parkActivity(t *testing.T, issueID, ownerID, from string, at time.Time) string {
	t.Helper()
	var id string
	dbfx.QueryRow(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details, created_at)
		VALUES ($1, $2, 'system', 'wip_parked', jsonb_build_object('from', $3::text, 'to', 'backlog', 'idle_since', '2026-12-13T00:00:00Z',
			'ttl_hours', 24, 'wip_owner_id', $4::text), $5) RETURNING id::text`,
		testWorkspaceID, issueID, from, ownerID, at).Scan(&id)
	return id
}

func TestIssueExposesWIPStamp(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	started := getWIPIssue(t, f.busy)
	if started.WIP.StartedAt == nil || started.WIP.OwnerID == nil || *started.WIP.OwnerID != f.agentID {
		t.Fatalf("started issue: wip_started_at %v wip_owner_id %v, want a stamp for %s", started.WIP.StartedAt, started.WIP.OwnerID, f.agentID)
	}
	idle := getWIPIssue(t, f.todo(t, "idle"))
	if idle.WIP.StartedAt != nil || idle.WIP.OwnerID != nil {
		t.Fatalf("unstarted issue carries a stamp: %v %v", idle.WIP.StartedAt, idle.WIP.OwnerID)
	}
	// The stamp is in every list rendering, null included, not only the detail.
	for _, query := range []string{"status=in_progress&limit=100", "open_only=true"} {
		row, ok := listWIPIssues(t, query)[f.busy]
		if !ok || row.WIP.StartedAt == nil {
			t.Fatalf("list %q: stamp missing on the started issue (found %v)", query, ok)
		}
	}
}

func TestIssueExposesWIPHold(t *testing.T) {
	f := newWIPStartFixture(t, 1)
	held := f.todo(t, "held")
	taskID := holdRun(t, f, held)

	check := func(label string, got wipIssueView) {
		t.Helper()
		if got.WIP.Hold == nil {
			t.Fatalf("%s: wip.hold missing", label)
		}
		h := got.WIP.Hold
		if h.Reason != "wip_cap" || h.Scope != "owner" || h.Limit == nil || *h.Limit != 1 || h.InFlight == nil || *h.InFlight != 1 || h.TaskID != taskID {
			t.Fatalf("%s: wip_hold = %+v", label, h)
		}
		since, err := time.Parse(time.RFC3339, h.Since)
		if err != nil || !since.Equal(time.Date(2026, 12, 15, 1, 2, 3, 0, time.UTC)) {
			t.Fatalf("%s: since = %q (%v)", label, h.Since, err)
		}
	}
	check("detail", getWIPIssue(t, held))
	check("page", listWIPIssues(t, "status=todo&limit=100")[held])
	check("open_only", listWIPIssues(t, "open_only=true")[held])

	// An issue that is not held says nothing, and so does a started issue that
	// kept a hold on a queued run.
	if got := getWIPIssue(t, f.todo(t, "free")); got.WIP.Hold != nil {
		t.Fatalf("free issue reports a hold: %+v", got.WIP.Hold)
	}
	holdRun(t, f, f.busy)
	if got := getWIPIssue(t, f.busy); got.WIP.Hold != nil {
		t.Fatalf("started issue reports a hold: %+v", got.WIP.Hold)
	}
	// Claiming the run clears the hold, so the read clears with it.
	dbfx.Exec(t, `UPDATE agent_task_queue SET context = context - 'wip_hold' WHERE id = $1`, taskID)
	if got := getWIPIssue(t, held); got.WIP.Hold != nil {
		t.Fatalf("cleared hold still reported: %+v", got.WIP.Hold)
	}
}

func TestIssueExposesWIPParkedMarker(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	parked := f.todo(t, "parked", testutil.Cols{"status": "backlog"})
	activityID := parkActivity(t, parked, f.agentID, "in_progress", time.Now().Add(-time.Hour))

	check := func(label string, got wipIssueView) {
		t.Helper()
		p := got.WIP.Parked
		if p == nil {
			t.Fatalf("%s: wip.parked missing", label)
		}
		if p.From != "in_progress" || p.OwnerID != f.agentID || p.ActivityID != activityID || p.TTLHours != 24 || p.IdleSince != "2026-12-13T00:00:00Z" || p.ParkedAt == "" {
			t.Fatalf("%s: wip_parked = %+v", label, p)
		}
	}
	check("detail", getWIPIssue(t, parked))
	check("page", listWIPIssues(t, "status=backlog&limit=100")[parked])
	check("open_only", listWIPIssues(t, "open_only=true")[parked])

	// A person who moves the issue afterwards has decided where it goes: the
	// parked mark goes away. The sweep's own status write (system) does not.
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, action, details) VALUES ($1, $2, 'system', 'status_changed', '{"from":"in_progress","to":"backlog"}')`, testWorkspaceID, parked)
	check("after the sweep's own status write", getWIPIssue(t, parked))
	dbfx.Exec(t, `INSERT INTO activity_log (workspace_id, issue_id, actor_type, actor_id, action, details) VALUES ($1, $2, 'member', $3, 'status_changed', '{"from":"backlog","to":"todo"}')`, testWorkspaceID, parked, testUserID)
	if got := getWIPIssue(t, parked); got.WIP.Parked != nil {
		t.Fatalf("a member's move left the parked mark: %+v", got.WIP.Parked)
	}

	// Started again: no mark either.
	restarted := f.todo(t, "restarted", testutil.Cols{"status": "backlog"})
	parkActivity(t, restarted, f.agentID, "in_progress", time.Now().Add(-time.Hour))
	dbfx.Exec(t, `UPDATE issue SET status = 'in_progress' WHERE id = $1`, restarted)
	if got := getWIPIssue(t, restarted); got.WIP.Parked != nil {
		t.Fatalf("started issue keeps the parked mark: %+v", got.WIP.Parked)
	}
	// An issue never parked has none.
	if got := getWIPIssue(t, f.todo(t, "plain")); got.WIP.Parked != nil {
		t.Fatalf("plain issue reports a parked mark: %+v", got.WIP.Parked)
	}
}

func resumeRequest(issueID string) *http.Request {
	return withURLParam(newRequest(http.MethodPost, "/api/issues/"+issueID+"/wip/resume", map[string]any{}), "id", issueID)
}

func TestResumeParkedIssue(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	parked := f.todo(t, "parked", testutil.Cols{"status": "backlog"})
	parkActivity(t, parked, f.agentID, "in_progress", time.Now().Add(-time.Hour))

	var resumed wipIssueView
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(parked)).Want(http.StatusOK).JSON(&resumed)
	if resumed.WIP == nil || resumed.Status != "in_progress" || resumed.WIP.StartedAt == nil || resumed.WIP.OwnerID == nil || *resumed.WIP.OwnerID != f.agentID {
		t.Fatalf("resumed issue = %+v, want in_progress stamped for the owner", resumed)
	}
	if got := getWIPIssue(t, parked); got.WIP.Parked != nil {
		t.Fatalf("resumed issue is still marked parked: %+v", got.WIP.Parked)
	}
	// The mark is gone, so a second resume has nothing to resume.
	var refused struct {
		Code string `json:"code"`
	}
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(parked)).Want(http.StatusConflict).JSON(&refused)
	if refused.Code != "not_parked" {
		t.Fatalf("second resume code = %q, want not_parked", refused.Code)
	}
	// An issue that was never parked is refused the same way and left alone.
	plain := f.todo(t, "plain")
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(plain)).Want(http.StatusConflict)
	if status, stamped, _ := wipRow(t, plain); status != "todo" || stamped {
		t.Fatalf("refused resume changed the row: %s %v", status, stamped)
	}
}

func TestResumeParkedIssueIsAStartAtTheCap(t *testing.T) {
	f := newWIPStartFixture(t, 1) // the owner already holds f.busy
	parked := f.todo(t, "parked", testutil.Cols{"status": "backlog"})
	parkActivity(t, parked, f.agentID, "in_progress", time.Now().Add(-time.Hour))

	// An agent's resume is a start like any other: the cap refuses it.
	agentResume := withURLParam(agentRequest(http.MethodPost, "/api/issues/"+parked+"/wip/resume", map[string]any{}, f.agentID, f.taskID), "id", parked)
	var refused struct {
		Code string `json:"code"`
	}
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, agentResume).Want(http.StatusConflict).JSON(&refused)
	if refused.Code != "wip_full" {
		t.Fatalf("agent resume at the cap: code %q, want wip_full", refused.Code)
	}
	if status, stamped, _ := wipRow(t, parked); status != "backlog" || stamped {
		t.Fatalf("refused resume changed the row: %s %v", status, stamped)
	}
	// A member's resume goes through and is counted, as a member's start does.
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(parked)).Want(http.StatusOK)
	if status, stamped, owner := wipRow(t, parked); status != "in_progress" || !stamped || owner != f.agentID {
		t.Fatalf("member resume: %s %v %s", status, stamped, owner)
	}
}

func TestResumeFallsBackWhenTheParkedStatusIsNotStarted(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	parked := f.todo(t, "parked", testutil.Cols{"status": "backlog"})
	// A hand-written or stale activity naming an unstarted status must not turn
	// the resume into a no-op move.
	parkActivity(t, parked, f.agentID, "todo", time.Now().Add(-time.Hour))
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(parked)).Want(http.StatusOK)
	if status, stamped, _ := wipRow(t, parked); status != "in_progress" || !stamped {
		t.Fatalf("fallback resume: %s %v", status, stamped)
	}
}

func TestListIssuesWIPOwnerFilter(t *testing.T) {
	f := newWIPStartFixture(t, 5)
	other := dbfx.Agent(t, "wip-other-"+strconv.FormatInt(time.Now().UnixNano(), 36), dbfx.Runtime(t, "wip-other-rt-"+strconv.FormatInt(time.Now().UnixNano(), 36), testutil.Cols{"visibility": "public"}))
	theirs := dbfx.Issue(t, "theirs", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": other})
	idle := f.todo(t, "idle")

	for _, query := range []string{"wip_owner=" + f.agentID + "&limit=100", "wip_owner=" + f.agentID + "&open_only=true"} {
		got := listWIPIssues(t, query)
		if _, ok := got[f.busy]; !ok {
			t.Errorf("%q: the owner's started issue is missing", query)
		}
		if _, ok := got[theirs]; ok {
			t.Errorf("%q: another owner's issue is listed", query)
		}
		if _, ok := got[idle]; ok {
			t.Errorf("%q: an unstamped issue is listed", query)
		}
	}
	if _, ok := listWIPIssues(t, "wip_owner="+other+"&limit=100")[theirs]; !ok {
		t.Error("the other owner's own filter does not list its issue")
	}
	for _, query := range []string{"wip_owner=nope", "wip_owner=nope&open_only=true"} {
		testutil.Call(t, testHandler.ListIssues, newRequest(http.MethodGet, "/api/issues?"+query, nil)).Want(http.StatusBadRequest)
	}
}

type wipAgentView struct {
	ID  string `json:"id"`
	WIP *struct {
		Count   int64 `json:"count"`
		Limit   int   `json:"limit"`
		Enabled bool  `json:"enabled"`
	} `json:"wip"`
}

func TestAgentExposesOwnerWIPCount(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	// A started issue of another owner and an unstarted one of this owner do not count.
	dbfx.Issue(t, "elsewhere", testutil.Cols{"status": "in_progress"})
	f.todo(t, "not started")
	second := f.todo(t, "second")
	dbfx.Exec(t, `UPDATE issue SET status = 'in_review' WHERE id = $1`, second)

	expect := func(label string, got wipAgentView, count int64, limit int) {
		t.Helper()
		if got.WIP == nil {
			t.Fatalf("%s: wip missing", label)
		}
		if got.WIP.Count != count || got.WIP.Limit != limit || got.WIP.Enabled != (limit > 0) {
			t.Fatalf("%s: wip = %+v, want count %d limit %d", label, *got.WIP, count, limit)
		}
	}
	var detail wipAgentView
	req := withURLParam(newRequest(http.MethodGet, "/api/agents/"+f.agentID, nil), "id", f.agentID)
	testutil.Call(t, testHandler.GetAgent, req).Want(http.StatusOK).JSON(&detail)
	expect("detail", detail, 2, 3)

	var list []wipAgentView
	testutil.Call(t, testHandler.ListAgents, newRequest(http.MethodGet, "/api/agents?workspace_id="+testWorkspaceID, nil)).Want(http.StatusOK).JSON(&list)
	for _, a := range list {
		if a.ID == f.agentID {
			expect("list", a, 2, 3)
			goto listed
		}
	}
	t.Fatal("agent missing from the list")
listed:

	// The count follows the same rules as the cap's own counter: a passive
	// coordinator (open child, no live run) is not counted unless the workspace says so.
	dbfx.Issue(t, "child", testutil.Cols{"status": "todo", "parent_issue_id": second})
	testutil.Call(t, testHandler.GetAgent, req).Want(http.StatusOK).JSON(&detail)
	expect("coordinator excluded", detail, 1, 3)
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{wip_cap,exclude_coordinators}', 'false') WHERE id = $1`, testWorkspaceID)
	testutil.Call(t, testHandler.GetAgent, req).Want(http.StatusOK).JSON(&detail)
	expect("coordinator counted", detail, 2, 3)

	// The cap is off: the count is still there, the limit is 0. Without the
	// key, coordinators are excluded again (the default).
	dbfx.Exec(t, `UPDATE workspace SET settings = settings - 'wip_cap' WHERE id = $1`, testWorkspaceID)
	testutil.Call(t, testHandler.GetAgent, req).Want(http.StatusOK).JSON(&detail)
	expect("cap off", detail, 1, 0)
}

func TestWorkspaceWIPCapPatchField(t *testing.T) {
	ctx := context.Background()
	workspace, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, workspace.Settings, testWorkspaceID)
	})
	others := map[string]any{"compact_prompt": "Keep SHAs.", "idle_started_guard": map[string]any{"mode": "shadow"}}
	seeded, _ := json.Marshal(others)
	dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, seeded, testWorkspaceID)

	patch := func(body map[string]any, want int) (settings map[string]any, errBody string) {
		t.Helper()
		request := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body), "id", testWorkspaceID)
		rec := testutil.Call(t, testHandler.UpdateWorkspace, request).Want(want)
		stored, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(stored.Settings, &settings); err != nil {
			t.Fatal(err)
		}
		return settings, rec.Body.String()
	}
	keepsOthers := func(settings map[string]any) {
		t.Helper()
		for key, value := range others {
			if !reflect.DeepEqual(settings[key], value) {
				t.Errorf("settings[%q] = %v, want %v", key, settings[key], value)
			}
		}
	}

	settings, _ := patch(map[string]any{"wip_cap": map[string]any{"limit": 3}}, http.StatusOK)
	if want := map[string]any{"limit": float64(3)}; !reflect.DeepEqual(settings["wip_cap"], want) {
		t.Fatalf("wip_cap = %v, want %v", settings["wip_cap"], want)
	}
	keepsOthers(settings)

	// Named fields overwrite; unnamed ones keep their saved value.
	settings, _ = patch(map[string]any{"wip_cap": map[string]any{"finish_first": true, "max_wait_minutes": 90, "urgent_bypass": false}}, http.StatusOK)
	want := map[string]any{"limit": float64(3), "finish_first": true, "max_wait_minutes": float64(90), "urgent_bypass": false}
	if !reflect.DeepEqual(settings["wip_cap"], want) {
		t.Fatalf("wip_cap after a partial patch = %v, want %v", settings["wip_cap"], want)
	}
	keepsOthers(settings)

	// The decay keys of the sweep (CHE-12944) have their own field.
	settings, _ = patch(map[string]any{"wip_decay": map[string]any{"mode": "shadow", "in_progress_hours": 24, "blocked_hours": 72.5, "long_statuses": []string{"blocked", "need_decision"}}}, http.StatusOK)
	wantDecay := map[string]any{"mode": "shadow", "in_progress_hours": float64(24), "blocked_hours": 72.5, "long_statuses": []any{"blocked", "need_decision"}}
	if !reflect.DeepEqual(settings["wip_decay"], wantDecay) {
		t.Fatalf("wip_decay = %v, want %v", settings["wip_decay"], wantDecay)
	}
	settings, _ = patch(map[string]any{"wip_decay": map[string]any{"mode": "act"}}, http.StatusOK)
	if settings["wip_decay"].(map[string]any)["mode"] != "act" || settings["wip_decay"].(map[string]any)["blocked_hours"] != 72.5 {
		t.Fatalf("partial decay patch = %v", settings["wip_decay"])
	}
	if !reflect.DeepEqual(settings["wip_cap"], want) {
		t.Fatalf("decay patch touched wip_cap: %v", settings["wip_cap"])
	}
	keepsOthers(settings)

	// A wip_cap saved as something else than an object is replaced, not merged into.
	dbfx.Exec(t, `UPDATE workspace SET settings = jsonb_set(settings, '{wip_cap}', '7') WHERE id = $1`, testWorkspaceID)
	settings, _ = patch(map[string]any{"wip_cap": map[string]any{"limit": 2}}, http.StatusOK)
	if !reflect.DeepEqual(settings["wip_cap"], map[string]any{"limit": float64(2)}) {
		t.Fatalf("wip_cap over a scalar = %v", settings["wip_cap"])
	}

	// Validation names the field and leaves the saved value alone.
	bad := []struct {
		field string
		body  map[string]any
	}{
		{"limit", map[string]any{"limit": -1}},
		{"limit", map[string]any{"limit": 51}},
		{"limit", map[string]any{"limit": 2.5}},
		{"limit", map[string]any{"limit": "3"}},
		{"limit", map[string]any{"limit": nil}},
		{"finish_first", map[string]any{"finish_first": "yes"}},
		{"urgent_bypass", map[string]any{"urgent_bypass": 1}},
		{"exclude_coordinators", map[string]any{"exclude_coordinators": nil}},
		{"max_wait_minutes", map[string]any{"max_wait_minutes": 0}},
		{"max_wait_minutes", map[string]any{"max_wait_minutes": 100000}},
		{"max_wait_minutes", map[string]any{"max_wait_minutes": 1.5}},
		{"surprise", map[string]any{"surprise": 1}},
	}
	for _, c := range bad {
		_, body := patch(map[string]any{"wip_cap": c.body}, http.StatusBadRequest)
		if !strings.Contains(body, c.field) {
			t.Errorf("wip_cap %v: error %q does not name %q", c.body, body, c.field)
		}
	}
	for _, invalid := range []any{"on", 3, []any{}, nil} {
		patch(map[string]any{"wip_cap": invalid}, http.StatusBadRequest)
	}
	badDecay := []struct {
		field string
		body  map[string]any
	}{
		{"mode", map[string]any{"mode": "on"}},
		{"mode", map[string]any{"mode": nil}},
		{"in_progress_hours", map[string]any{"in_progress_hours": 0}},
		{"in_progress_hours", map[string]any{"in_progress_hours": 721}},
		{"blocked_hours", map[string]any{"blocked_hours": "72"}},
		{"long_statuses", map[string]any{"long_statuses": "blocked"}},
		{"long_statuses", map[string]any{"long_statuses": []any{""}}},
		{"long_statuses", map[string]any{"long_statuses": []any{1}}},
		{"surprise", map[string]any{"surprise": 1}},
	}
	for _, c := range badDecay {
		_, body := patch(map[string]any{"wip_decay": c.body}, http.StatusBadRequest)
		if !strings.Contains(body, c.field) {
			t.Errorf("wip_decay %v: error %q does not name %q", c.body, body, c.field)
		}
	}
	for _, invalid := range []any{"on", 3, nil} {
		patch(map[string]any{"wip_decay": invalid}, http.StatusBadRequest)
	}
	stored, _ := patch(map[string]any{"wip_cap": map[string]any{"limit": 4}}, http.StatusOK)
	if stored["wip_cap"].(map[string]any)["limit"] != float64(4) {
		t.Fatalf("limit after the rejected writes = %v", stored["wip_cap"])
	}
}

// Two admins hold the same stale copy of the settings. Each saves one field
// through the patch; neither write reverts the other's, or a key the other
// changed in between, which a whole-object `settings` write would.
func TestWorkspaceWIPCapPatchFromStaleClients(t *testing.T) {
	ctx := context.Background()
	workspace, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, workspace.Settings, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = '{"compact_prompt":"v1"}' WHERE id = $1`, testWorkspaceID)

	// Both clients cached {"compact_prompt":"v1"}. Another admin changes an
	// unrelated key after that; the patches below never send the cached blob.
	dbfx.Exec(t, `UPDATE workspace SET settings = settings || '{"compact_prompt":"v2","run_guard":{"mode":"warn"}}' WHERE id = $1`, testWorkspaceID)

	send := func(body map[string]any) {
		t.Helper()
		request := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body), "id", testWorkspaceID)
		testutil.Call(t, testHandler.UpdateWorkspace, request).Want(http.StatusOK)
	}
	send(map[string]any{"wip_cap": map[string]any{"limit": 3}})
	send(map[string]any{"wip_cap": map[string]any{"finish_first": true}})
	send(map[string]any{"wip_decay": map[string]any{"mode": "shadow"}})

	var settings map[string]any
	stored, _ := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err := json.Unmarshal(stored.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["compact_prompt"] != "v2" || !reflect.DeepEqual(settings["run_guard"], map[string]any{"mode": "warn"}) {
		t.Fatalf("a patch reverted another admin's newer settings: %v", settings)
	}
	if !reflect.DeepEqual(settings["wip_cap"], map[string]any{"limit": float64(3), "finish_first": true}) {
		t.Fatalf("wip_cap = %v, want both patched fields", settings["wip_cap"])
	}
	if !reflect.DeepEqual(settings["wip_decay"], map[string]any{"mode": "shadow"}) {
		t.Fatalf("wip_decay = %v", settings["wip_decay"])
	}
}

// The patch fields change what agents are allowed to start: a machine
// credential never writes them.
func TestWorkspaceWIPCapPatchRefusesMachineCredentials(t *testing.T) {
	f := newWIPStartFixture(t, 3)
	for _, field := range []string{"wip_cap", "wip_decay"} {
		body := map[string]any{field: map[string]any{"mode": "off", "limit": 1}}
		if field == "wip_cap" {
			body = map[string]any{field: map[string]any{"limit": 1}}
		}
		request := withURLParam(agentRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body, f.agentID, f.taskID), "id", testWorkspaceID)
		rec := testutil.Call(t, testHandler.UpdateWorkspace, request)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s by a machine credential: status %d, want 403 (%s)", field, rec.Code, rec.Body.String())
		}
	}
}

func tableRows(t *testing.T, filters map[string]any) map[string]wipIssueView {
	t.Helper()
	req := newRequest(http.MethodPost, "/api/issues/table/rows", map[string]any{
		"query": map[string]any{
			"scope":   map[string]any{"kind": "workspace"},
			"filters": filters,
			"sort":    map[string]any{"field": "position", "direction": "asc"},
		},
		"group": map[string]any{"kind": "none"},
		"page":  map[string]any{"limit": 100},
	})
	var resp struct {
		Total int64 `json:"total"`
		Rows  []struct {
			Issue wipIssueView `json:"issue"`
		} `json:"rows"`
	}
	testutil.Call(t, testHandler.ListIssueTableRows, req).Want(http.StatusOK).JSON(&resp)
	byID := make(map[string]wipIssueView, len(resp.Rows))
	for _, row := range resp.Rows {
		if row.Issue.WIP == nil {
			t.Fatalf("table row %s carries no wip object", row.Issue.ID)
		}
		byID[row.Issue.ID] = row.Issue
	}
	return byID
}

func TestTableRowsCarryWIPAndFilterByOwner(t *testing.T) {
	f := newWIPStartFixture(t, 5)
	held := f.todo(t, "held")
	holdRun(t, f, held)
	parked := f.todo(t, "parked", testutil.Cols{"status": "backlog"})
	parkActivity(t, parked, f.agentID, "in_progress", time.Now().Add(-time.Hour))
	other := dbfx.Agent(t, "wip-table-other-"+strconv.FormatInt(time.Now().UnixNano(), 36), dbfx.Runtime(t, "wip-table-rt-"+strconv.FormatInt(time.Now().UnixNano(), 36), testutil.Cols{"visibility": "public"}))
	theirs := dbfx.Issue(t, "theirs", testutil.Cols{"status": "in_progress", "assignee_type": "agent", "assignee_id": other})

	all := tableRows(t, map[string]any{})
	if all[f.busy].WIP.StartedAt == nil || all[held].WIP.Hold == nil || all[parked].WIP.Parked == nil {
		t.Fatalf("table rows lack the stamp, hold or parked mark: %+v %+v %+v", all[f.busy].WIP, all[held].WIP, all[parked].WIP)
	}
	owned := tableRows(t, map[string]any{"wip_owner": f.agentID})
	if len(owned) != 1 || owned[f.busy].ID == "" {
		t.Fatalf("wip_owner rows = %d, want only the owner's started issue", len(owned))
	}
	if _, ok := owned[theirs]; ok {
		t.Fatal("another owner's issue is in the filtered rows")
	}
	req := newRequest(http.MethodPost, "/api/issues/table/rows", map[string]any{
		"query": map[string]any{"scope": map[string]any{"kind": "workspace"}, "filters": map[string]any{"wip_owner": "nope"}, "sort": map[string]any{"field": "position", "direction": "asc"}},
		"group": map[string]any{"kind": "none"}, "page": map[string]any{"limit": 10},
	})
	testutil.Call(t, testHandler.ListIssueTableRows, req).Want(http.StatusBadRequest)
}

// A person moves the issue between the parked check and the write: the move
// wins, the resume answers 409 and writes nothing.
func TestResumeLosesToAConcurrentMove(t *testing.T) {
	f := newWIPStartFixture(t, 5)
	parked := f.todo(t, "parked", testutil.Cols{"status": "backlog"})
	parkActivity(t, parked, f.agentID, "in_progress", time.Now().Add(-time.Hour))
	wipResumeBeforeWrite = func() {
		req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+parked, map[string]any{"status": "todo"}), "id", parked)
		testutil.Call(t, testHandler.UpdateIssue, req).Want(http.StatusOK)
	}
	t.Cleanup(func() { wipResumeBeforeWrite = func() {} })

	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(parked)).Want(http.StatusConflict)
	if status, stamped, _ := wipRow(t, parked); status != "todo" || stamped {
		t.Fatalf("the concurrent move was overwritten: status %s stamped %v", status, stamped)
	}
}

// 3.0 is a whole number to the validator but not to the readers: stored raw, a
// limit of 3.0 reads as off. The patch stores the canonical form.
func TestWorkspaceWIPCapPatchCanonicalizesIntegers(t *testing.T) {
	ctx := context.Background()
	workspace, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, workspace.Settings, testWorkspaceID)
	})
	body := map[string]any{
		"wip_cap":   json.RawMessage(`{"limit":3.0,"max_wait_minutes":90.0,"finish_first":true}`),
		"wip_decay": json.RawMessage(`{"in_progress_hours":24.0,"mode":"act"}`),
	}
	request := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body), "id", testWorkspaceID)
	testutil.Call(t, testHandler.UpdateWorkspace, request).Want(http.StatusOK)

	stored, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	if got := service.WIPCapFromSettings(stored.Settings); got.Limit != 3 {
		t.Fatalf("effective limit = %d, want 3 (settings %s)", got.Limit, stored.Settings)
	}
	var minutesReadable bool
	dbfx.QueryRow(t, `SELECT settings -> 'wip_cap' ->> 'max_wait_minutes' ~ '^[0-9]{1,5}$' FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&minutesReadable)
	if !minutesReadable {
		t.Fatalf("max_wait_minutes is not stored as an integer: %s", stored.Settings)
	}
	if got := wipDecaySettingsFrom(stored.Settings); got.Mode != "act" || got.ShortHours != 24 {
		t.Fatalf("effective decay = %+v", got)
	}
}

// The parked mark as the sweep of CHE-12944 writes it, not a hand-made row:
// stale started issue -> SweepWIPDecay -> issue read -> resume.
func TestParkedBySweepIsReadAndResumed(t *testing.T) {
	fixture := newDecayFixture(t, "in_progress", 25)
	fixture.sweep(t)
	if got := fixture.status(t); got != "backlog" {
		t.Fatalf("the sweep left the issue in %s", got)
	}
	got := getWIPIssue(t, fixture.issue)
	if got.WIP.StartedAt != nil || got.WIP.Parked == nil {
		t.Fatalf("after the sweep: wip = %+v, want unstamped and parked", got.WIP)
	}
	p := got.WIP.Parked
	if p.From != "in_progress" || p.OwnerID != fixture.agent || p.TTLHours != 24 || p.IdleSince == "" || p.ActivityID == "" {
		t.Fatalf("parked mark = %+v", p)
	}
	for _, row := range []wipIssueView{listWIPIssues(t, "status=backlog&limit=100")[fixture.issue], tableRows(t, map[string]any{})[fixture.issue]} {
		if row.WIP.Parked == nil {
			t.Fatal("a list rendering lacks the parked mark of a swept issue")
		}
	}
	var resumed wipIssueView
	testutil.Call(t, testHandler.ResumeWIPParkedIssue, resumeRequest(fixture.issue)).Want(http.StatusOK).JSON(&resumed)
	if resumed.Status != "in_progress" || resumed.WIP == nil || resumed.WIP.StartedAt == nil || resumed.WIP.Parked != nil {
		t.Fatalf("resumed = %+v wip %+v", resumed, resumed.WIP)
	}
	// The next sweep finds it fresh: the resume is a new start with a new clock.
	fixture.sweep(t)
	if got := fixture.status(t); got != "in_progress" {
		t.Fatalf("a resumed issue was parked again at once: %s", got)
	}
}

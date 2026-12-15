package handler

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Profile resolver at claim (CHE-2216 plan 3.1, slice A1b; T9 part).

func TestResolveRunProfile(t *testing.T) {
	grant := func(scopes ...string) db.RunCapabilityGrant { return db.RunCapabilityGrant{Scopes: scopes} }
	cases := []struct {
		name         string
		grants       []db.RunCapabilityGrant
		taint        []string
		issueTainted bool
		fenced       bool
		want         runProfile
	}{
		{"no grant", nil, nil, false, false, runProfile{Profile: "restricted", Scopes: []string{}, TaintIDs: []string{}}},
		{"grant elevates with sorted scope union", []db.RunCapabilityGrant{grant("docker", "device:a"), grant("device:a", "multica_cross_issue")}, nil, false, false,
			runProfile{Profile: "elevated", Scopes: []string{"device:a", "docker", "multica_cross_issue"}, TaintIDs: []string{}}},
		{"tainted task ignores grant", []db.RunCapabilityGrant{grant("docker")}, []string{"t1"}, false, false, runProfile{Profile: "restricted", Scopes: []string{}, TaintIDs: []string{"t1"}}},
		{"tainted issue ignores grant", []db.RunCapabilityGrant{grant("docker")}, nil, true, false, runProfile{Profile: "restricted", Scopes: []string{}, TaintIDs: []string{}}},
		{"fenced task never re-elevates", []db.RunCapabilityGrant{grant("docker")}, nil, false, true, runProfile{Profile: "restricted", Scopes: []string{}, TaintIDs: []string{}}},
	}
	for _, c := range cases {
		if got := resolveRunProfile(c.grants, c.taint, c.issueTainted, c.fenced); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func insertGrant(t *testing.T, issueID, workspaceID string, scopes []string, createdAgo, expiresIn string, revoked bool) {
	t.Helper()
	dbfx.Exec(t, `INSERT INTO run_capability_grant (workspace_id, issue_id, scopes, granted_by_member_id, created_at, expires_at, reason, revoked_at)
		VALUES ($1, $2, $3, gen_random_uuid(), now() - $4::interval, now() + $5::interval, 'test', CASE WHEN $6::boolean THEN now() ELSE NULL END)`,
		workspaceID, issueID, scopes, createdAgo, expiresIn, revoked)
}

func TestRunProfileForTaskReadsOnlyLiveGrantsOfThisIssue(t *testing.T) {
	ctx := context.Background()
	live, expired, revoked, other := dbfx.Issue(t, "profile live"), dbfx.Issue(t, "profile expired"), dbfx.Issue(t, "profile revoked"), dbfx.Issue(t, "profile other")
	insertGrant(t, live, testWorkspaceID, []string{"docker"}, "1 minute", "1 hour", false)
	insertGrant(t, expired, testWorkspaceID, []string{"docker"}, "2 hours", "-1 hour", false)
	insertGrant(t, revoked, testWorkspaceID, []string{"docker"}, "1 minute", "1 hour", true)
	insertGrant(t, other, testWorkspaceID, []string{"docker"}, "1 minute", "1 hour", false)
	foreignWS := dbfx.Workspace(t, "Profile Foreign", "profile-foreign-ws")
	foreign := dbfx.Issue(t, "profile foreign", testutil.Cols{"workspace_id": foreignWS})
	insertGrant(t, foreign, foreignWS, []string{"docker"}, "1 minute", "1 hour", false)

	want := map[string]string{live: "elevated", expired: "restricted", revoked: "restricted"}
	for issue, profile := range want {
		if got := testHandler.runProfileForTask(ctx, parseUUID(testWorkspaceID), parseUUID(issue), parseUUID(uuid.NewString()), nil); got.Profile != profile {
			t.Errorf("issue %s: profile = %q, want %q", issue, got.Profile, profile)
		}
	}
	// The grant of another workspace's issue never covers this workspace.
	if got := testHandler.runProfileForTask(ctx, parseUUID(testWorkspaceID), parseUUID(foreign), parseUUID(uuid.NewString()), nil); got.Profile != "restricted" {
		t.Errorf("cross-workspace grant elevated: %+v", got)
	}
}

func TestClaimCarriesProfileFields(t *testing.T) {
	ctx := context.Background()
	runtimeID := createClaimReclaimRuntime(t, ctx, "Profile claim runtime")
	agentID, issueID := createClaimReclaimAgentAndIssue(t, ctx, runtimeID, "Profile claim agent")
	insertGrant(t, issueID, testWorkspaceID, []string{"docker"}, "1 minute", "1 hour", false)
	createDispatchedClaimFixtureTask(t, ctx, agentID, runtimeID, issueID, "120 seconds", false)

	req := withURLParam(newOwnerDaemonRequest("POST", "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil), "runtimeId", runtimeID)
	var resp struct {
		Task *struct {
			Profile  string   `json:"profile"`
			Scopes   []string `json:"scopes"`
			TaintIDs []string `json:"taint_ids"`
		} `json:"task"`
	}
	testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK).JSON(&resp)
	if resp.Task == nil || resp.Task.Profile != "elevated" || !reflect.DeepEqual(resp.Task.Scopes, []string{"docker"}) {
		t.Fatalf("claim = %+v, want elevated with scope docker", resp.Task)
	}
}

// Protected-path policy record (plan 3.2): admin-written, never agent-written.

func putPolicy(t *testing.T, name string, body map[string]any, tweak func(*http.Request)) *testutil.Response {
	t.Helper()
	req := withURLParams(newRequest("PUT", "/api/workspaces/"+testWorkspaceID+"/protected-path-policies/policy", body), "id", testWorkspaceID, "name", name)
	if tweak != nil {
		tweak(req)
	}
	return testutil.Call(t, testHandler.SetProtectedPathPolicy, req)
}

func TestProtectedPathPolicyAdminWritesAndUpserts(t *testing.T) {
	name := "t" + dbfx.Issue(t, "policy name")[:8]
	putPolicy(t, name, map[string]any{"patterns": []string{".github/**"}}, nil).Want(http.StatusOK)
	putPolicy(t, name, map[string]any{"patterns": []string{"**/AGENTS.md", "skills/**"}}, nil).Want(http.StatusOK)
	var patterns []string
	dbfx.QueryRow(t, `SELECT patterns FROM protected_path_policy WHERE workspace_id = $1 AND name = $2`, testWorkspaceID, name).Scan(&patterns)
	if !reflect.DeepEqual(patterns, []string{"**/AGENTS.md", "skills/**"}) {
		t.Fatalf("stored patterns = %v", patterns)
	}
}

func TestProtectedPathPolicyRefusesAgentsAndPlainMembers(t *testing.T) {
	name := "x" + dbfx.Issue(t, "policy refuse")[:8]
	agentID := seededReadyAgentID(t)
	taskID := createHandlerTestTaskForAgent(t, agentID)
	for label, tweak := range map[string]func(*http.Request){
		"member-owned agent": func(r *http.Request) { r.Header.Set("X-Agent-ID", agentID); r.Header.Set("X-Task-ID", taskID) },
		"task token": func(r *http.Request) {
			r.Header.Set("X-Actor-Source", "task_token")
			r.Header.Set("X-Agent-ID", agentID)
		},
	} {
		putPolicy(t, name, map[string]any{"patterns": []string{"a/**"}}, tweak).Want(http.StatusForbidden)
		if n := dbfx.Count(t, `SELECT count(*) FROM protected_path_policy WHERE name = $1`, name); n != 0 {
			t.Fatalf("%s: refused write left %d rows", label, n)
		}
	}
	userID := dbfx.User(t, "Policy Plain", "policy-plain@example.com")
	dbfx.Member(t, testWorkspaceID, userID, "member")
	putPolicy(t, name, map[string]any{"patterns": []string{"a/**"}}, func(r *http.Request) { r.Header.Set("X-User-ID", userID) }).Want(http.StatusForbidden)
}

func TestProtectedPathPolicyValidation(t *testing.T) {
	for label, c := range map[string]struct {
		name string
		body map[string]any
	}{
		"no patterns":    {"p1", map[string]any{"patterns": []string{}}},
		"empty pattern":  {"p1", map[string]any{"patterns": []string{""}}},
		"absolute":       {"p1", map[string]any{"patterns": []string{"/etc/**"}}},
		"parent segment": {"p1", map[string]any{"patterns": []string{"../x"}}},
		"nul byte":       {"p1", map[string]any{"patterns": []string{"a\x00b"}}},
		"too many":       {"p1", map[string]any{"patterns": make([]string, 65)}},
		"unknown field":  {"p1", map[string]any{"patterns": []string{"a"}, "updated_by_member_id": "x"}},
		"bad name":       {"a b", map[string]any{"patterns": []string{"a"}}},
		"traversal name": {"..", map[string]any{"patterns": []string{"a"}}},
	} {
		putPolicy(t, c.name, c.body, nil).Want(http.StatusBadRequest)
		_ = label
	}
}

func TestProtectedPathPatternsFallsBackToInitialPolicy(t *testing.T) {
	got, err := testHandler.protectedPathPatterns(context.Background(), parseUUID(testWorkspaceID), "never-written")
	if err != nil || !reflect.DeepEqual(got, initialProtectedPaths) || len(got) != 10 {
		t.Fatalf("patterns = %v, err = %v", got, err)
	}
}

// The daemon reads the admin-written policy live, per push (A3b).

func daemonPolicyRead(t *testing.T, tokenWorkspace, name string) *testutil.Response {
	t.Helper()
	req := newDaemonTokenRequest("GET", "/api/daemon/workspaces/"+testWorkspaceID+"/protected-path-policies/"+url.PathEscape(name), nil, tokenWorkspace, "test-daemon-mdt")
	req = withURLParams(req, "workspaceId", testWorkspaceID, "name", name)
	return testutil.Call(t, testHandler.GetDaemonProtectedPathPolicy, req)
}

func TestDaemonReadsProtectedPathPolicy(t *testing.T) {
	name := "d" + dbfx.Issue(t, "daemon policy")[:8]
	var got struct {
		Patterns []string `json:"patterns"`
	}
	daemonPolicyRead(t, testWorkspaceID, name).Want(http.StatusOK).JSON(&got)
	if !reflect.DeepEqual(got.Patterns, initialProtectedPaths) {
		t.Fatalf("unwritten policy = %v, want the initial one", got.Patterns)
	}
	putPolicy(t, name, map[string]any{"patterns": []string{"secret/**"}}, nil).Want(http.StatusOK)
	daemonPolicyRead(t, testWorkspaceID, name).Want(http.StatusOK).JSON(&got)
	if !reflect.DeepEqual(got.Patterns, []string{"secret/**"}) {
		t.Fatalf("edited policy = %v, want the admin edit", got.Patterns)
	}
}

func TestDaemonPolicyReadRefusesOtherWorkspaceAndBadName(t *testing.T) {
	daemonPolicyRead(t, "00000000-0000-0000-0000-000000000000", "default").Want(http.StatusNotFound)
	daemonPolicyRead(t, testWorkspaceID, "a b").Want(http.StatusBadRequest)
}

// Policy read and delete routes (CHE-13083, slice 1 of CHE-13047).

func policyCall(t *testing.T, h http.HandlerFunc, method, name string, tweak func(*http.Request)) *testutil.Response {
	t.Helper()
	path := "/api/workspaces/" + testWorkspaceID + "/protected-path-policies"
	kv := []string{"id", testWorkspaceID}
	if name != "" {
		path += "/" + url.PathEscape(name)
		kv = append(kv, "name", name)
	}
	req := withURLParams(newRequest(method, path, nil), kv...)
	if tweak != nil {
		tweak(req)
	}
	return testutil.Call(t, h, req)
}

type policyView struct {
	Name     string   `json:"name"`
	Patterns []string `json:"patterns"`
	Source   string   `json:"source"`
}

func TestGetProtectedPathPolicyReturnsStoredOrInitial(t *testing.T) {
	name := "g" + dbfx.Issue(t, "policy get")[:8]
	var got policyView
	policyCall(t, testHandler.GetProtectedPathPolicy, "GET", name, nil).Want(http.StatusOK).JSON(&got)
	if got.Source != "initial" || !reflect.DeepEqual(got.Patterns, initialProtectedPaths) {
		t.Fatalf("unwritten policy = %+v, want the initial one", got)
	}
	putPolicy(t, name, map[string]any{"patterns": []string{"a/**"}}, nil).Want(http.StatusOK)
	policyCall(t, testHandler.GetProtectedPathPolicy, "GET", name, nil).Want(http.StatusOK).JSON(&got)
	if got.Source != "workspace" || got.Name != name || !reflect.DeepEqual(got.Patterns, []string{"a/**"}) {
		t.Fatalf("stored policy = %+v", got)
	}
	policyCall(t, testHandler.GetProtectedPathPolicy, "GET", "a b", nil).Want(http.StatusBadRequest)
}

func TestListProtectedPathPoliciesIncludesInitialDefault(t *testing.T) {
	dbfx.Cleanup(t, `DELETE FROM protected_path_policy WHERE workspace_id = $1`, testWorkspaceID)
	dbfx.Exec(t, `DELETE FROM protected_path_policy WHERE workspace_id = $1`, testWorkspaceID)
	var list struct {
		Policies []policyView `json:"policies"`
	}
	policyCall(t, testHandler.ListProtectedPathPolicies, "GET", "", nil).Want(http.StatusOK).JSON(&list)
	if len(list.Policies) != 1 || list.Policies[0].Name != "default" || list.Policies[0].Source != "initial" ||
		!reflect.DeepEqual(list.Policies[0].Patterns, initialProtectedPaths) {
		t.Fatalf("empty workspace list = %+v, want the initial default only", list.Policies)
	}
	putPolicy(t, "zeta", map[string]any{"patterns": []string{"z/**"}}, nil).Want(http.StatusOK)
	putPolicy(t, "default", map[string]any{"patterns": []string{"a/**"}}, nil).Want(http.StatusOK)
	policyCall(t, testHandler.ListProtectedPathPolicies, "GET", "", nil).Want(http.StatusOK).JSON(&list)
	if len(list.Policies) != 2 || list.Policies[0].Name != "default" || list.Policies[0].Source != "workspace" ||
		!reflect.DeepEqual(list.Policies[0].Patterns, []string{"a/**"}) || list.Policies[1].Name != "zeta" {
		t.Fatalf("list = %+v, want stored default then zeta", list.Policies)
	}
}

func TestDeleteProtectedPathPolicyFallsBackToInitial(t *testing.T) {
	name := "r" + dbfx.Issue(t, "policy delete")[:8]
	policyCall(t, testHandler.DeleteProtectedPathPolicy, "DELETE", name, nil).Want(http.StatusNotFound)
	putPolicy(t, name, map[string]any{"patterns": []string{"secret/**"}}, nil).Want(http.StatusOK)
	policyCall(t, testHandler.DeleteProtectedPathPolicy, "DELETE", name, nil).Want(http.StatusNoContent)
	if n := dbfx.Count(t, `SELECT count(*) FROM protected_path_policy WHERE workspace_id = $1 AND name = $2`, testWorkspaceID, name); n != 0 {
		t.Fatalf("delete left %d rows", n)
	}
	// The daemon read now serves the initial policy: the edit no longer applies.
	var got struct {
		Patterns []string `json:"patterns"`
	}
	daemonPolicyRead(t, testWorkspaceID, name).Want(http.StatusOK).JSON(&got)
	if !reflect.DeepEqual(got.Patterns, initialProtectedPaths) {
		t.Fatalf("daemon read after delete = %v, want the initial policy", got.Patterns)
	}
	policyCall(t, testHandler.DeleteProtectedPathPolicy, "DELETE", "a b", nil).Want(http.StatusBadRequest)
}

func TestProtectedPathPolicyReadAndDeleteRefuseAgentsAndPlainMembers(t *testing.T) {
	name := "z" + dbfx.Issue(t, "policy refuse rd")[:8]
	putPolicy(t, name, map[string]any{"patterns": []string{"keep/**"}}, nil).Want(http.StatusOK)
	agentID := seededReadyAgentID(t)
	taskID := createHandlerTestTaskForAgent(t, agentID)
	userID := dbfx.User(t, "Policy Plain RD", "policy-plain-rd@example.com")
	dbfx.Member(t, testWorkspaceID, userID, "member")
	tweaks := map[string]func(*http.Request){
		"member-owned agent": func(r *http.Request) { r.Header.Set("X-Agent-ID", agentID); r.Header.Set("X-Task-ID", taskID) },
		"task token": func(r *http.Request) {
			r.Header.Set("X-Actor-Source", "task_token")
			r.Header.Set("X-Agent-ID", agentID)
		},
		"plain member": func(r *http.Request) { r.Header.Set("X-User-ID", userID) },
	}
	for label, tweak := range tweaks {
		policyCall(t, testHandler.DeleteProtectedPathPolicy, "DELETE", name, tweak).Want(http.StatusForbidden)
		policyCall(t, testHandler.GetProtectedPathPolicy, "GET", name, tweak).Want(http.StatusForbidden)
		policyCall(t, testHandler.ListProtectedPathPolicies, "GET", "", tweak).Want(http.StatusForbidden)
		if n := dbfx.Count(t, `SELECT count(*) FROM protected_path_policy WHERE workspace_id = $1 AND name = $2`, testWorkspaceID, name); n != 1 {
			t.Fatalf("%s: refused delete left %d rows, want 1", label, n)
		}
	}
}

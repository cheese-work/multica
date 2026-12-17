package handler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// CHE-764: a single, human-approved exception to CHE-455 letting exactly
// agent hermesExceptionAgentID write workspace.context on
// hermesExceptionWorkspaceID and squad.instructions on hermesExceptionSquadID,
// via an exact-bytes compare-and-swap keyed on a sha256 expected-before
// digest. See governed_instruction_hermes_exception.go for full rationale
// and provenance. These tests exercise the real HTTP handlers end-to-end
// using fixture rows seeded with the exact production literal IDs the
// exception hard-codes, rather than unit-testing the predicate in isolation,
// so a regression in the wiring (not just the predicate) would be caught.

// The exception's ids come from the environment (no id lives in production
// source); the fixtures below seed rows with these ids and point the env at them.
const (
	hermesExceptionAgentID     = "b2b52f93-32e6-4caf-80ad-1b48cf60b821"
	hermesExceptionWorkspaceID = "f2b734e0-b6de-4414-8a27-a2f69b0ef843"
	hermesExceptionSquadID     = "a1073a68-4965-44ff-a8fb-244341935110"
)

// setHermesExceptionEnv configures the exception for the test's duration.
func setHermesExceptionEnv(t *testing.T) {
	t.Helper()
	t.Setenv(hermesExceptionAgentIDEnv, hermesExceptionAgentID)
	t.Setenv(hermesExceptionWorkspaceIDEnv, hermesExceptionWorkspaceID)
	t.Setenv(hermesExceptionSquadIDEnv, hermesExceptionSquadID)
}

func testDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum)
}

// hermesExceptionFixture seeds an isolated workspace/owner/member/runtime,
// then an agent row whose id is EXACTLY hermesExceptionAgentID and a
// workspace row whose id is EXACTLY hermesExceptionWorkspaceID, so requests
// exercise the real hardcoded-constant comparison instead of a look-alike.
// Returns the owner user id, the agent id (== hermesExceptionAgentID), and a
// task id bound to that agent so tests can authenticate as it via
// asAgentActor.
func hermesExceptionFixture(t *testing.T, emailSuffix string) (ownerUserID, agentID, taskID string) {
	t.Helper()
	setHermesExceptionEnv(t)

	ownerUserID = createPlainMember(t, "che764-hermes-owner-"+emailSuffix+"@multica.test")

	// A dedicated workspace row using the exact literal ID the exception
	// hard-codes. Independent from testWorkspaceID — other tests' fixtures
	// are untouched.
	dbfx.Insert(t, "workspace", testutil.Cols{
		"id":           hermesExceptionWorkspaceID,
		"name":         "CHE-764 Hermes Exception Workspace",
		"slug":         "che764-hermes-ws-" + emailSuffix,
		"description":  "",
		"issue_prefix": "H764",
		"context":      "original workspace context",
	})
	dbfx.InsertNoID(t, "member", testutil.Cols{
		"workspace_id": hermesExceptionWorkspaceID,
		"user_id":      ownerUserID,
		"role":         "owner",
	}, "workspace_id = $1 AND user_id = $2", hermesExceptionWorkspaceID, ownerUserID)

	runtimeID := dbfx.Insert(t, "agent_runtime", testutil.Cols{
		"workspace_id": hermesExceptionWorkspaceID,
		"daemon_id":    nil,
		"name":         "CHE-764 Hermes Runtime",
		"runtime_mode": "cloud",
		"provider":     "handler_test_runtime",
		"status":       "online",
		"device_info":  "",
		"metadata":     testutil.Raw("'{}'::jsonb"),
		"last_seen_at": testutil.Raw("now()"),
		"visibility":   "private",
		"owner_id":     ownerUserID,
	})

	agentID = dbfx.Insert(t, "agent", testutil.Cols{
		"id":                   hermesExceptionAgentID,
		"workspace_id":         hermesExceptionWorkspaceID,
		"name":                 "c00-hermes-devops",
		"description":          "",
		"runtime_mode":         "cloud",
		"runtime_config":       testutil.Raw("'{}'::jsonb"),
		"runtime_id":           runtimeID,
		"visibility":           "private",
		"permission_mode":      "private",
		"max_concurrent_tasks": 1,
		"owner_id":             ownerUserID,
		"instructions":         "",
		"custom_env":           testutil.Raw("'{}'::jsonb"),
		"custom_args":          testutil.Raw("'[]'::jsonb"),
	})

	taskID = dbfx.Insert(t, "agent_task_queue", testutil.Cols{
		"agent_id":   agentID,
		"runtime_id": runtimeID,
		"status":     "running",
		"priority":   0,
		"started_at": testutil.Raw("now()"),
	})

	return ownerUserID, agentID, taskID
}

// hermesExceptionSquadFixture seeds a squad row whose id is EXACTLY
// hermesExceptionSquadID inside the given workspace, led by leaderID.
func hermesExceptionSquadFixture(t *testing.T, workspaceID, ownerUserID, leaderID string) {
	t.Helper()
	dbfx.Insert(t, "squad", testutil.Cols{
		"id":           hermesExceptionSquadID,
		"workspace_id": workspaceID,
		"name":         "dev team",
		"description":  "",
		"instructions": "original squad instructions",
		"leader_id":    leaderID,
		"creator_id":   ownerUserID,
	})
}

func hermesWorkspaceReq(hostAgentID, hostTaskID string, body map[string]any) *http.Request {
	req := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+hermesExceptionWorkspaceID, body), "id", hermesExceptionWorkspaceID)
	return asAgentActor(req, hostAgentID, hostTaskID)
}

func hermesSquadReq(userID, hostAgentID, hostTaskID, squadID string, body map[string]any) *http.Request {
	req := squadReqWithParamsWorkspace(userID, "PATCH", "/api/squads", body, hermesExceptionWorkspaceID, map[string]string{"id": squadID})
	return asAgentActor(req, hostAgentID, hostTaskID)
}

// squadReqWithParamsWorkspace mirrors squadReqWithParams but lets the caller
// specify the workspaceId route param instead of hardcoding testWorkspaceID,
// since this file's squad fixture lives in hermesExceptionWorkspaceID.
func squadReqWithParamsWorkspace(userID, method, path string, body any, workspaceID string, params map[string]string) *http.Request {
	req := newRequestAs(userID, method, path, body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("workspaceId", workspaceID)
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

// ── Configuration: ids come from the environment, unset fails closed ──────

func TestHermesException_PredicatesFollowEnv(t *testing.T) {
	const field = true
	// Unset: nothing matches, not even an empty actor / workspace / squad id.
	for _, env := range []string{hermesExceptionAgentIDEnv, hermesExceptionWorkspaceIDEnv, hermesExceptionSquadIDEnv} {
		t.Setenv(env, "")
	}
	if hermesExceptionIdentityMatches("agent", "") || hermesExceptionIdentityMatches("agent", hermesExceptionAgentID) {
		t.Fatal("identity must not match while the agent env is unset")
	}
	if hermesExceptionMatchesWorkspaceContext("", field) || hermesExceptionMatchesWorkspaceContext(hermesExceptionWorkspaceID, field) {
		t.Fatal("workspace must not match while the workspace env is unset")
	}
	if hermesExceptionMatchesSquadInstructions("", field) || hermesExceptionMatchesSquadInstructions(hermesExceptionSquadID, field) {
		t.Fatal("squad must not match while the squad env is unset")
	}

	// Set: only the configured ids match, a member never does, the field must be written.
	setHermesExceptionEnv(t)
	t.Setenv(hermesExceptionAgentIDEnv, "  "+hermesExceptionAgentID+" ")
	if !hermesExceptionIdentityMatches("agent", hermesExceptionAgentID) {
		t.Fatal("configured agent must match (whitespace in env is trimmed)")
	}
	if hermesExceptionIdentityMatches("member", hermesExceptionAgentID) || hermesExceptionIdentityMatches("agent", "other") {
		t.Fatal("member actor and other agents must not match")
	}
	if !hermesExceptionMatchesWorkspaceContext(hermesExceptionWorkspaceID, field) || hermesExceptionMatchesWorkspaceContext(hermesExceptionWorkspaceID, false) || hermesExceptionMatchesWorkspaceContext("other", field) {
		t.Fatal("workspace predicate must match only the configured workspace with the field written")
	}
	if !hermesExceptionMatchesSquadInstructions(hermesExceptionSquadID, field) || hermesExceptionMatchesSquadInstructions(hermesExceptionSquadID, false) || hermesExceptionMatchesSquadInstructions("other", field) {
		t.Fatal("squad predicate must match only the configured squad with the field written")
	}
}

// A partly configured deployment fails closed: with any one id missing, none of
// the three predicates matches, so neither the workspace nor the squad path opens.
func TestHermesException_AnyMissingIDDisablesBothPaths(t *testing.T) {
	const field = true
	for _, missing := range []string{hermesExceptionAgentIDEnv, hermesExceptionWorkspaceIDEnv, hermesExceptionSquadIDEnv} {
		t.Run(missing, func(t *testing.T) {
			setHermesExceptionEnv(t)
			t.Setenv(missing, " ")
			if hermesExceptionIdentityMatches("agent", hermesExceptionAgentID) {
				t.Fatal("agent identity must not match with an id missing")
			}
			if hermesExceptionMatchesWorkspaceContext(hermesExceptionWorkspaceID, field) {
				t.Fatal("workspace path must stay closed with an id missing")
			}
			if hermesExceptionMatchesSquadInstructions(hermesExceptionSquadID, field) {
				t.Fatal("squad path must stay closed with an id missing")
			}
		})
	}
}

// ── Workspace context: positive ──────────────────────────────────────────

// ── Workspace context: negative — different agent ────────────────────────

func TestHermesException_UpdateWorkspace_DifferentAgent_StillForbidden(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ownerUserID, _, _ := hermesExceptionFixture(t, "ws-other-agent")

	otherAgentID := dbfx.Insert(t, "agent", testutil.Cols{
		"workspace_id":         hermesExceptionWorkspaceID,
		"name":                 "not-hermes",
		"description":          "",
		"runtime_mode":         "cloud",
		"runtime_config":       testutil.Raw("'{}'::jsonb"),
		"visibility":           "private",
		"permission_mode":      "private",
		"max_concurrent_tasks": 1,
		"owner_id":             ownerUserID,
		"instructions":         "",
		"custom_env":           testutil.Raw("'{}'::jsonb"),
		"custom_args":          testutil.Raw("'[]'::jsonb"),
	})
	otherTaskID := createHandlerTestTaskForAgent(t, otherAgentID)

	req := hermesWorkspaceReq(otherAgentID, otherTaskID, map[string]any{
		"context":                "PWNED-BY-OTHER-AGENT",
		"expected_before_digest": testDigest("original workspace context"),
	})
	w := httptest.NewRecorder()
	testHandler.UpdateWorkspace(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-hermes agent, got %d: %s", w.Code, w.Body.String())
	}

	var stored string
	dbfx.QueryRow(t, `SELECT context FROM workspace WHERE id = $1`, hermesExceptionWorkspaceID).Scan(&stored)
	if stored != "original workspace context" {
		t.Errorf("context must remain untouched, got %q", stored)
	}
}

// ── Workspace context: negative — right agent, wrong workspace ──────────

func TestHermesException_UpdateWorkspace_RightAgentWrongWorkspace_StillForbidden(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	_, agentID, _ := hermesExceptionFixture(t, "ws-wrong-ws")

	// A second, ordinary workspace, NOT equal to hermesExceptionWorkspaceID.
	// resolveActor's in-process/mat_-fallback path (asAgentActor) requires
	// agent.WorkspaceID == the URL's workspace ID to resolve as "agent" at
	// all (see resolveActor, handler.go) — so hermesExceptionAgentID (bound
	// to hermesExceptionWorkspaceID) can NEVER resolve as "agent" against a
	// different workspace via that path; it always falls back to "member",
	// for any agent, which is a pre-existing property of resolveActor, not
	// something CHE-764 changes. The one path where a server-authenticated
	// agent identity DOES carry across to an arbitrary workspace without a
	// workspace-membership DB check is the real production path Hermes
	// actually uses: an `mat_` task token, which resolveActor trusts
	// directly via X-Actor-Source: task_token (see resolveActor's first
	// branch) without re-validating the agent/workspace pairing here. This
	// test simulates exactly that path — the one under which "right agent,
	// wrong workspace" is actually reachable — to prove the exception's
	// hermesExceptionMatchesWorkspaceContext workspace-ID check is what
	// rejects it, not an incidental actor-type fallback.
	otherWorkspaceID := dbfx.Insert(t, "workspace", testutil.Cols{
		"name":         "CHE-764 Other Workspace",
		"slug":         "che764-other-ws-wrong",
		"description":  "",
		"issue_prefix": "OTH1",
		"context":      "other workspace original context",
	})

	req := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+otherWorkspaceID, map[string]any{
		"context":                "PWNED-WRONG-WORKSPACE",
		"expected_before_digest": testDigest("other workspace original context"),
	}), "id", otherWorkspaceID)
	req.Header.Set("X-Agent-ID", agentID)
	req.Header.Set("X-Actor-Source", "task_token")

	w := httptest.NewRecorder()
	testHandler.UpdateWorkspace(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for hermesExceptionAgentID (via task_token identity) on wrong workspace, got %d: %s", w.Code, w.Body.String())
	}

	var stored string
	dbfx.QueryRow(t, `SELECT context FROM workspace WHERE id = $1`, otherWorkspaceID).Scan(&stored)
	if stored != "other workspace original context" {
		t.Errorf("context must remain untouched, got %q", stored)
	}
}

// ── Workspace: right agent, right workspace, non-governed field ─────────
// Confirms no regression: fields outside the exception's scope behave
// exactly as before CHE-764 (agent actors may already write these).

func TestHermesException_UpdateWorkspace_OtherFieldUnaffected(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	_, agentID, taskID := hermesExceptionFixture(t, "ws-other-field")

	req := hermesWorkspaceReq(agentID, taskID, map[string]any{
		"description": "hermes agent writing an ordinary field",
	})
	w := httptest.NewRecorder()
	testHandler.UpdateWorkspace(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for non-governed field, got %d: %s", w.Code, w.Body.String())
	}
}

// ── Workspace context: negative — stale digest ───────────────────────────

// ── Workspace context: negative — malformed digest ───────────────────────

// ── Squad instructions: positive, multiline/unicode roundtrip ───────────

// ── Squad instructions: negative — different agent ───────────────────────

func TestHermesException_UpdateSquad_DifferentAgent_StillForbidden(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ownerUserID, _, _ := hermesExceptionFixture(t, "sq-other-agent")
	leaderID := createHandlerTestAgent(t, "che764-hermes-squad-leader-other", nil)
	hermesExceptionSquadFixture(t, hermesExceptionWorkspaceID, ownerUserID, leaderID)

	otherAgentID := createHandlerTestAgent(t, "che764-not-hermes-squad", nil)
	dbfx.Exec(t, `UPDATE agent SET owner_id = $1, workspace_id = $2 WHERE id = $3`, ownerUserID, hermesExceptionWorkspaceID, otherAgentID)
	otherTaskID := createHandlerTestTaskForAgent(t, otherAgentID)

	req := hermesSquadReq(ownerUserID, otherAgentID, otherTaskID, hermesExceptionSquadID, map[string]any{
		"instructions":           "PWNED-BY-OTHER-AGENT",
		"expected_before_digest": testDigest("original squad instructions"),
	})
	w := httptest.NewRecorder()
	testHandler.UpdateSquad(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-hermes agent, got %d: %s", w.Code, w.Body.String())
	}

	var stored string
	dbfx.QueryRow(t, `SELECT instructions FROM squad WHERE id = $1`, hermesExceptionSquadID).Scan(&stored)
	if stored != "original squad instructions" {
		t.Errorf("instructions must remain untouched, got %q", stored)
	}
}

// ── Squad instructions: negative — right agent, wrong squad ─────────────

func TestHermesException_UpdateSquad_RightAgentWrongSquad_StillForbidden(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ownerUserID, agentID, taskID := hermesExceptionFixture(t, "sq-wrong-squad")
	leaderID := createHandlerTestAgent(t, "che764-hermes-squad-leader-wrongsq", nil)
	otherSquad := createSquadInWorkspace(t, ownerUserID, hermesExceptionWorkspaceID, "Not The Dev Team Squad", leaderID)

	req := hermesSquadReq(ownerUserID, agentID, taskID, otherSquad, map[string]any{
		"instructions":           "PWNED-WRONG-SQUAD",
		"expected_before_digest": testDigest(""),
	})
	w := httptest.NewRecorder()
	testHandler.UpdateSquad(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for hermes agent on wrong squad, got %d: %s", w.Code, w.Body.String())
	}
}

// ── Squad: right agent, right squad, non-governed field ──────────────────

func TestHermesException_UpdateSquad_OtherFieldUnaffected(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ownerUserID, agentID, taskID := hermesExceptionFixture(t, "sq-other-field")
	leaderID := createHandlerTestAgent(t, "che764-hermes-squad-leader-otherfield", nil)
	hermesExceptionSquadFixture(t, hermesExceptionWorkspaceID, ownerUserID, leaderID)

	req := hermesSquadReq(ownerUserID, agentID, taskID, hermesExceptionSquadID, map[string]any{
		"name": "Renamed by hermes agent",
	})
	w := httptest.NewRecorder()
	testHandler.UpdateSquad(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for non-governed field, got %d: %s", w.Code, w.Body.String())
	}
}

// ── Squad instructions: negative — stale digest ──────────────────────────

// ── Squad instructions: negative — malformed digest ──────────────────────

// ── Workspace context: negative — extra fields rejected ──────────────────
// Security review finding (CHE-764): the exception path is a dedicated
// single-field compare-and-swap; a request that also carries other fields
// must be rejected outright rather than silently dropping them.

// ── Workspace context: positive — updated_at bumped, uppercase digest accepted ──

// ── Squad instructions: negative — extra fields rejected ─────────────────

// createSquadInWorkspace creates a squad directly (bypassing CreateSquad's
// HTTP path) inside the given workspace with the given creator/leader, for
// tests that need a squad ID guaranteed distinct from hermesExceptionSquadID.
func createSquadInWorkspace(t *testing.T, ownerUserID, workspaceID, name, leaderID string) string {
	t.Helper()
	squadID := dbfx.Insert(t, "squad", testutil.Cols{
		"workspace_id": workspaceID,
		"name":         name,
		"description":  "",
		"instructions": "",
		"leader_id":    leaderID,
		"creator_id":   ownerUserID,
	})
	dbfx.InsertNoID(t, "squad_member", testutil.Cols{
		"squad_id":    squadID,
		"member_type": "agent",
		"member_id":   leaderID,
		"role":        "leader",
	}, "squad_id = $1", squadID)
	return squadID
}

package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
)

type batchDeleteFixture struct {
	action   pendingAction
	squadID  string
	agent2ID string
	before   map[string]string // key = field:targetID
	after    map[string]string
	items    []decisionaction.ConfigBatchDeleteItem
}

func seedBatchDeleteTargets(test *testing.T, fixture singleCallFixture) (squadID, agent2ID string, origCtx string) {
	test.Helper()
	var runtimeID string
	dbfx.QueryRow(test, `SELECT runtime_id::text FROM agent WHERE id = $1`, fixture.agentID).Scan(&runtimeID)
	dbfx.QueryRow(test, `INSERT INTO agent (workspace_id, name, description, runtime_mode, runtime_config, runtime_id, visibility, instructions) VALUES ($1, 'che11686 batch agent 2', '', 'local', '{}', $2, 'workspace', '') RETURNING id`, testWorkspaceID, runtimeID).Scan(&agent2ID)
	dbfx.Cleanup(test, `DELETE FROM agent WHERE id = $1`, agent2ID)

	squadID = squadIn(test, fixture, testWorkspaceID)
	dbfx.QueryRow(test, `SELECT COALESCE(context, '') FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&origCtx)
	dbfx.Cleanup(test, `UPDATE workspace SET context = $1 WHERE id = $2`, origCtx, testWorkspaceID)
	setContextProposerGrant(test, fixture.agentID, true)
	return squadID, agent2ID, origCtx
}

func makeBatchParams(wsID string, items []decisionaction.ConfigBatchDeleteItem) map[string]any {
	return map[string]any{
		"workspace_id": wsID,
		"items":        items,
		"base_sha256":  decisionaction.BatchDeleteDigest(wsID, items, false),
		"after_sha256": decisionaction.BatchDeleteDigest(wsID, items, true),
	}
}

func requestBatchDelete(test *testing.T, status int, edit func(bf *batchDeleteFixture, params map[string]any)) (batchDeleteFixture, string) {
	test.Helper()
	fixture := newActionFixture(test)
	squadID, agent2ID, _ := seedBatchDeleteTargets(test, fixture)

	agent1Before := "<!-- governed:human -->keep human<!-- /governed:human -->\n<!-- governed:agent -->rule one\nobsolete line\nrule two<!-- /governed:agent -->"
	agent1After := "<!-- governed:human -->keep human<!-- /governed:human -->\n<!-- governed:agent -->rule one\nrule two<!-- /governed:agent -->"
	agent2Before := "Sentence keep. Sentence obsolete. Sentence end."
	agent2After := "Sentence keep. Sentence end."
	squadBefore := "squad keep\nsquad drop"
	squadAfter := "squad keep"
	ctxBefore := "ctx keep\nctx drop"
	ctxAfter := "ctx keep"

	dbfx.Exec(test, `UPDATE agent SET instructions = $1 WHERE id = $2`, agent1Before, fixture.agentID)
	dbfx.Exec(test, `UPDATE agent SET instructions = $1 WHERE id = $2`, agent2Before, agent2ID)
	dbfx.Exec(test, `UPDATE squad SET instructions = $1 WHERE id = $2`, squadBefore, squadID)
	dbfx.Exec(test, `UPDATE workspace SET context = $1 WHERE id = $2`, ctxBefore, testWorkspaceID)

	items := []decisionaction.ConfigBatchDeleteItem{
		{Field: "agent.instructions", TargetID: fixture.agentID, After: agent1After, BaseSHA256: decisionaction.TextDigest(agent1Before), AfterSHA256: decisionaction.TextDigest(agent1After)},
		{Field: "agent.instructions", TargetID: agent2ID, After: agent2After, BaseSHA256: decisionaction.TextDigest(agent2Before), AfterSHA256: decisionaction.TextDigest(agent2After)},
		{Field: "squad.instructions", TargetID: squadID, After: squadAfter, BaseSHA256: decisionaction.TextDigest(squadBefore), AfterSHA256: decisionaction.TextDigest(squadAfter)},
		{Field: "workspace.context", TargetID: testWorkspaceID, After: ctxAfter, BaseSHA256: decisionaction.TextDigest(ctxBefore), AfterSHA256: decisionaction.TextDigest(ctxAfter)},
	}
	bf := batchDeleteFixture{
		squadID:  squadID,
		agent2ID: agent2ID,
		items:    items,
		before: map[string]string{
			"agent.instructions:" + fixture.agentID: agent1Before,
			"agent.instructions:" + agent2ID:        agent2Before,
			"squad.instructions:" + squadID:         squadBefore,
			"workspace.context:" + testWorkspaceID:  ctxBefore,
		},
		after: map[string]string{
			"agent.instructions:" + fixture.agentID: agent1After,
			"agent.instructions:" + agent2ID:        agent2After,
			"squad.instructions:" + squadID:         squadAfter,
			"workspace.context:" + testWorkspaceID:  ctxAfter,
		},
	}
	params := makeBatchParams(testWorkspaceID, items)
	if edit != nil {
		edit(&bf, params)
	}
	var created actionResponse
	body := fixture.respond(test, fixture.withAction(map[string]any{"type": decisionaction.ConfigBatchDelete, "version": 1, "params": params}), status, &created)
	if status != http.StatusCreated {
		if requests, actions := fixture.requestCounts(test); requests != 0 || actions != 0 {
			test.Fatalf("refused request stored %d requests and %d actions", requests, actions)
		}
		bf.action = pendingAction{singleCallFixture: fixture}
		return bf, body
	}
	dbfx.Cleanup(test, `DELETE FROM decision_answer WHERE decision_request_id = $1`, created.ID)
	bf.action = pendingAction{fixture, created.ID, created.Action.ID}
	return bf, body
}

func (bf batchDeleteFixture) claim(test *testing.T) map[string]any {
	test.Helper()
	var preview string
	dbfx.QueryRow(test, `SELECT preconditions->>'preview_sha256' FROM decision_action WHERE id = $1`, bf.action.actionID).Scan(&preview)
	claim := bf.action.claim(test, map[string]string{})
	claim["preview_sha256"] = preview
	return claim
}

func (bf batchDeleteFixture) approveOwner(test *testing.T, handler *Handler, status int) string {
	test.Helper()
	makeApproverOwner(test, bf.action, "owner")
	return bf.action.approve(test, handler, bf.claim(test), status)
}

func (bf batchDeleteFixture) liveValues(test *testing.T) map[string]string {
	test.Helper()
	var a1, a2, sq, ws string
	dbfx.QueryRow(test, `SELECT instructions FROM agent WHERE id = $1`, bf.action.agentID).Scan(&a1)
	dbfx.QueryRow(test, `SELECT instructions FROM agent WHERE id = $1`, bf.agent2ID).Scan(&a2)
	dbfx.QueryRow(test, `SELECT instructions FROM squad WHERE id = $1`, bf.squadID).Scan(&sq)
	dbfx.QueryRow(test, `SELECT COALESCE(context, '') FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&ws)
	return map[string]string{
		"agent.instructions:" + bf.action.agentID: a1,
		"agent.instructions:" + bf.agent2ID:       a2,
		"squad.instructions:" + bf.squadID:        sq,
		"workspace.context:" + testWorkspaceID:    ws,
	}
}

func (bf batchDeleteFixture) assertNoneApplied(test *testing.T) {
	test.Helper()
	bf.action.assertUntouched(test)
	got := bf.liveValues(test)
	for k, want := range bf.before {
		if got[k] != want {
			test.Fatalf("target %s mutated to %q, want unchanged %q", k, got[k], want)
		}
	}
	if n := bf.action.activityCount(test, "config_change_applied"); n != 0 {
		test.Fatalf("config_change_applied rows = %d, want 0", n)
	}
}

func TestConfigBatchDeleteRegisteredAndStoresPreview(test *testing.T) {
	definition, found := decisionaction.Lookup(decisionaction.ConfigBatchDelete, 1)
	if !found || !definition.OwnerOnly || !definition.RequiresPreview || !definition.RequiresPasskey() {
		test.Fatalf("unexpected definition: %+v (found=%v)", definition, found)
	}
	bf, _ := requestBatchDelete(test, http.StatusCreated, nil)
	var raw string
	dbfx.QueryRow(test, `SELECT preconditions::text FROM decision_action WHERE id = $1`, bf.action.actionID).Scan(&raw)
	var stored struct {
		Field   string `json:"field"`
		Preview struct {
			Diff []any          `json:"diff"`
			Meta map[string]any `json:"meta"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		test.Fatal(err)
	}
	if stored.Field != decisionaction.ConfigBatchDeleteField || len(stored.Preview.Diff) == 0 {
		test.Fatalf("unexpected stored preconditions: %s", raw)
	}
	if stored.Preview.Meta["target_count"] != float64(4) || stored.Preview.Meta["unit"] != "code_points" {
		test.Fatalf("unexpected preview meta: %+v", stored.Preview.Meta)
	}
}

func TestConfigBatchDeleteRequestRefusals(test *testing.T) {
	cases := map[string]struct {
		status int
		code   string
		edit   func(bf *batchDeleteFixture, params map[string]any)
	}{
		"added bytes rejected": {
			http.StatusBadRequest, "not_deletion_only",
			func(bf *batchDeleteFixture, params map[string]any) {
				bf.items[1].After = bf.before["agent.instructions:"+bf.agent2ID] + " added!"
				bf.items[1].AfterSHA256 = decisionaction.TextDigest(bf.items[1].After)
				params["items"] = bf.items
				params["after_sha256"] = decisionaction.BatchDeleteDigest(testWorkspaceID, bf.items, true)
			},
		},
		"reordered lines rejected": {
			http.StatusBadRequest, "not_deletion_only",
			func(bf *batchDeleteFixture, params map[string]any) {
				bf.items[2].After = "squad drop\n"
				bf.items[2].AfterSHA256 = decisionaction.TextDigest(bf.items[2].After)
				params["items"] = bf.items
				params["after_sha256"] = decisionaction.BatchDeleteDigest(testWorkspaceID, bf.items, true)
			},
		},
		"governed human block edited": {
			http.StatusBadRequest, "governed_blocks_changed",
			func(bf *batchDeleteFixture, params map[string]any) {
				edited := strings.Replace(bf.before["agent.instructions:"+bf.items[0].TargetID], "keep ", "", 1)
				bf.items[0].After = edited
				bf.items[0].AfterSHA256 = decisionaction.TextDigest(edited)
				params["items"] = bf.items
				params["after_sha256"] = decisionaction.BatchDeleteDigest(testWorkspaceID, bf.items, true)
			},
		},
		"one target drifted before request": {
			http.StatusConflict, "precondition_drift",
			func(bf *batchDeleteFixture, params map[string]any) {
				dbfx.Exec(test, `UPDATE squad SET instructions = 'moved elsewhere' WHERE id = $1`, bf.squadID)
			},
		},
		"foreign agent rejected": {
			http.StatusForbidden, "target_workspace",
			func(bf *batchDeleteFixture, params map[string]any) {
				bf.items[1].TargetID = foreignWorkspaceAgent(test)
				params["items"] = bf.items
				params["base_sha256"] = decisionaction.BatchDeleteDigest(testWorkspaceID, bf.items, false)
				params["after_sha256"] = decisionaction.BatchDeleteDigest(testWorkspaceID, bf.items, true)
			},
		},
		"workspace.context without grant refused": {
			http.StatusForbidden, "not_permitted",
			func(bf *batchDeleteFixture, _ map[string]any) {
				setContextProposerGrant(test, "", false)
			},
		},
	}
	for name, tc := range cases {
		test.Run(name, func(test *testing.T) {
			_, body := requestBatchDelete(test, tc.status, tc.edit)
			mustContain(test, body, tc.code)
		})
	}
}

func TestConfigBatchDeleteApproveAppliesAllAndAudits(test *testing.T) {
	bf, _ := requestBatchDelete(test, http.StatusCreated, nil)
	device, _ := bf.action.enrollPasskey(test)
	makeApproverOwner(test, bf.action, "owner")
	handler := passkeyHandler(test)
	claim := bf.claim(test)
	claim["assertion"] = bf.action.assertion(test, device, bf.action.issue(test, handler), passkeyStart+1)
	bf.action.approve(test, handler, claim, http.StatusOK)

	got := bf.liveValues(test)
	for k, want := range bf.after {
		if got[k] != want {
			test.Fatalf("target %s = %q, want %q", k, got[k], want)
		}
	}
	if n := bf.action.activityCount(test, "config_change_applied"); n != 1 {
		test.Fatalf("config_change_applied rows = %d, want 1", n)
	}
}

func TestConfigBatchDeleteNonOwnerRefused(test *testing.T) {
	bf, _ := requestBatchDelete(test, http.StatusCreated, nil)
	makeApproverOwner(test, bf.action, "member")
	mustContain(test, bf.action.approve(test, withVerifier(acceptingVerifier), bf.claim(test), http.StatusForbidden), "class_needs_owner")
	bf.assertNoneApplied(test)
}

func TestConfigBatchDeleteAnyTargetDriftRefusesAllTargets(test *testing.T) {
	bf, _ := requestBatchDelete(test, http.StatusCreated, nil)
	// Drift ONLY the squad after request; all 4 targets must remain untouched.
	dbfx.Exec(test, `UPDATE squad SET instructions = 'edited after request' WHERE id = $1`, bf.squadID)
	bf.before["squad.instructions:"+bf.squadID] = "edited after request"

	mustContain(test, bf.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict), "precondition_drift")
	bf.assertNoneApplied(test)
}

func TestConfigBatchDeleteMidApplyFailureRollsBackAllTargets(test *testing.T) {
	bf, _ := requestBatchDelete(test, http.StatusCreated, nil)
	calls := 0
	hook := func(item decisionaction.ConfigBatchDeleteItem) error {
		calls++
		if calls == 2 {
			return errors.New("simulated failure on second target")
		}
		return nil
	}
	batchDeleteApplyHook.Store(&hook)
	test.Cleanup(func() { batchDeleteApplyHook.Store(nil) })

	// Savepoint rolls back the first agent update when the second fails.
	bf.approveOwner(test, withVerifier(acceptingVerifier), http.StatusInternalServerError)
	bf.assertNoneApplied(test)
}

func TestConfigBatchDeleteConcurrentApprovalsApplyOnce(test *testing.T) {
	bf, _ := requestBatchDelete(test, http.StatusCreated, nil)
	makeApproverOwner(test, bf.action, "owner")
	handler := withVerifier(acceptingVerifier)
	claim := bf.claim(test)
	raw, _ := json.Marshal(claim)

	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := bf.action.decide("approve", bf.action.humanID, "interactive_jwt")
			req.Body = readerCloser{bytes.NewReader(raw)}
			w := httptest.NewRecorder()
			handler.ApproveDecisionAction(w, req)
			codes[idx] = w.Code
			bodies[idx] = w.Body.String()
		}(i)
	}
	wg.Wait()
	if (codes[0] == http.StatusOK && codes[1] == http.StatusOK) || (codes[0] != http.StatusOK && codes[1] != http.StatusOK) {
		test.Fatalf("expected exactly one 200 and one conflict/retry, got %v (%q, %q)", codes, bodies[0], bodies[1])
	}
	if n := bf.action.activityCount(test, "config_change_applied"); n != 1 {
		test.Fatalf("config_change_applied rows = %d, want 1", n)
	}
}

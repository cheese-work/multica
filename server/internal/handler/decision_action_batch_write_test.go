package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
)

// These tests drive config.batch_write through request and approval: one card,
// one approval, six governed writes (two agents, a squad, the workspace context,
// a workflow step and a workspace setting). The single-write rules each item
// reuses are proven in the tests of those actions; here only what the batch adds.

type batchWriteFixture struct {
	action     pendingAction
	agent2ID   string
	squadID    string
	workflowID string
	items      []map[string]any
	before     map[string]string
	after      map[string]string
}

func batchWriteItem(itemType string, params map[string]any) map[string]any {
	return map[string]any{"type": itemType, "params": params}
}

// grantBatchWriteProposer lets agentID propose the two delegated fields a batch
// holds: the workspace context and a workflow's instructions.
func grantBatchWriteProposer(test *testing.T, agentID string) {
	test.Helper()
	var previous string
	dbfx.QueryRow(test, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previous)
	dbfx.Cleanup(test, `UPDATE workspace SET settings = $2::jsonb WHERE id = $1`, testWorkspaceID, previous)
	setting, err := json.Marshal(map[string]any{delegatedWritesKey: DelegatedWritesConfig{
		AllowedAgents: []string{agentID}, AllowedFields: []string{"workspace.context", "workflow.instructions"}, RequiresHumanDecision: true,
	}})
	if err != nil {
		test.Fatal(err)
	}
	dbfx.Exec(test, `UPDATE workspace SET settings = COALESCE(settings, '{}'::jsonb) || $2::jsonb WHERE id = $1`, testWorkspaceID, string(setting))
}

func batchWriteParams(items []map[string]any, base string) map[string]any {
	return map[string]any{"workspace_id": testWorkspaceID, "items": items, "base_sha256": base}
}

// batchWriteBase is the aggregate base digest of the stored state of items.
func batchWriteBase(test *testing.T, bf batchWriteFixture) string {
	test.Helper()
	entries := make([]decisionaction.BatchWriteDigestEntry, len(bf.items))
	for i, item := range bf.items {
		itemType, _ := item["type"].(string)
		params, _ := item["params"].(map[string]any)
		base, _ := params["base_sha256"].(string)
		target, err := decisionaction.BatchWriteTarget(itemType, batchWriteJSON(test, params))
		if err != nil {
			test.Fatal(err)
		}
		entries[i] = decisionaction.BatchWriteDigestEntry{Type: itemType, TargetID: target, SHA256: base}
	}
	return decisionaction.BatchWriteDigest(testWorkspaceID, entries)
}

func batchWriteJSON(test *testing.T, value any) json.RawMessage {
	test.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		test.Fatal(err)
	}
	return raw
}

func requestBatchWrite(test *testing.T, status int, edit func(bf *batchWriteFixture, params map[string]any)) (batchWriteFixture, string) {
	test.Helper()
	fixture := newActionFixture(test)
	squadID, agent2ID, _ := seedBatchDeleteTargets(test, fixture)
	grantBatchWriteProposer(test, fixture.agentID)
	workflowID, _ := stepsWorkflow(test)

	var previousSettings string
	dbfx.QueryRow(test, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&previousSettings)
	dbfx.Cleanup(test, `UPDATE workspace SET settings = $2::jsonb WHERE id = $1`, testWorkspaceID, previousSettings)

	agent1Before, agent1After := "agent one old\nkeep", "agent one new\nkeep\nextra rule"
	agent2Before, agent2After := "agent two old", "agent two new"
	squadBefore, squadAfter := "squad old", "squad new\nwith more"
	ctxBefore, ctxAfter := "ctx old", "ctx new"
	dbfx.Exec(test, `UPDATE agent SET instructions = $1 WHERE id = $2`, agent1Before, fixture.agentID)
	dbfx.Exec(test, `UPDATE agent SET instructions = $1 WHERE id = $2`, agent2Before, agent2ID)
	dbfx.Exec(test, `UPDATE squad SET instructions = $1 WHERE id = $2`, squadBefore, squadID)
	dbfx.Exec(test, `UPDATE workspace SET context = $1 WHERE id = $2`, ctxBefore, testWorkspaceID)
	stepBefore := storedSteps(test, workflowID)[0].Instructions
	stepParams := stepInstructionsParams(test, workflowID, "todo", "do A much better")
	patch := map[string]any{"mermaid_orientation": "author"}

	items := []map[string]any{
		batchWriteItem("agent.instructions.set", map[string]any{"agent_id": fixture.agentID, "instructions": agent1After, "base_sha256": decisionaction.TextDigest(agent1Before), "after_sha256": decisionaction.TextDigest(agent1After)}),
		batchWriteItem("agent.instructions.set", map[string]any{"agent_id": agent2ID, "instructions": agent2After, "base_sha256": decisionaction.TextDigest(agent2Before), "after_sha256": decisionaction.TextDigest(agent2After)}),
		batchWriteItem("squad.instructions.set", map[string]any{"squad_id": squadID, "instructions": squadAfter, "base_sha256": decisionaction.TextDigest(squadBefore), "after_sha256": decisionaction.TextDigest(squadAfter)}),
		batchWriteItem("workspace.context.set", map[string]any{"workspace_id": testWorkspaceID, "context": ctxAfter, "base_sha256": decisionaction.TextDigest(ctxBefore), "after_sha256": decisionaction.TextDigest(ctxAfter)}),
		batchWriteItem(stepInstructionsAction, stepParams),
		batchWriteItem("workspace.settings.patch", map[string]any{"workspace_id": testWorkspaceID, "settings": patch, "base_sha256": liveSettingsDigest(test, "mermaid_orientation"), "after_sha256": patchDigest(test, patch)}),
	}
	bf := batchWriteFixture{
		agent2ID: agent2ID, squadID: squadID, workflowID: workflowID, items: items,
		before: map[string]string{"agent1": agent1Before, "agent2": agent2Before, "squad": squadBefore, "context": ctxBefore, "step": stepBefore, "setting": ""},
		after:  map[string]string{"agent1": agent1After, "agent2": agent2After, "squad": squadAfter, "context": ctxAfter, "step": "do A much better", "setting": "author"},
	}
	params := batchWriteParams(items, batchWriteBase(test, bf))
	if edit != nil {
		edit(&bf, params)
	}
	var created actionResponse
	body := fixture.respond(test, fixture.withAction(map[string]any{"type": decisionaction.ConfigBatchWrite, "version": 1, "params": params}), status, &created)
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

func (bf batchWriteFixture) claim(test *testing.T) map[string]any {
	test.Helper()
	return bf.action.claim(test, map[string]string{})
}

func (bf batchWriteFixture) approveOwner(test *testing.T, handler *Handler, status int) string {
	test.Helper()
	makeApproverOwner(test, bf.action, "owner")
	return bf.action.approve(test, handler, bf.claim(test), status)
}

func (bf batchWriteFixture) live(test *testing.T) map[string]string {
	test.Helper()
	var a1, a2, sq, ctx, setting string
	dbfx.QueryRow(test, `SELECT instructions FROM agent WHERE id = $1`, bf.action.agentID).Scan(&a1)
	dbfx.QueryRow(test, `SELECT instructions FROM agent WHERE id = $1`, bf.agent2ID).Scan(&a2)
	dbfx.QueryRow(test, `SELECT instructions FROM squad WHERE id = $1`, bf.squadID).Scan(&sq)
	dbfx.QueryRow(test, `SELECT COALESCE(context, '') FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&ctx)
	dbfx.QueryRow(test, `SELECT COALESCE(settings->>'mermaid_orientation', '') FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&setting)
	return map[string]string{"agent1": a1, "agent2": a2, "squad": sq, "context": ctx, "step": storedSteps(test, bf.workflowID)[0].Instructions, "setting": setting}
}

func (bf batchWriteFixture) assertState(test *testing.T, want map[string]string) {
	test.Helper()
	for key, value := range bf.live(test) {
		if value != want[key] {
			test.Fatalf("target %s = %q, want %q", key, value, want[key])
		}
	}
}

func (bf batchWriteFixture) assertNoneApplied(test *testing.T) {
	test.Helper()
	bf.action.assertUntouched(test)
	bf.assertState(test, bf.before)
	if n := bf.action.activityCount(test, "config_change_applied"); n != 0 {
		test.Fatalf("config_change_applied rows = %d, want 0", n)
	}
}

func TestConfigBatchWriteRegisteredAndStoresPerItemPreview(test *testing.T) {
	definition, found := decisionaction.Lookup(decisionaction.ConfigBatchWrite, 1)
	if !found || !definition.OwnerOnly || !definition.RequiresPreview || !definition.RequiresPasskey() {
		test.Fatalf("unexpected definition: %+v (found=%v)", definition, found)
	}
	bf, _ := requestBatchWrite(test, http.StatusCreated, nil)
	var raw string
	dbfx.QueryRow(test, `SELECT preconditions::text FROM decision_action WHERE id = $1`, bf.action.actionID).Scan(&raw)
	var stored struct {
		Field   string `json:"field"`
		Preview struct {
			Meta struct {
				TargetCount int `json:"target_count"`
				Items       []struct {
					Index      int              `json:"index"`
					Type       string           `json:"type"`
					Field      string           `json:"field"`
					TargetName string           `json:"target_name"`
					Before     string           `json:"before_sha256"`
					After      string           `json:"after_sha256"`
					DiffKind   string           `json:"diff_kind"`
					Diff       []map[string]any `json:"diff"`
				} `json:"items"`
			} `json:"meta"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		test.Fatal(err)
	}
	if stored.Field != decisionaction.ConfigBatchWriteField || stored.Preview.Meta.TargetCount != 6 || len(stored.Preview.Meta.Items) != 6 {
		test.Fatalf("unexpected stored preconditions: %s", raw)
	}
	wantFields := []string{"agent.instructions", "agent.instructions", "squad.instructions", "workspace.context", "workflow.instructions", "workspace.settings"}
	for i, item := range stored.Preview.Meta.Items {
		if item.Field != wantFields[i] || item.TargetName == "" || item.Before == item.After || len(item.Diff) == 0 || item.DiffKind == "" {
			test.Fatalf("item %d lacks its field, resolved name, digests or diff: %+v", i, item)
		}
	}
}

func TestConfigBatchWriteRequestRefusals(test *testing.T) {
	cases := map[string]struct {
		status int
		code   string
		edit   func(bf *batchWriteFixture, params map[string]any)
	}{
		"item type outside the allow table": {
			http.StatusBadRequest, "denylisted",
			func(bf *batchWriteFixture, params map[string]any) {
				params["items"] = append(bf.items[:1:1], batchWriteItem("agent.skills.set", map[string]any{}))
			},
		},
		"nested batch refused": {
			http.StatusBadRequest, "denylisted",
			func(bf *batchWriteFixture, params map[string]any) {
				params["items"] = []map[string]any{batchWriteItem(decisionaction.ConfigBatchWrite, map[string]any{})}
			},
		},
		"same target twice": {
			http.StatusBadRequest, "repeats a target",
			func(bf *batchWriteFixture, params map[string]any) {
				params["items"] = []map[string]any{bf.items[0], bf.items[0]}
			},
		},
		"workflow rewrite and step edit of one workflow": {
			http.StatusBadRequest, "repeats a target",
			func(bf *batchWriteFixture, params map[string]any) {
				steps := batchWriteJSON(test, []map[string]any{{"status_key": "todo", "instructions": "x"}})
				params["items"] = []map[string]any{bf.items[4], batchWriteItem(decisionaction.WorkflowStepsSet, map[string]any{"workflow_id": bf.workflowID, "steps": steps, "base_sha256": liveStepsDigest(test, bf.workflowID), "after_sha256": liveStepsDigest(test, bf.workflowID)})}
			},
		},
		"empty batch": {
			http.StatusBadRequest, "invalid_params",
			func(bf *batchWriteFixture, params map[string]any) { params["items"] = []map[string]any{} },
		},
		"batch base digest wrong": {
			http.StatusConflict, "precondition_drift",
			func(bf *batchWriteFixture, params map[string]any) {
				params["base_sha256"] = decisionaction.TextDigest("other")
			},
		},
		"one item drifted before the request": {
			http.StatusConflict, "[item 2 squad.instructions.set]",
			func(bf *batchWriteFixture, params map[string]any) {
				dbfx.Exec(test, `UPDATE squad SET instructions = 'moved elsewhere' WHERE id = $1`, bf.squadID)
			},
		},
		"wrong item after digest": {
			http.StatusBadRequest, "after_digest_mismatch",
			func(bf *batchWriteFixture, params map[string]any) {
				bf.items[1]["params"].(map[string]any)["after_sha256"] = decisionaction.TextDigest("not it")
			},
		},
		"foreign agent refused": {
			http.StatusForbidden, "target_workspace",
			func(bf *batchWriteFixture, params map[string]any) {
				bf.items[1]["params"].(map[string]any)["agent_id"] = foreignWorkspaceAgent(test)
				params["base_sha256"] = batchWriteBase(test, *bf)
			},
		},
		"workspace context without grant refused": {
			http.StatusForbidden, "not_permitted",
			func(bf *batchWriteFixture, _ map[string]any) { setContextProposerGrant(test, "", false) },
		},
		"workflow step without delegation refused": {
			http.StatusForbidden, "not_permitted",
			func(bf *batchWriteFixture, _ map[string]any) {
				setting := batchWriteJSON(test, map[string]any{delegatedWritesKey: DelegatedWritesConfig{AllowedAgents: []string{bf.action.agentID}, AllowedFields: []string{"workspace.context"}, RequiresHumanDecision: true}})
				dbfx.Exec(test, `UPDATE workspace SET settings = settings || $2::jsonb WHERE id = $1`, testWorkspaceID, string(setting))
			},
		},
		"settings key off the allow table refused": {
			http.StatusForbidden, "denylisted",
			func(bf *batchWriteFixture, params map[string]any) {
				bf.items[5]["params"].(map[string]any)["settings"] = map[string]any{"members": "x"}
			},
		},
	}
	for name, tc := range cases {
		test.Run(name, func(test *testing.T) {
			_, body := requestBatchWrite(test, tc.status, tc.edit)
			mustContain(test, body, tc.code)
		})
	}
}

func TestConfigBatchWriteApprovesAllItemsWithOnePasskey(test *testing.T) {
	bf, _ := requestBatchWrite(test, http.StatusCreated, nil)
	device, _ := bf.action.enrollPasskey(test)
	makeApproverOwner(test, bf.action, "owner")
	handler := passkeyHandler(test)
	claim := bf.claim(test)
	claim["assertion"] = bf.action.assertion(test, device, bf.action.issue(test, handler), passkeyStart+1)
	bf.action.approve(test, handler, claim, http.StatusOK)

	bf.assertState(test, bf.after)
	if n := bf.action.activityCount(test, "config_change_applied"); n != 1 {
		test.Fatalf("config_change_applied rows = %d, want one receipt for the whole batch", n)
	}
	var receipt struct {
		Items []struct {
			Type   string `json:"type"`
			Before string `json:"before_sha256"`
			After  string `json:"after_sha256"`
		} `json:"items"`
	}
	var details string
	dbfx.QueryRow(test, `SELECT details::text FROM activity_log WHERE issue_id = $1 AND action = 'config_change_applied' AND details->>'decision_action_id' = $2`, bf.action.issueID, bf.action.actionID).Scan(&details)
	if err := json.Unmarshal([]byte(details), &receipt); err != nil || len(receipt.Items) != 6 {
		test.Fatalf("receipt %s lacks the six item digests (%v)", details, err)
	}
	for i, item := range receipt.Items {
		if item.Before == "" || item.After == "" || item.Before == item.After || item.Type == "" {
			test.Fatalf("receipt item %d = %+v; want type and distinct before/after digests", i, item)
		}
	}
	// Each approval is one card: only the batch's own request exists.
	if requests := dbfx.Count(test, `SELECT count(*) FROM decision_request WHERE issue_id = $1`, bf.action.issueID); requests != 1 {
		test.Fatalf("decision requests = %d, want 1", requests)
	}
}

func TestConfigBatchWriteNonOwnerRefused(test *testing.T) {
	bf, _ := requestBatchWrite(test, http.StatusCreated, nil)
	makeApproverOwner(test, bf.action, "member")
	mustContain(test, bf.action.approve(test, withVerifier(acceptingVerifier), bf.claim(test), http.StatusForbidden), "class_needs_owner")
	bf.assertNoneApplied(test)
}

func TestConfigBatchWriteAnyItemDriftAppliesNothingAndNamesTheItem(test *testing.T) {
	cases := map[string]struct {
		index  string
		mutate func(bf *batchWriteFixture)
	}{
		"first agent": {"0", func(bf *batchWriteFixture) {
			dbfx.Exec(test, `UPDATE agent SET instructions = 'edited after request' WHERE id = $1`, bf.action.agentID)
			bf.before["agent1"] = "edited after request"
		}},
		"squad": {"2", func(bf *batchWriteFixture) {
			dbfx.Exec(test, `UPDATE squad SET instructions = 'edited after request' WHERE id = $1`, bf.squadID)
			bf.before["squad"] = "edited after request"
		}},
		"workflow step": {"4", func(bf *batchWriteFixture) {
			dbfx.Exec(test, `UPDATE issue_workflow SET steps = jsonb_set(steps, '{0,instructions}', '"edited after request"') WHERE id = $1`, bf.workflowID)
			bf.before["step"] = "edited after request"
		}},
		"workspace setting": {"5", func(bf *batchWriteFixture) {
			dbfx.Exec(test, `UPDATE workspace SET settings = settings || '{"mermaid_orientation":"auto"}'::jsonb WHERE id = $1`, testWorkspaceID)
			bf.before["setting"] = "auto"
		}},
	}
	for name, tc := range cases {
		test.Run(name, func(test *testing.T) {
			bf, _ := requestBatchWrite(test, http.StatusCreated, nil)
			tc.mutate(&bf)
			body := bf.approveOwner(test, withVerifier(acceptingVerifier), http.StatusConflict)
			mustContain(test, body, "precondition_drift")
			mustContain(test, body, "[item "+tc.index+" ")
			bf.assertNoneApplied(test)
		})
	}
}

func TestConfigBatchWriteMidApplyFailureRollsBackEveryItem(test *testing.T) {
	bf, _ := requestBatchWrite(test, http.StatusCreated, nil)
	calls := 0
	hook := func(decisionaction.ConfigBatchWriteItem) error {
		calls++
		if calls == 5 {
			return errors.New("simulated failure on the fifth item")
		}
		return nil
	}
	batchWriteApplyHook.Store(&hook)
	test.Cleanup(func() { batchWriteApplyHook.Store(nil) })

	bf.approveOwner(test, withVerifier(acceptingVerifier), http.StatusInternalServerError)
	if calls < 5 {
		test.Fatalf("hook ran %d times; want the failure after four items were written", calls)
	}
	bf.assertNoneApplied(test)
}

func TestConfigBatchWriteConcurrentApprovalsApplyOnce(test *testing.T) {
	bf, _ := requestBatchWrite(test, http.StatusCreated, nil)
	makeApproverOwner(test, bf.action, "owner")
	handler := withVerifier(acceptingVerifier)
	raw, _ := json.Marshal(bf.claim(test))

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := bf.action.decide("approve", bf.action.humanID, "interactive_jwt")
			req.Body = readerCloser{bytes.NewReader(raw)}
			w := httptest.NewRecorder()
			handler.ApproveDecisionAction(w, req)
			codes[idx] = w.Code
		}(i)
	}
	wg.Wait()
	if (codes[0] == http.StatusOK) == (codes[1] == http.StatusOK) {
		test.Fatalf("expected exactly one 200 and one refusal, got %v", codes)
	}
	if n := bf.action.activityCount(test, "config_change_applied"); n != 1 {
		test.Fatalf("config_change_applied rows = %d, want 1", n)
	}
}

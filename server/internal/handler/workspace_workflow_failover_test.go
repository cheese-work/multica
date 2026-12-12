package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/workflowfailover"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// workflow_failover is governed like capability_routing: it changes only
// through the workspace.settings.patch card; a generic save keeps the stored
// value; request time and approval time both check the agent and runtime pins.

func failoverTable(enabled bool, primary string, alternatives ...[2]string) map[string]any {
	list := make([]any, 0, len(alternatives))
	for _, alternative := range alternatives {
		list = append(list, map[string]any{"agent_id": alternative[0], "runtime_id": alternative[1]})
	}
	return map[string]any{"enabled": enabled, "routes": map[string]any{primary: list}}
}

func TestWorkflowFailoverIsOnTheSettingsAllowTable(t *testing.T) {
	if err := decisionaction.CheckConfigChange("workspace.settings", []string{workflowfailover.SettingsKey}); err != nil {
		t.Fatalf("%s is not on the workspace.settings allow table: %v", workflowfailover.SettingsKey, err)
	}
}

func TestWorkflowFailoverSettingValidation(t *testing.T) {
	a, b, rt := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	good, _ := json.Marshal(failoverTable(true, a, [2]string{b, rt}))
	if err := validateSettingsPatchValue(workflowfailover.SettingsKey, good); err != nil {
		t.Fatalf("valid table refused: %v", err)
	}
	for name, raw := range map[string]string{
		"unknown key":   `{"enabled":true,"routes":{},"extra":1}`,
		"no runtime":    `{"enabled":true,"routes":{"` + a + `":[{"agent_id":"` + b + `"}]}}`,
		"self route":    `{"enabled":true,"routes":{"` + a + `":[{"agent_id":"` + a + `","runtime_id":"` + rt + `"}]}}`,
		"empty route":   `{"enabled":true,"routes":{"` + a + `":[]}}`,
		"not an object": `"on"`,
	} {
		if err := validateSettingsPatchValue(workflowfailover.SettingsKey, []byte(raw)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestSettingsPatchWorkflowFailoverNeedsWorkspaceAgentsAndRuntimePins(t *testing.T) {
	primary := createHandlerTestAgent(t, "wf primary", []byte("[]"))
	alternate := createHandlerTestAgent(t, "wf alternate", []byte("[]"))
	runtime := handlerTestRuntimeID(t)
	otherRuntime := dbfx.Runtime(t, "wf other runtime")
	ghost := "00000000-0000-4000-8000-000000000009"

	foreign := foreignWorkspaceID(t)
	foreignRuntime := dbfx.Insert(t, "agent_runtime", testutil.Cols{"workspace_id": foreign, "daemon_id": nil, "name": "foreign", "runtime_mode": "cloud", "provider": "handler_test_runtime", "status": "online", "device_info": "", "metadata": testutil.Raw("'{}'::jsonb"), "visibility": "private", "owner_id": testUserID})
	foreignAgent := dbfx.Agent(t, "wf foreign", foreignRuntime, testutil.Cols{"workspace_id": foreign})

	for name, tc := range map[string]struct {
		patch map[string]any
		want  string
	}{
		"unknown primary":          {failoverTable(true, ghost, [2]string{alternate, runtime}), ghost},
		"unknown alternate":        {failoverTable(true, primary, [2]string{ghost, runtime}), ghost},
		"alternate of a workspace": {failoverTable(true, primary, [2]string{foreignAgent, foreignRuntime}), foreignAgent},
		"unknown runtime pin":      {failoverTable(true, primary, [2]string{alternate, ghost}), "runtime"},
		"mismatched runtime pin":   {failoverTable(true, primary, [2]string{alternate, otherRuntime}), "runtime"},
		"foreign runtime pin":      {failoverTable(true, primary, [2]string{alternate, foreignRuntime}), "runtime"},
	} {
		t.Run(name, func(t *testing.T) {
			_, body := requestSettings(t, http.StatusBadRequest, map[string]any{workflowfailover.SettingsKey: tc.patch}, nil)
			mustContain(t, body, "invalid_params")
			mustContain(t, body, tc.want)
		})
	}
	// A matching table is accepted at request time, enabled or not.
	requestSettings(t, http.StatusCreated, map[string]any{workflowfailover.SettingsKey: failoverTable(true, primary, [2]string{alternate, runtime})}, nil)
	requestSettings(t, http.StatusCreated, map[string]any{workflowfailover.SettingsKey: failoverTable(false, primary, [2]string{alternate, runtime})}, nil)
}

func TestSettingsPatchWorkflowFailoverAppliesThroughTheCardAndPreservesOtherKeys(t *testing.T) {
	primary := createHandlerTestAgent(t, "wf apply primary", []byte("[]"))
	alternate := createHandlerTestAgent(t, "wf apply alternate", []byte("[]"))
	table := failoverTable(true, primary, [2]string{alternate, handlerTestRuntimeID(t)})
	patch := map[string]any{workflowfailover.SettingsKey: table}

	request, _ := requestSettings(t, http.StatusCreated, patch, nil)
	_, keyID := request.action.enrollPasskey(t)
	verify := func(context.Context, *db.Queries, ApprovalClaim) (pgtype.UUID, error) { return parseUUID(keyID), nil }
	request.approveOwner(t, withVerifier(verify), http.StatusOK)

	got := storedSettings(t)
	want, _ := json.Marshal(table)
	if !sameJSON(t, got[workflowfailover.SettingsKey], want) {
		t.Fatalf("stored %s, want %s", got[workflowfailover.SettingsKey], want)
	}
	if string(got["compact_prompt"]) != `"old"` || string(got["unlisted"]) != `"keep"` {
		t.Fatalf("unnamed keys changed: %v", got)
	}
	if live, after := liveSettingsDigest(t, workflowfailover.SettingsKey), patchDigest(t, patch); live != after {
		t.Fatalf("stored digest %s, want the agent's after_sha256 %s", live, after)
	}
}

func TestSettingsPatchWorkflowFailoverRefusesAtApprovalWhenAPinDrifted(t *testing.T) {
	primary := createHandlerTestAgent(t, "wf drift primary", []byte("[]"))
	alternate := createHandlerTestAgent(t, "wf drift alternate", []byte("[]"))
	patch := map[string]any{workflowfailover.SettingsKey: failoverTable(true, primary, [2]string{alternate, handlerTestRuntimeID(t)})}

	request, _ := requestSettings(t, http.StatusCreated, patch, nil)
	// The alternate moves to another runtime between the request and the approval.
	moved := dbfx.Runtime(t, "wf moved runtime")
	dbfx.Exec(t, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, alternate, moved)
	body := request.approveOwner(t, withVerifier(acceptingVerifier), http.StatusBadRequest)
	mustContain(t, body, "invalid_params")
	request.assertNotApplied(t)
	if got := storedSettings(t); got[workflowfailover.SettingsKey] != nil {
		t.Fatalf("a refused approval stored %s", got[workflowfailover.SettingsKey])
	}
}

func TestWorkflowFailoverGenericSettingsSaveKeepsIt(t *testing.T) {
	wsID := pauseWorkspaceFixture(t, "wf-generic")
	a, b, rt := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	table := failoverTable(false, a, [2]string{b, rt})
	stored, _ := json.Marshal(map[string]any{workflowfailover.SettingsKey: table})
	dbfx.Exec(t, `UPDATE workspace SET settings = $2::jsonb WHERE id = $1`, wsID, string(stored))

	for name, settings := range map[string]map[string]any{
		"enable":  {workflowfailover.SettingsKey: failoverTable(true, a, [2]string{b, rt})},
		"replace": {workflowfailover.SettingsKey: failoverTable(false, b, [2]string{a, rt})},
		"null":    {workflowfailover.SettingsKey: nil},
		"omit":    {"github_pr_sidebar_enabled": false},
	} {
		got := saveWorkspaceSettings(t, wsID, settings)
		have, _ := json.Marshal(got[workflowfailover.SettingsKey])
		want, _ := json.Marshal(table)
		if string(have) != string(want) {
			t.Fatalf("%s: generic save left %s, want %s", name, have, want)
		}
	}
	// A machine cannot turn it on in a workspace that has none.
	other := pauseWorkspaceFixture(t, "wf-generic-unset")
	if got := saveWorkspaceSettings(t, other, map[string]any{workflowfailover.SettingsKey: failoverTable(true, a, [2]string{b, rt})}); got[workflowfailover.SettingsKey] != nil {
		t.Fatalf("generic save set the table: %v", got)
	}
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return string(xa) == string(yb)
}

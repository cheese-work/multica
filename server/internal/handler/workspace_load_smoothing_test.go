package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestWorkspaceLoadSmoothingCeilingEnabledOwnerAdminAndDefaults(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setWorkspaceSettings(t, `{"compact_prompt":"Keep SHAs."}`)
	t.Cleanup(func() { setRuntimeTestMemberRole(t, testUserID, "owner") })

	stored, err := testHandler.Queries.GetWorkspace(context.Background(), parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	var initial map[string]any
	if err := json.Unmarshal(stored.Settings, &initial); err != nil {
		t.Fatal(err)
	}
	if _, present := initial["load_smoothing_ceiling_enabled"]; present {
		t.Fatalf("load_smoothing_ceiling_enabled should be absent by default, got %v", initial["load_smoothing_ceiling_enabled"])
	}

	// Owner can toggle false and true via top-level field without clobbering other settings.
	for _, want := range []bool{false, true} {
		mqUpdate(t, map[string]any{"load_smoothing_ceiling_enabled": want}).Want(http.StatusOK)
		s := mqSettings(t)
		if got, ok := s["load_smoothing_ceiling_enabled"].(bool); !ok || got != want {
			t.Fatalf("load_smoothing_ceiling_enabled = %v, want %t", s["load_smoothing_ceiling_enabled"], want)
		}
		if s["compact_prompt"] != "Keep SHAs." {
			t.Fatalf("unrelated settings changed: %v", s)
		}
	}

	// Invalid non-boolean values are refused on both top-level and generic settings paths.
	for _, invalid := range []any{"true", "false", 1, nil, map[string]any{"enabled": false}} {
		for _, body := range []map[string]any{
			{"load_smoothing_ceiling_enabled": invalid},
			{"settings": map[string]any{"load_smoothing_ceiling_enabled": invalid}},
		} {
			respBody := mqUpdate(t, body).Want(http.StatusBadRequest).Body.String()
			if !strings.Contains(respBody, "load_smoothing_ceiling_enabled") {
				t.Errorf("value %v: body %q does not name load_smoothing_ceiling_enabled", invalid, respBody)
			}
		}
	}

	// Member cannot write load_smoothing_ceiling_enabled; admin can.
	setRuntimeTestMemberRole(t, testUserID, "member")
	mqUpdate(t, map[string]any{"load_smoothing_ceiling_enabled": false}).Want(http.StatusForbidden)

	setRuntimeTestMemberRole(t, testUserID, "admin")
	mqUpdate(t, map[string]any{"load_smoothing_ceiling_enabled": false}).Want(http.StatusOK)
	if got := mqSettings(t)["load_smoothing_ceiling_enabled"]; got != false {
		t.Fatalf("admin write did not persist: %v", got)
	}

	// Generic settings save validates and persists booleans too.
	mqUpdate(t, map[string]any{"settings": map[string]any{"compact_prompt": "Keep SHAs.", "load_smoothing_ceiling_enabled": true}}).Want(http.StatusOK)
	if got := mqSettings(t)["load_smoothing_ceiling_enabled"]; got != true {
		t.Fatalf("generic settings save did not persist: %v", got)
	}
}

func TestWorkspaceLoadSmoothingCeilingEnabledBlocksDirectAgentActorAndAllowsAllowTable(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setWorkspaceSettings(t, `{"load_smoothing_ceiling_enabled":true}`)
	hostTaskID := createHandlerTestTaskForAgent(t, testSeededAgentID)
	req := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, map[string]any{"load_smoothing_ceiling_enabled": false}), "id", testWorkspaceID)
	req = asAgentActor(req, testSeededAgentID, hostTaskID)
	body := testutil.Call(t, testHandler.UpdateWorkspace, req).Want(http.StatusForbidden).Body.String()
	if !strings.Contains(body, "passkey_action_required") {
		t.Fatalf("agent actor error = %q, want passkey_action_required", body)
	}
	if err := decisionaction.CheckConfigChange(decisionaction.SettingsField, []string{"load_smoothing_ceiling_enabled"}); err != nil {
		t.Fatalf("CheckConfigChange(load_smoothing_ceiling_enabled) = %v, want allowed", err)
	}
	if err := validateSettingsPatchValue("load_smoothing_ceiling_enabled", json.RawMessage("false")); err != nil {
		t.Fatalf("validateSettingsPatchValue(false) = %v", err)
	}
	if err := validateSettingsPatchValue("load_smoothing_ceiling_enabled", json.RawMessage(`"no"`)); err == nil {
		t.Fatal("validateSettingsPatchValue(\"no\") succeeded, want error")
	}
}

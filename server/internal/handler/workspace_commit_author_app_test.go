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

func TestWorkspaceCommitAuthorAppOwnerAdminAndDefaults(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setWorkspaceSettings(t, `{"compact_prompt":"Keep SHAs.","co_authored_by_enabled":false}`)
	t.Cleanup(func() { setRuntimeTestMemberRole(t, testUserID, "owner") })

	// Default off when absent.
	stored, err := testHandler.Queries.GetWorkspace(context.Background(), parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	var initial map[string]any
	if err := json.Unmarshal(stored.Settings, &initial); err != nil {
		t.Fatal(err)
	}
	if _, present := initial["commit_author_app"]; present {
		t.Fatalf("commit_author_app should default to absent/off, got %v", initial["commit_author_app"])
	}

	// Owner can toggle on and off via top-level field without clobbering other settings.
	for _, want := range []bool{true, false} {
		mqUpdate(t, map[string]any{"commit_author_app": want}).Want(http.StatusOK)
		s := mqSettings(t)
		if got, ok := s["commit_author_app"].(bool); !ok || got != want {
			t.Fatalf("commit_author_app = %v, want %t", s["commit_author_app"], want)
		}
		if s["compact_prompt"] != "Keep SHAs." || s["co_authored_by_enabled"] != false {
			t.Fatalf("unrelated settings changed: %v", s)
		}
	}

	// Invalid non-boolean values are refused on both top-level and generic settings paths.
	for _, invalid := range []any{"true", "false", 1, nil, map[string]any{"enabled": true}} {
		for _, body := range []map[string]any{
			{"commit_author_app": invalid},
			{"settings": map[string]any{"commit_author_app": invalid}},
		} {
			respBody := mqUpdate(t, body).Want(http.StatusBadRequest).Body.String()
			if !strings.Contains(respBody, "commit_author_app") {
				t.Errorf("value %v: body %q does not name commit_author_app", invalid, respBody)
			}
			if got := mqSettings(t)["commit_author_app"]; got != false {
				t.Fatalf("invalid value %v changed stored commit_author_app to %v", invalid, got)
			}
		}
	}

	// Member cannot write commit_author_app; admin can.
	setRuntimeTestMemberRole(t, testUserID, "member")
	mqUpdate(t, map[string]any{"commit_author_app": true}).Want(http.StatusForbidden)
	if got := mqSettings(t)["commit_author_app"]; got != false {
		t.Fatalf("member write changed commit_author_app to %v", got)
	}

	setRuntimeTestMemberRole(t, testUserID, "admin")
	mqUpdate(t, map[string]any{"commit_author_app": true}).Want(http.StatusOK)
	if got := mqSettings(t)["commit_author_app"]; got != true {
		t.Fatalf("admin write did not persist: %v", got)
	}

	// Generic settings save validates and persists booleans too.
	mqUpdate(t, map[string]any{"settings": map[string]any{"compact_prompt": "Keep SHAs.", "commit_author_app": false}}).Want(http.StatusOK)
	if got := mqSettings(t)["commit_author_app"]; got != false {
		t.Fatalf("generic settings save did not persist: %v", got)
	}
}

func TestWorkspaceCommitAuthorAppBlocksDirectAgentActorAndAllowsAllowTable(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setWorkspaceSettings(t, `{"commit_author_app":false}`)
	hostTaskID := createHandlerTestTaskForAgent(t, testSeededAgentID)
	req := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, map[string]any{"commit_author_app": true}), "id", testWorkspaceID)
	req = asAgentActor(req, testSeededAgentID, hostTaskID)
	body := testutil.Call(t, testHandler.UpdateWorkspace, req).Want(http.StatusForbidden).Body.String()
	if !strings.Contains(body, "passkey_action_required") {
		t.Fatalf("agent actor error = %q, want passkey_action_required", body)
	}
	if got := mqSettings(t)["commit_author_app"]; got != false {
		t.Fatalf("agent actor changed commit_author_app to %v", got)
	}
	if err := decisionaction.CheckConfigChange(decisionaction.SettingsField, []string{"commit_author_app"}); err != nil {
		t.Fatalf("CheckConfigChange(commit_author_app) = %v, want allowed", err)
	}
	if err := validateSettingsPatchValue("commit_author_app", json.RawMessage("true")); err != nil {
		t.Fatalf("validateSettingsPatchValue(true) = %v", err)
	}
	if err := validateSettingsPatchValue("commit_author_app", json.RawMessage(`"yes"`)); err == nil {
		t.Fatal("validateSettingsPatchValue(\"yes\") succeeded, want error")
	}
}

func TestUpdateWorkspaceNotifiesDaemonsOnCommitAuthorAppChange(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	setWorkspaceSettings(t, `{}`)
	notifier := &recordingWorkspaceRefreshNotifier{}
	previous := testHandler.DaemonWorkspaceRefresh
	testHandler.DaemonWorkspaceRefresh = notifier
	t.Cleanup(func() { testHandler.DaemonWorkspaceRefresh = previous })

	mqUpdate(t, map[string]any{"commit_author_app": true}).Want(http.StatusOK)
	if len(notifier.userIDs) == 0 {
		t.Fatal("commit_author_app update did not notify workspace daemons")
	}
}

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// idle_started_guard.after_minutes saves through the same request field as
// after_hours, accepts 30 to 4320, and null clears it (CHE-12608).
func TestWorkspaceIdleGuardAfterMinutes(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	workspace, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, workspace.Settings, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = '{}' WHERE id = $1`, testWorkspaceID)

	patch := func(value any, want int) (guard map[string]any, body string) {
		t.Helper()
		request := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, map[string]any{"idle_started_guard": map[string]any{"after_minutes": value}}), "id", testWorkspaceID)
		rec := testutil.Call(t, testHandler.UpdateWorkspace, request).Want(want)
		stored, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
		if err != nil {
			t.Fatal(err)
		}
		var settings map[string]any
		if err := json.Unmarshal(stored.Settings, &settings); err != nil {
			t.Fatal(err)
		}
		guard, _ = settings["idle_started_guard"].(map[string]any)
		return guard, rec.Body.String()
	}

	for _, ok := range []float64{30, 4320} {
		if guard, _ := patch(ok, http.StatusOK); guard["after_minutes"] != ok {
			t.Fatalf("after_minutes %v was not saved: %v", ok, guard)
		}
	}
	for _, bad := range []any{29, 4321, 30.5, "30", true} {
		guard, body := patch(bad, http.StatusBadRequest)
		if !strings.Contains(body, "after_minutes") {
			t.Errorf("after_minutes %v: error %q does not name the field", bad, body)
		}
		if guard["after_minutes"] != float64(4320) {
			t.Fatalf("invalid after_minutes %v changed the saved value: %v", bad, guard)
		}
	}
	// null clears it: the threshold falls back to after_hours.
	if guard, _ := patch(nil, http.StatusOK); guard["after_minutes"] != nil {
		t.Fatalf("null did not clear after_minutes: %v", guard)
	}
	var settings idleGuardSettings
	_ = json.Unmarshal([]byte(`{"idle_started_guard":{"after_hours":6,"after_minutes":null}}`), &settings)
	if got := settings.threshold().Hours(); got != 6 {
		t.Fatalf("threshold with cleared minutes = %vh, want 6h", got)
	}
}

func TestValidateIdleGuardPatchAction(t *testing.T) {
	for _, ok := range []string{`{"action":"move"}`, `{"action":"redispatch"}`, `{"action":"redispatch","after_minutes":30}`} {
		if err := validateIdleGuardPatch(json.RawMessage(ok)); err != nil {
			t.Errorf("%s rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{`{"action":"kill"}`, `{"action":""}`, `{"action":null}`, `{"action":1}`} {
		err := validateIdleGuardPatch(json.RawMessage(bad))
		if err == nil || !strings.Contains(err.Error(), "action") {
			t.Errorf("%s: err = %v, want one naming action", bad, err)
		}
	}
}

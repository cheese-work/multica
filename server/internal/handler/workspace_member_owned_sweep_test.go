package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestWorkspaceMemberOwnedSweepSettings(t *testing.T) {
	ctx := context.Background()
	workspace, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dbfx.Exec(t, `UPDATE workspace SET settings = $1 WHERE id = $2`, workspace.Settings, testWorkspaceID)
	})
	dbfx.Exec(t, `UPDATE workspace SET settings = '{"member_owned_sweep":{"mode":"on"}}' WHERE id = $1`, testWorkspaceID)
	patch := func(settings any, want int) {
		t.Helper()
		req := withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, map[string]any{"settings": settings}), "id", testWorkspaceID)
		testutil.Call(t, testHandler.UpdateWorkspace, req).Want(want)
	}
	patch(map[string]any{"compact_prompt": "keep"}, http.StatusOK)
	stored, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(stored.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	if string(settings["member_owned_sweep"]) != `{"mode": "on"}` {
		t.Fatalf("unrelated update lost sweep setting: %s", stored.Settings)
	}
	for _, invalid := range []any{map[string]any{"mode": "warn"}, map[string]any{"mode": "on", "extra": true}, "on", nil} {
		patch(map[string]any{"member_owned_sweep": invalid}, http.StatusBadRequest)
	}
	patch(map[string]any{"member_owned_sweep": map[string]any{"mode": "off"}}, http.StatusOK)
	stored, err = testHandler.Queries.GetWorkspace(ctx, parseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stored.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	if string(settings["member_owned_sweep"]) != `{"mode": "off"}` {
		t.Fatalf("setting did not turn off: %s", stored.Settings)
	}
}

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCreateAgentAgentActorRequiresApprovalForEveryBody(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	hostAgentID := createHandlerTestAgent(t, "agent-create-actor-host", nil)
	if _, err := testPool.Exec(ctx, `UPDATE agent SET owner_id = $1 WHERE id = $2`, testUserID, hostAgentID); err != nil {
		t.Fatalf("assign host agent owner: %v", err)
	}
	hostTaskID := createHandlerTestTaskForAgent(t, hostAgentID)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"without instructions", map[string]any{"name": "agent actor no instructions", "runtime_id": testRuntimeID}},
		{"with instructions", map[string]any{"name": "agent actor instructions", "runtime_id": testRuntimeID, "instructions": "do work"}},
		{"case variant", map[string]any{"name": "agent actor variant", "runtime_id": testRuntimeID, "Instructions": "do work"}},
		{"copy marker", map[string]any{"name": "agent actor copy marker", "runtime_id": testRuntimeID, "_multica_action_type": "agent.copy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newRequestAs(testUserID, http.MethodPost, "/api/agents?workspace_id="+testWorkspaceID, tc.body)
			req.Header.Set("X-Agent-ID", hostAgentID)
			req.Header.Set("X-Task-ID", hostTaskID)
			w := httptest.NewRecorder()
			testHandler.CreateAgent(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
			}
			command := "multica decision propose agent.create"
			if tc.name == "copy marker" {
				command = "multica decision propose agent.copy"
			}
			if !strings.Contains(w.Body.String(), "passkey_action_required") || !strings.Contains(w.Body.String(), command) {
				t.Fatalf("refusal does not name %s proposal command: %s", command, w.Body.String())
			}
		})
	}
	memberReq := newRequestAs(testUserID, http.MethodPost, "/api/agents?workspace_id="+testWorkspaceID, map[string]any{
		"name": "member create with marker", "runtime_id": testRuntimeID, "_multica_action_type": "agent.copy",
	})
	memberResp := httptest.NewRecorder()
	testHandler.CreateAgent(memberResp, memberReq)
	if memberResp.Code != http.StatusCreated {
		t.Fatalf("member create with marker status = %d, want 201: %s", memberResp.Code, memberResp.Body.String())
	}
}

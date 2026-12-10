package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/decisionaction"
)

const batchWriteWorkspaceID = "44444444-4444-4444-8444-444444444444"

func batchWriteLiveRoutes() map[string]any {
	live := json.RawMessage(`[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"do A"}]`)
	return map[string]any{
		"/api/agents/" + proposeAgentID:             map[string]any{"instructions": "agent old"},
		"/api/squads/" + proposeSquadID:             map[string]any{"instructions": "squad old"},
		"/api/workspaces/" + batchWriteWorkspaceID:  map[string]any{"context": "ctx old", "settings": map[string]any{}},
		"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"steps": live},
	}
}

func writeBatchWriteManifest(t *testing.T, entries []map[string]any) (dir, manifest string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte("agent new"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	manifest = filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, manifest
}

func TestProposeConfigBatchWriteBuildsOneActionForSixWrites(t *testing.T) {
	proposeServer(t, batchWriteLiveRoutes())
	t.Setenv("MULTICA_WORKSPACE_ID", batchWriteWorkspaceID)
	dir, manifest := writeBatchWriteManifest(t, []map[string]any{
		{"field": "agent.instructions", "target_id": proposeAgentID, "file": "agent.md"},
		{"field": "squad.instructions", "target_id": proposeSquadID, "after": "squad new"},
		{"field": "workspace.context", "after": "ctx new"},
		{"field": "workflow.step.instructions", "target_id": proposeWorkflowID, "status_key": "todo", "after": "do A better"},
		{"field": "workspace.settings", "settings": map[string]any{"mermaid_orientation": "author"}},
	})
	out := filepath.Join(dir, "action.json")
	stdout, err := propose(t, map[string]string{"file": manifest, "out": out}, "batch-write")
	if err != nil {
		t.Fatalf("propose batch-write: %v", err)
	}
	action := readAction(t, out)
	if action.Type != decisionaction.ConfigBatchWrite || action.Version != 1 {
		t.Fatalf("action = %+v", action)
	}
	var params decisionaction.ConfigBatchWriteParams
	raw, _ := json.Marshal(action.Params)
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatal(err)
	}
	if params.WorkspaceID != batchWriteWorkspaceID || len(params.Items) != 5 {
		t.Fatalf("params = %s", raw)
	}
	wantTypes := []string{"agent.instructions.set", "squad.instructions.set", "workspace.context.set", "workflow.step.instructions.set", "workspace.settings.patch"}
	entries := make([]decisionaction.BatchWriteDigestEntry, len(params.Items))
	for i, item := range params.Items {
		if item.Type != wantTypes[i] {
			t.Fatalf("item %d type = %s, want %s", i, item.Type, wantTypes[i])
		}
		target, err := decisionaction.BatchWriteTarget(item.Type, item.Params)
		if err != nil {
			t.Fatal(err)
		}
		var claim struct {
			Base string `json:"base_sha256"`
		}
		_ = json.Unmarshal(item.Params, &claim)
		entries[i] = decisionaction.BatchWriteDigestEntry{Type: item.Type, TargetID: target, SHA256: claim.Base}
	}
	if want := decisionaction.BatchWriteDigest(batchWriteWorkspaceID, entries); params.BaseSHA256 != want {
		t.Fatalf("base_sha256 = %s, want the digest of the item bases %s", params.BaseSHA256, want)
	}
	// The agent item's own digests are the single-write recipe.
	var agentParams map[string]string
	_ = json.Unmarshal(params.Items[0].Params, &agentParams)
	if agentParams["base_sha256"] != sha("agent old") || agentParams["after_sha256"] != sha("agent new") || agentParams["instructions"] != "agent new" {
		t.Fatalf("agent item params = %v", agentParams)
	}
	for _, want := range []string{params.BaseSHA256, "agent.instructions", "workspace.settings", proposeSquadID} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

func TestProposeConfigBatchWriteItemParamsPassServerNormalization(t *testing.T) {
	proposeServer(t, batchWriteLiveRoutes())
	t.Setenv("MULTICA_WORKSPACE_ID", batchWriteWorkspaceID)
	dir, manifest := writeBatchWriteManifest(t, []map[string]any{
		{"field": "agent.instructions", "target_id": strings.ToUpper(proposeAgentID), "file": "agent.md"},
		{"field": "workspace.context", "after": "ctx new"},
		{"field": "workflow.steps", "target_id": proposeWorkflowID, "steps": []map[string]any{{"status_key": "todo", "handler": map[string]any{"type": "agent", "id": "a"}, "instructions": "do B"}}},
	})
	out := filepath.Join(dir, "action.json")
	if _, err := propose(t, map[string]string{"file": manifest, "out": out}, "config.batch_write"); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	raw, _ := json.Marshal(action.Params)
	if _, err := decisionaction.Normalize(decisionaction.Request{Type: action.Type, Version: action.Version, Params: raw}); err != nil {
		t.Fatalf("emitted action fails decisionaction.Normalize: %v", err)
	}
}

func TestProposeConfigBatchWriteRefusesABadManifestBeforeAnyWrite(t *testing.T) {
	seen := proposeServer(t, batchWriteLiveRoutes())
	t.Setenv("MULTICA_WORKSPACE_ID", batchWriteWorkspaceID)
	for name, tc := range map[string]struct {
		manifest string
		wantHTTP int
		wantErr  string
	}{
		"field outside the batch":                              {`[{"field":"member.role","target_id":"` + proposeAgentID + `","after":"x"}]`, 0, "denylisted"},
		"settings key off the allow table":                     {`[{"field":"workspace.settings","settings":{"members":"x"}}]`, 0, "denylisted"},
		"duplicate target":                                     {`[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"a"},{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"b"}]`, 0, "repeats a target"},
		"workflow steps and step instructions of one workflow": {`[{"field":"workflow.step.instructions","target_id":"` + proposeWorkflowID + `","status_key":"todo","after":"a"},{"field":"workflow.steps","target_id":"` + proposeWorkflowID + `","steps":[]}]`, 0, "repeats a target"},
		"missing value":                                        {`[{"field":"agent.instructions","target_id":"` + proposeAgentID + `"}]`, 0, "exactly one of"},
		"target on context":                                    {`[{"field":"workspace.context","target_id":"` + proposeAgentID + `","after":"x"}]`, 0, "target_id is not accepted"},
		"no change":                                            {`[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"agent old"}]`, 1, "no change"},
		"later item invalid after an earlier read":             {`[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"x"},{"field":"squad.instructions","target_id":"55555555-5555-4555-8555-555555555555","after":"y"}]`, 2, "item 1"},
		"empty": {`[]`, 0, "1 to"},
	} {
		t.Run(name, func(t *testing.T) {
			*seen = nil
			_, err := propose(t, map[string]string{"file": writeInput(t, tc.manifest), "dry-run": "true"}, "config.batch_write")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if len(*seen) != tc.wantHTTP {
				t.Fatalf("HTTP requests = %d (%v), want %d", len(*seen), *seen, tc.wantHTTP)
			}
		})
	}
}

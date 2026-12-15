package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/decisionaction"
	"github.com/multica-ai/multica/server/pkg/skillbundle"
)

const (
	proposeAgentID    = "11111111-1111-4111-8111-111111111111"
	proposeSquadID    = "22222222-2222-4222-8222-222222222222"
	proposeWorkflowID = "33333333-3333-4333-8333-333333333333"
)

func sha(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func newConfigProposeTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "propose"}
	c.Flags().String("file", "", "")
	c.Flags().String("out", "", "")
	c.Flags().Bool("dry-run", false, "")
	c.Flags().String("status-key", "", "")
	c.Flags().StringArray("set", nil, "")
	c.Flags().Int("expires-in", 0, "")
	c.Flags().Int("max-runs", 0, "")
	c.Flags().Bool("include-child-prs", false, "")
	return c
}

// proposeServer answers the live GETs from routes and records every request
// path, so a test can prove a refused proposal read nothing.
func proposeServer(t *testing.T, routes map[string]any) *[]string {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		body, ok := routes[r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	return &seen
}

type proposeAction struct {
	Type    string                     `json:"type"`
	Version int                        `json:"version"`
	Params  map[string]json.RawMessage `json:"params"`
	Expires int64                      `json:"expires_in_seconds"`
}

func (a proposeAction) str(t *testing.T, key string) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(a.Params[key], &value); err != nil {
		t.Fatalf("param %s = %s: %v", key, a.Params[key], err)
	}
	return value
}

func writeInput(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// propose runs the command with the flags and returns stdout. It fails the test
// on error unless wantErr.
func propose(t *testing.T, flags map[string]string, args ...string) (string, error) {
	t.Helper()
	cmd := newConfigProposeTestCmd()
	for name, value := range flags {
		if name == "set" {
			for _, pair := range strings.Split(value, "\x00") {
				_ = cmd.Flags().Set("set", pair)
			}
			continue
		}
		if err := cmd.Flags().Set(name, value); err != nil {
			t.Fatal(err)
		}
	}
	return captureStdout(t, func() error { return runConfigPropose(cmd, args) })
}

func readAction(t *testing.T, path string) proposeAction {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file must pass the same envelope check `decision request` applies.
	if _, err := readDecisionAction(path); err != nil {
		t.Fatalf("action file refused by decision request: %v", err)
	}
	var action proposeAction
	if err := json.Unmarshal(text, &action); err != nil {
		t.Fatal(err)
	}
	return action
}

func TestProposeAgentInstructionsWritesTheActionFileWithBothDigests(t *testing.T) {
	seen := proposeServer(t, map[string]any{"/api/agents/" + proposeAgentID: map[string]any{"instructions": "old text"}})
	out := filepath.Join(t.TempDir(), "action.json")
	stdout, err := propose(t, map[string]string{"file": writeInput(t, "new text"), "out": out}, "agent.instructions", proposeAgentID)
	if err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	if action.Type != "agent.instructions.set" || action.Version != 1 {
		t.Fatalf("action = %+v", action)
	}
	if action.str(t, "agent_id") != proposeAgentID || action.str(t, "instructions") != "new text" {
		t.Fatalf("params = %s", action.Params)
	}
	if action.str(t, "base_sha256") != sha("old text") || action.str(t, "after_sha256") != sha("new text") {
		t.Fatalf("digests = %s / %s", action.Params["base_sha256"], action.Params["after_sha256"])
	}
	if !strings.Contains(stdout, sha("old text")) || !strings.Contains(stdout, sha("new text")) {
		t.Errorf("stdout lacks the digests: %s", stdout)
	}
	if len(*seen) != 1 {
		t.Errorf("requests = %v, want one GET", *seen)
	}
}

func TestProposeDryRunPrintsDigestsAndActionAndWritesNothing(t *testing.T) {
	proposeServer(t, map[string]any{"/api/squads/" + proposeSquadID: map[string]any{"instructions": "old"}})
	dir := t.TempDir()
	t.Chdir(dir)
	stdout, err := propose(t, map[string]string{"file": writeInput(t, "new"), "dry-run": "true"}, "squad.instructions", proposeSquadID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{sha("old"), sha("new"), `"type": "squad.instructions.set"`, `"squad_id": "` + proposeSquadID + `"`} {
		if !strings.Contains(stdout, want) {
			t.Errorf("dry run output lacks %q:\n%s", want, stdout)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("dry run wrote files: %v", entries)
	}
}

func TestProposeWorkspaceContextUsesTheCurrentWorkspaceAndReadsNullAsEmpty(t *testing.T) {
	proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"context": nil}})
	out := filepath.Join(t.TempDir(), "action.json")
	if _, err := propose(t, map[string]string{"file": writeInput(t, "ctx"), "out": out}, "workspace.context"); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	if action.Type != "workspace.context.set" || action.str(t, "workspace_id") != "ws-1" || action.str(t, "context") != "ctx" {
		t.Fatalf("action = %+v params %s", action, action.Params)
	}
	if action.str(t, "base_sha256") != sha("") {
		t.Errorf("a NULL context must hash as empty, got %s", action.Params["base_sha256"])
	}
}

func TestProposeWorkflowStepsHashesTheGETShapeWithTheServerRecipe(t *testing.T) {
	live := json.RawMessage(`[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"x"}]`)
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"id": proposeWorkflowID, "steps": live}})
	next := `[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"y <z>"}]`
	out := filepath.Join(t.TempDir(), "action.json")
	if _, err := propose(t, map[string]string{"file": writeInput(t, next), "out": out}, "workflow.steps", proposeWorkflowID); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	wantBase, _ := decisionaction.WorkflowDigest(proposeWorkflowID, live)
	wantAfter, _ := decisionaction.WorkflowDigest(proposeWorkflowID, json.RawMessage(next))
	if action.Type != "workflow.steps.set" || action.str(t, "base_sha256") != wantBase || action.str(t, "after_sha256") != wantAfter {
		t.Fatalf("action = %+v params %s", action, action.Params)
	}
	var got, want any
	_ = json.Unmarshal(action.Params["steps"], &got)
	_ = json.Unmarshal([]byte(next), &want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("steps = %s, want the file's steps", action.Params["steps"])
	}
}

func TestProposeWorkflowStepInstructionsChangesOnlyTheNamedStep(t *testing.T) {
	live := json.RawMessage(`[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"a"},{"status_key":"review","handler":{"type":"agent","id":"a"},"instructions":"b"}]`)
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"steps": live}})
	flags := map[string]string{"file": writeInput(t, "B2"), "status-key": "review", "out": filepath.Join(t.TempDir(), "a.json")}
	if _, err := propose(t, flags, "workflow.step.instructions", proposeWorkflowID); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, flags["out"])
	wantBase, _ := decisionaction.WorkflowDigest(proposeWorkflowID, live)
	wantAfter, _ := decisionaction.WorkflowDigest(proposeWorkflowID, json.RawMessage(`[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"a"},{"status_key":"review","handler":{"type":"agent","id":"a"},"instructions":"B2"}]`))
	if action.Type != "workflow.step.instructions.set" || action.str(t, "status_key") != "review" || action.str(t, "instructions") != "B2" || action.str(t, "base_sha256") != wantBase {
		t.Fatalf("action = %+v params %s", action, action.Params)
	}
	// The server computes the after digest for this action; the CLI only shows it.
	if _, sent := action.Params["after_sha256"]; sent {
		t.Error("workflow.step.instructions.set takes no after_sha256")
	}
	stdout, _ := propose(t, map[string]string{"file": flags["file"], "status-key": "review", "dry-run": "true"}, "workflow.step.instructions", proposeWorkflowID)
	if !strings.Contains(stdout, wantAfter) {
		t.Errorf("dry run lacks the after digest %s:\n%s", wantAfter, stdout)
	}
	if _, err := propose(t, map[string]string{"file": flags["file"], "status-key": "nope", "dry-run": "true"}, "workflow.step.instructions", proposeWorkflowID); err == nil {
		t.Error("an unknown status key was accepted")
	}
}

func TestProposeSettingsPatchDigestsTheNamedKeysOnly(t *testing.T) {
	workspace := map[string]any{"settings": map[string]any{"compact_prompt": "old", "wakeups_paused": true, "auto_compact": map[string]any{"a": 1, "b": 2}, "unrelated": "x"}}
	proposeServer(t, map[string]any{"/api/workspaces/ws-1": workspace})
	out := filepath.Join(t.TempDir(), "action.json")
	flags := map[string]string{"out": out, "set": strings.Join([]string{"compact_prompt=new", "wakeups_paused:=false", `auto_compact:={"b":3}`, "mermaid_orientation:=null"}, "\x00")}
	if _, err := propose(t, flags, "workspace.settings"); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	wantBase, _ := decisionaction.SettingsDigest("ws-1", map[string]json.RawMessage{
		"compact_prompt": raw(`"old"`), "wakeups_paused": raw(`true`), "auto_compact": raw(`{"a":1,"b":2}`), "mermaid_orientation": nil})
	// An unpaused workspace stores no switch, an object key keeps its unnamed fields.
	wantAfter, _ := decisionaction.SettingsDigest("ws-1", map[string]json.RawMessage{
		"compact_prompt": raw(`"new"`), "wakeups_paused": nil, "auto_compact": raw(`{"a":1,"b":3}`), "mermaid_orientation": nil})
	if action.Type != "workspace.settings.patch" || action.str(t, "workspace_id") != "ws-1" || action.str(t, "base_sha256") != wantBase || action.str(t, "after_sha256") != wantAfter {
		t.Fatalf("action = %+v params %s", action, action.Params)
	}
	var settings map[string]json.RawMessage
	_ = json.Unmarshal(action.Params["settings"], &settings)
	if len(settings) != 4 || string(settings["compact_prompt"]) != `"new"` || string(settings["wakeups_paused"]) != `false` {
		t.Errorf("settings = %s", action.Params["settings"])
	}
}

func TestProposeSettingsPatchStepWatchdogObjectMerge(t *testing.T) {
	workspace := map[string]any{"settings": map[string]any{"step_watchdog": map[string]any{"mode": "on", "after_minutes": 15}}}
	proposeServer(t, map[string]any{"/api/workspaces/ws-1": workspace})
	out := filepath.Join(t.TempDir(), "action.json")
	flags := map[string]string{"out": out, "set": `step_watchdog:={"mode":"off"}`}
	if _, err := propose(t, flags, "workspace.settings"); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	wantBase, _ := decisionaction.SettingsDigest("ws-1", map[string]json.RawMessage{
		"step_watchdog": raw(`{"after_minutes":15,"mode":"on"}`),
	})
	wantAfter, _ := decisionaction.SettingsDigest("ws-1", map[string]json.RawMessage{
		"step_watchdog": raw(`{"after_minutes":15,"mode":"off"}`),
	})
	if action.str(t, "base_sha256") != wantBase || action.str(t, "after_sha256") != wantAfter {
		t.Fatalf("digests = %s / %s, want %s / %s", action.str(t, "base_sha256"), action.str(t, "after_sha256"), wantBase, wantAfter)
	}
}

const routingStatusesStored = `{"dm_title":{"agent_id":"a1"},"routing":{"agent_id":"r1","fallback_agent_id":"r2","statuses":["todo","blocked"],"overrides":{"todo":"r3"}}}`

// The CLI's digests must be the ones the server recomputes: the server lays
// statuses over the stored object and keeps agent_id and the other fields.
func TestProposeBackgroundAgentsStatusesKeepsTheStoredRoutingFields(t *testing.T) {
	var stored map[string]any
	_ = json.Unmarshal([]byte(routingStatusesStored), &stored)
	proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{"background_agents": stored}}})
	out := filepath.Join(t.TempDir(), "action.json")
	flags := map[string]string{"out": out, "set": `background_agents:={"routing":{"statuses":["todo","merged"]}}`}
	if _, err := propose(t, flags, "workspace.settings"); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	wantBase, _ := decisionaction.SettingsDigest("ws-1", map[string]json.RawMessage{"background_agents": json.RawMessage(routingStatusesStored)})
	wantAfter, _ := decisionaction.SettingsDigest("ws-1", map[string]json.RawMessage{"background_agents": json.RawMessage(
		`{"dm_title":{"agent_id":"a1"},"routing":{"agent_id":"r1","fallback_agent_id":"r2","statuses":["todo","merged"],"overrides":{"todo":"r3"}}}`)})
	if action.str(t, "base_sha256") != wantBase || action.str(t, "after_sha256") != wantAfter {
		t.Fatalf("digests = %s / %s, want %s / %s", action.str(t, "base_sha256"), action.str(t, "after_sha256"), wantBase, wantAfter)
	}
}

func TestProposeBackgroundAgentsRefusesWhatTheServerRefuses(t *testing.T) {
	var stored map[string]any
	_ = json.Unmarshal([]byte(routingStatusesStored), &stored)
	for name, set := range map[string]string{
		"agent slot":   `background_agents:={"routing":{"agent_id":"x"}}`,
		"null":         `background_agents:=null`,
		"empty":        `background_agents:={"routing":{"statuses":[]}}`,
		"long key":     `background_agents:={"routing":{"statuses":["` + strings.Repeat("a", 33) + `"]}}`,
		"upper case":   `background_agents:={"routing":{"statuses":["Blocked"]}}`,
		"repeated key": `background_agents:={"routing":{"statuses":["todo","todo"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{"background_agents": stored}}})
			out := filepath.Join(t.TempDir(), "action.json")
			if _, err := propose(t, map[string]string{"out": out, "set": set}, "workspace.settings"); err == nil {
				t.Fatalf("%s was accepted", set)
			}
			if _, err := os.Stat(out); err == nil {
				t.Fatal("an action file was written")
			}
		})
	}
	t.Run("no routing agent", func(t *testing.T) {
		proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{}}})
		flags := map[string]string{"out": filepath.Join(t.TempDir(), "action.json"), "set": `background_agents:={"routing":{"statuses":["todo"]}}`}
		if _, err := propose(t, flags, "workspace.settings"); err == nil || !strings.Contains(err.Error(), "routing agent") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProposeRefusesDeniedFieldsAndKeysBeforeReadingAnything(t *testing.T) {
	seen := proposeServer(t, map[string]any{})
	input := writeInput(t, "x")
	for name, tc := range map[string]struct {
		flags map[string]string
		args  []string
	}{
		"project description":   {map[string]string{"file": input}, []string{"project.description", proposeAgentID}},
		"unknown field":         {map[string]string{"file": input}, []string{"member.role", proposeAgentID}},
		"delegation switch":     {map[string]string{"set": "delegated_governed_writes:=true"}, []string{"workspace.settings"}},
		"key not on the table":  {map[string]string{"set": "decision_gate:=false"}, []string{"workspace.settings"}},
		"mixed allowed+denied":  {map[string]string{"set": "compact_prompt=x\x00repos:=[]"}, []string{"workspace.settings"}},
		"settings without keys": {map[string]string{}, []string{"workspace.settings"}},
	} {
		t.Run(name, func(t *testing.T) {
			flags := tc.flags
			flags["out"] = filepath.Join(t.TempDir(), "a.json")
			_, err := propose(t, flags, tc.args...)
			if err == nil || !strings.Contains(err.Error(), "denylisted") {
				t.Fatalf("err = %v, want a denylisted refusal", err)
			}
			if _, statErr := os.Stat(flags["out"]); statErr == nil {
				t.Error("an action file was written for a refused change")
			}
		})
	}
	if len(*seen) != 0 {
		t.Errorf("refused proposals read %v", *seen)
	}
}

func TestProposeRejectsBadInputWithoutWriting(t *testing.T) {
	proposeServer(t, map[string]any{"/api/agents/" + proposeAgentID: map[string]any{"instructions": "old"}})
	out := filepath.Join(t.TempDir(), "a.json")
	for name, tc := range map[string]struct {
		flags map[string]string
		args  []string
	}{
		"no file":         {map[string]string{}, []string{"agent.instructions", proposeAgentID}},
		"not a uuid":      {map[string]string{"file": writeInput(t, "x")}, []string{"agent.instructions", "nope"}},
		"no target":       {map[string]string{"file": writeInput(t, "x")}, []string{"agent.instructions"}},
		"nul byte":        {map[string]string{"file": writeInput(t, "a\x00b")}, []string{"agent.instructions", proposeAgentID}},
		"no out, no dry":  {map[string]string{"file": writeInput(t, "x")}, []string{"agent.instructions", proposeAgentID}},
		"steps not array": {map[string]string{"file": writeInput(t, `{}`), "out": out}, []string{"workflow.steps", proposeWorkflowID}},
		"set with file":   {map[string]string{"file": writeInput(t, "x"), "set": "compact_prompt=x", "out": out}, []string{"workspace.settings"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := propose(t, tc.flags, tc.args...); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a file was written for bad input")
	}
}

func TestProposeCarriesTheExpiryWhenAsked(t *testing.T) {
	proposeServer(t, map[string]any{"/api/agents/" + proposeAgentID: map[string]any{"instructions": "old"}})
	out := filepath.Join(t.TempDir(), "a.json")
	if _, err := propose(t, map[string]string{"file": writeInput(t, "new"), "out": out, "expires-in": "7200"}, "agent.instructions", proposeAgentID); err != nil {
		t.Fatal(err)
	}
	if action := readAction(t, out); action.Expires != 7200 {
		t.Errorf("expires_in_seconds = %d", action.Expires)
	}
}

// The server trims a step's instructions (and clears them on a handler-less
// step) before it hashes the stored steps, so the digest the CLI shows must be
// the digest of that result, not of the raw file.
func TestProposeWorkflowStepsHashesTheServerNormalizedInstructions(t *testing.T) {
	live := json.RawMessage(`[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"x"},{"status_key":"done","handler":{"type":"none"},"instructions":""}]`)
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"steps": live}})
	raw := `[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"  y\n\n"},{"status_key":"done","handler":{"type":"none"},"instructions":"dropped"}]`
	normalized := `[{"status_key":"todo","handler":{"type":"agent","id":"a"},"instructions":"y"},{"status_key":"done","handler":{"type":"none"},"instructions":""}]`
	out := filepath.Join(t.TempDir(), "action.json")
	if _, err := propose(t, map[string]string{"file": writeInput(t, raw), "out": out}, "workflow.steps", proposeWorkflowID); err != nil {
		t.Fatal(err)
	}
	action := readAction(t, out)
	want, _ := decisionaction.WorkflowDigest(proposeWorkflowID, json.RawMessage(normalized))
	if action.str(t, "after_sha256") != want {
		t.Errorf("after_sha256 = %s, want the digest of the normalized steps %s", action.str(t, "after_sha256"), want)
	}
}

func TestProposeWorkflowStepInstructionsTrimsLikeTheServer(t *testing.T) {
	live := json.RawMessage(`[{"status_key":"review","handler":{"type":"agent","id":"a"},"instructions":"b"}]`)
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"steps": live}})
	out := filepath.Join(t.TempDir(), "action.json")
	if _, err := propose(t, map[string]string{"file": writeInput(t, "B2\n"), "status-key": "review", "out": out}, "workflow.step.instructions", proposeWorkflowID); err != nil {
		t.Fatal(err)
	}
	if got := readAction(t, out).str(t, "instructions"); got != "B2" {
		t.Errorf("instructions = %q, want the trimmed text", got)
	}
}

func TestProposeWorkflowStepInstructionsRefusesAHandlerlessStep(t *testing.T) {
	live := json.RawMessage(`[{"status_key":"review","handler":{"type":"none"},"instructions":""}]`)
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"steps": live}})
	flags := map[string]string{"file": writeInput(t, "B2"), "status-key": "review", "dry-run": "true"}
	if _, err := propose(t, flags, "workflow.step.instructions", proposeWorkflowID); err == nil {
		t.Error("instructions on a handler-less step were accepted; the server would drop them")
	}
}

func TestProposeWorkflowBudgetHashesTheLiveBudgetAndSendsOnlyNamedFields(t *testing.T) {
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"id": proposeWorkflowID, "max_runs_per_issue": nil, "include_child_prs": true}})
	out := filepath.Join(t.TempDir(), "action.json")
	stdout, err := propose(t, map[string]string{"max-runs": "40", "include-child-prs": "false", "out": out}, "workflow.budget", proposeWorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	forty := 40
	wantBase := decisionaction.WorkflowBudgetDigest(proposeWorkflowID, nil, true)
	wantAfter := decisionaction.WorkflowBudgetDigest(proposeWorkflowID, &forty, false)
	action := readAction(t, out)
	if action.Type != "workflow.budget.set" || action.str(t, "workflow_id") != proposeWorkflowID || action.str(t, "base_sha256") != wantBase {
		t.Fatalf("action = %+v params %s", action, action.Params)
	}
	if string(action.Params["max_runs_per_issue"]) != "40" || string(action.Params["include_child_prs"]) != "false" {
		t.Errorf("budget params = %s", action.Params)
	}
	if !strings.Contains(stdout, wantBase) || !strings.Contains(stdout, wantAfter) {
		t.Errorf("stdout lacks the digests: %s", stdout)
	}

	// Naming one field leaves the other out of the action and out of the digest.
	only := filepath.Join(t.TempDir(), "only.json")
	if _, err := propose(t, map[string]string{"include-child-prs": "false", "out": only}, "workflow.budget", proposeWorkflowID); err != nil {
		t.Fatal(err)
	}
	if _, present := readAction(t, only).Params["max_runs_per_issue"]; present {
		t.Error("an unnamed cap was sent")
	}
}

func TestProposeWorkflowBudgetRejectsBadInputWithoutWriting(t *testing.T) {
	proposeServer(t, map[string]any{"/api/issue-workflows/" + proposeWorkflowID: map[string]any{"id": proposeWorkflowID, "include_child_prs": true}})
	out := filepath.Join(t.TempDir(), "a.json")
	for name, tc := range map[string]struct {
		flags map[string]string
		args  []string
	}{
		"no budget flag":      {map[string]string{"out": out}, []string{"workflow.budget", proposeWorkflowID}},
		"cap above limit":     {map[string]string{"max-runs": "1001", "out": out}, []string{"workflow.budget", proposeWorkflowID}},
		"negative cap":        {map[string]string{"max-runs": "-1", "out": out}, []string{"workflow.budget", proposeWorkflowID}},
		"file is not taken":   {map[string]string{"max-runs": "5", "file": writeInput(t, "x"), "out": out}, []string{"workflow.budget", proposeWorkflowID}},
		"no target":           {map[string]string{"max-runs": "5", "out": out}, []string{"workflow.budget"}},
		"flag on other field": {map[string]string{"max-runs": "5", "file": writeInput(t, "x"), "out": out}, []string{"agent.instructions", proposeAgentID}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := propose(t, tc.flags, tc.args...); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a file was written for bad input")
	}
}

// CHE-7666: capability_routing is on the settings allow table, so a dry run proposes it.
func TestProposeCapabilityRoutingDryRunIsAccepted(t *testing.T) {
	proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{}}})
	table := `{"feat":{"author":"` + proposeAgentID + `","reviewers":["` + proposeSquadID + `"]}}`
	stdout, err := propose(t, map[string]string{"dry-run": "true", "set": "capability_routing:=" + table}, "workspace.settings")
	if err != nil {
		t.Fatalf("dry run refused: %v", err)
	}
	if !strings.Contains(stdout, "workspace.settings.patch") || !strings.Contains(stdout, "capability_routing") {
		t.Fatalf("dry run output = %s", stdout)
	}
}

// CHE-7716: a dry run must refuse a mode value the server refuses at request
// time, before any read, and name the allowed modes.
func TestProposeModeSettingsDryRunRefusesInvalidMode(t *testing.T) {
	for _, key := range []string{"auto_close", "blocked_run_skip", "run_guard", "run_budget", "wakeup_live_join"} {
		for name, value := range map[string]string{
			"unknown mode":   `{"mode":"bogus"}`,
			"not an object":  `"block"`,
			"array":          `["block"]`,
			"missing mode":   `{}`,
			"extra field":    `{"mode":"block","top_level":true}`,
			"non-string mod": `{"mode":1}`,
		} {
			t.Run(key+"/"+name, func(t *testing.T) {
				seen := proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{}}})
				stdout, err := propose(t, map[string]string{"dry-run": "true", "set": key + ":=" + value}, "workspace.settings")
				if err == nil {
					t.Fatalf("dry run accepted %s; stdout = %s", value, stdout)
				}
				for _, mode := range []string{"off", "warn", "block"} {
					if !strings.Contains(err.Error(), mode) {
						t.Errorf("error %q does not name mode %q", err, mode)
					}
				}
				if !strings.Contains(err.Error(), key) {
					t.Errorf("error %q does not name the key", err)
				}
				if len(*seen) != 0 {
					t.Errorf("refused value still read %v", *seen)
				}
			})
		}
	}
}

func TestProposeModeSettingsDryRunAcceptsValidMode(t *testing.T) {
	for _, key := range []string{"auto_close", "blocked_run_skip", "run_guard", "run_budget", "wakeup_live_join"} {
		for _, mode := range []string{"off", "warn", "block"} {
			t.Run(key+"/"+mode, func(t *testing.T) {
				proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{}}})
				stdout, err := propose(t, map[string]string{"dry-run": "true", "set": key + `:={"mode":"` + mode + `"}`}, "workspace.settings")
				if err != nil {
					t.Fatalf("dry run refused: %v", err)
				}
				if !strings.Contains(stdout, "before_sha256:") || !strings.Contains(stdout, "after_sha256:") {
					t.Fatalf("both digests not printed: %s", stdout)
				}
			})
		}
	}
}

// A null removes the key, so the mode check leaves it alone (the server does too).
func TestProposeModeSettingsDryRunAcceptsNull(t *testing.T) {
	proposeServer(t, map[string]any{"/api/workspaces/ws-1": map[string]any{"settings": map[string]any{}}})
	if _, err := propose(t, map[string]string{"dry-run": "true", "set": "auto_close:=null"}, "workspace.settings"); err != nil {
		t.Fatalf("null refused: %v", err)
	}
}

func TestProposeConfigBatchDeleteWritesMultiTargetAction(t *testing.T) {
	wsID := "44444444-4444-4444-8444-444444444444"
	proposeServer(t, map[string]any{
		"/api/agents/" + proposeAgentID: map[string]any{"instructions": "keep agent\ndrop me"},
		"/api/squads/" + proposeSquadID: map[string]any{"instructions": "First rule. Dead sentence. Last rule."},
		"/api/workspaces/" + wsID:       map[string]any{"context": "ctx keep\nctx drop"},
	})
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)

	dir := t.TempDir()
	agentFile := filepath.Join(dir, "agent.md")
	if err := os.WriteFile(agentFile, []byte("keep agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "manifest.json")
	rawManifest, _ := json.Marshal([]map[string]any{
		{"field": "workspace.context", "after": "ctx keep"},
		{"field": "squad.instructions", "target_id": proposeSquadID, "after": "First rule. Last rule."},
		{"field": "agent.instructions", "target_id": proposeAgentID, "file": "agent.md", "base_sha256": sha("keep agent\ndrop me")},
	})
	if err := os.WriteFile(manifest, rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "batch-action.json")
	stdout, err := propose(t, map[string]string{"file": manifest, "out": out}, "config.batch_delete")
	if err != nil {
		t.Fatalf("propose config.batch_delete: %v", err)
	}
	action := readAction(t, out)
	if action.Type != decisionaction.ConfigBatchDelete || action.Version != 1 {
		t.Fatalf("action = %+v", action)
	}
	if _, err := decisionaction.Normalize(decisionaction.Request{
		Type: action.Type, Version: action.Version,
		Params: func() json.RawMessage { b, _ := json.Marshal(action.Params); return b }(),
	}); err != nil {
		t.Fatalf("emitted action fails decisionaction.Normalize: %v", err)
	}
	if !strings.Contains(stdout, action.str(t, "base_sha256")) || !strings.Contains(stdout, action.str(t, "after_sha256")) {
		t.Fatalf("stdout lacks digests:\n%s", stdout)
	}
}

func TestProposeConfigBatchDeleteRefusesBadManifestAndNonDeletion(t *testing.T) {
	wsID := "44444444-4444-4444-8444-444444444444"
	seen := proposeServer(t, map[string]any{
		"/api/agents/" + proposeAgentID: map[string]any{"instructions": "keep agent\ndrop me"},
	})
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)

	for name, tc := range map[string]struct {
		manifest string
		wantHTTP int
		wantErr  string
	}{
		"unsupported field before http": {
			manifest: `[{"field":"member.role","target_id":"` + proposeAgentID + `","after":"x"}]`,
			wantHTTP: 0,
			wantErr:  "denylisted",
		},
		"duplicate target before http": {
			manifest: `[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"a"},{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"b"}]`,
			wantHTTP: 0,
			wantErr:  "duplicate",
		},
		"unexpected positional target before http": {
			manifest: `[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"keep agent"}]`,
			wantHTTP: 0,
			wantErr:  "target id",
		},
		"added byte rejected": {
			manifest: `[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"keep agent!"}]`,
			wantHTTP: 1,
			wantErr:  "not_deletion_only",
		},
		"drifted base_sha256 rejected": {
			manifest: `[{"field":"agent.instructions","target_id":"` + proposeAgentID + `","after":"keep agent","base_sha256":"` + strings.Repeat("0", 64) + `"}]`,
			wantHTTP: 1,
			wantErr:  "precondition_drift",
		},
	} {
		t.Run(name, func(t *testing.T) {
			*seen = nil
			m := writeInput(t, tc.manifest)
			args := []string{"config.batch_delete"}
			if name == "unexpected positional target before http" {
				args = append(args, proposeAgentID)
			}
			_, err := propose(t, map[string]string{"file": m, "dry-run": "true"}, args...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if len(*seen) != tc.wantHTTP {
				t.Fatalf("HTTP requests = %d (%v), want %d", len(*seen), *seen, tc.wantHTTP)
			}
		})
	}
}

func testSkillBundleHash(id, name, desc, content string, files []skillbundle.File) string {
	return skillbundle.BuildManifest(skillbundle.Skill{
		ID:          id,
		Source:      skillbundle.SourceWorkspace,
		Name:        name,
		Description: desc,
		Content:     content,
		Files:       files,
	}).Hash
}

func TestProposeAgentSkillsTrimBatchWritesMultiTargetAction(t *testing.T) {
	wsID := "44444444-4444-4444-8444-444444444444"
	agentB := "11111111-1111-4111-8111-111111111112"
	agentA := "11111111-1111-4111-8111-111111111111"
	skill1 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	skill2 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"
	skill3 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3"

	skill1Files := []skillbundle.File{{Path: "refs/a.md", Content: "alpha"}}
	m1 := testSkillBundleHash(skill1, "alpha", "d1", "c1", skill1Files)
	m2 := testSkillBundleHash(skill2, "beta", "d2", "c2", nil)
	m3 := testSkillBundleHash(skill3, "gamma", "d3", "c3", nil)

	seen := proposeServer(t, map[string]any{
		"/api/agents/" + agentA + "/skills": []map[string]any{
			{"id": skill2, "name": "beta", "description": "d2", "enabled": true},
			{"id": skill1, "name": "alpha", "description": "d1", "enabled": true},
			{"id": skill3, "name": "gamma", "description": "d3", "enabled": false},
		},
		"/api/agents/" + agentB + "/skills": []map[string]any{
			{"id": skill2, "name": "beta", "description": "d2", "enabled": true},
			{"id": skill3, "name": "gamma", "description": "d3", "enabled": true},
		},
		"/api/skills/" + skill1: map[string]any{
			"id": skill1, "name": "alpha", "description": "d1", "content": "c1",
			"files": []map[string]any{{"path": "refs/a.md", "content": "alpha"}},
		},
		"/api/skills/" + skill2: map[string]any{
			"id": skill2, "name": "beta", "description": "d2", "content": "c2", "files": []any{},
		},
		"/api/skills/" + skill3: map[string]any{
			"id": skill3, "name": "gamma", "description": "d3", "content": "c3", "files": []any{},
		},
	})
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)

	baseA := sha("skill-set/v1\n" + skill1 + ":true:" + m1 + "\n" + skill2 + ":true:" + m2 + "\n" + skill3 + ":false:" + m3 + "\n")
	afterA := sha("skill-set/v1\n" + skill1 + ":true:" + m1 + "\n")
	baseB := sha("skill-set/v1\n" + skill2 + ":true:" + m2 + "\n" + skill3 + ":true:" + m3 + "\n")
	afterB := sha("skill-set/v1\n")

	manifest := writeInput(t, fmt.Sprintf(`[
		{"agent_id": %q, "skill_ids": [], "base_sha256": %q},
		{"agent_id": %q, "skill_ids": [%q, %q]}
	]`, agentB, baseB, agentA, skill1, skill1))
	out := filepath.Join(t.TempDir(), "trim-action.json")
	stdout, err := propose(t, map[string]string{"file": manifest, "out": out}, "agent.skills_trim_batch")
	if err != nil {
		t.Fatalf("propose agent.skills_trim_batch: %v", err)
	}
	action := readAction(t, out)
	if action.Type != decisionaction.AgentSkillsTrimBatch || action.Version != 1 {
		t.Fatalf("action = %+v", action)
	}
	rawParams, _ := json.Marshal(action.Params)
	norm, err := decisionaction.Normalize(decisionaction.Request{Type: action.Type, Version: action.Version, Params: rawParams})
	if err != nil {
		t.Fatalf("emitted action fails decisionaction.Normalize: %v", err)
	}
	var params decisionaction.AgentSkillsTrimBatchParams
	if err := json.Unmarshal(norm.Params, &params); err != nil {
		t.Fatal(err)
	}
	if params.WorkspaceID != wsID || len(params.Targets) != 2 {
		t.Fatalf("params = %+v", params)
	}
	if params.Targets[0].AgentID != agentA || params.Targets[0].BaseSHA256 != baseA || params.Targets[0].AfterSHA256 != afterA {
		t.Fatalf("target[0] = %+v, want %s/%s", params.Targets[0], baseA, afterA)
	}
	if params.Targets[1].AgentID != agentB || params.Targets[1].BaseSHA256 != baseB || params.Targets[1].AfterSHA256 != afterB {
		t.Fatalf("target[1] = %+v, want %s/%s", params.Targets[1], baseB, afterB)
	}
	if !strings.Contains(stdout, params.BaseSHA256) || !strings.Contains(stdout, params.AfterSHA256) {
		t.Fatalf("stdout lacks aggregate digests:\n%s", stdout)
	}
	// Each unique skill should be fetched once (3 skills + 2 agents = 5 GETs).
	if len(*seen) != 5 {
		t.Fatalf("HTTP GET count = %d (%v), want 5 (deduped skill fetches)", len(*seen), *seen)
	}
}

func TestProposeAgentSkillsTrimBatchSupportsMaxTargets(t *testing.T) {
	wsID := "44444444-4444-4444-8444-444444444444"
	skill1 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	skill2 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"
	routes := map[string]any{
		"/api/skills/" + skill1: map[string]any{"id": skill1, "name": "s1", "description": "d1", "content": "c1", "files": []any{}},
		"/api/skills/" + skill2: map[string]any{"id": skill2, "name": "s2", "description": "d2", "content": "c2", "files": []any{}},
	}
	manifestItems := make([]map[string]any, decisionaction.MaxAgentSkillsTrimTargets)
	for i := range manifestItems {
		agentID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
		routes["/api/agents/"+agentID+"/skills"] = []map[string]any{
			{"id": skill1, "name": "s1", "description": "d1", "enabled": true},
			{"id": skill2, "name": "s2", "description": "d2", "enabled": true},
		}
		manifestItems[i] = map[string]any{"agent_id": agentID, "skill_ids": []string{skill1}}
	}
	proposeServer(t, routes)
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)
	raw, _ := json.Marshal(manifestItems)
	out := filepath.Join(t.TempDir(), "trim-25.json")
	if _, err := propose(t, map[string]string{"file": writeInput(t, string(raw)), "out": out}, "agent.skills_trim_batch"); err != nil {
		t.Fatalf("propose 25 targets: %v", err)
	}
	action := readAction(t, out)
	var targets []decisionaction.AgentSkillsTrimBatchTarget
	if err := json.Unmarshal(action.Params["targets"], &targets); err != nil || len(targets) != decisionaction.MaxAgentSkillsTrimTargets {
		t.Fatalf("targets len = %d (err=%v), want 25", len(targets), err)
	}
}

func TestProposeAgentSkillsTrimBatchRefusesBadManifestDriftAndNonSubset(t *testing.T) {
	wsID := "44444444-4444-4444-8444-444444444444"
	skill1 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	skill2 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"
	skill3 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3"
	seen := proposeServer(t, map[string]any{
		"/api/agents/" + proposeAgentID + "/skills": []map[string]any{
			{"id": skill1, "name": "s1", "description": "d1", "enabled": true},
			{"id": skill2, "name": "s2", "description": "d2", "enabled": false},
		},
		"/api/skills/" + skill1: map[string]any{"id": skill1, "name": "s1", "description": "d1", "content": "c1", "files": []any{}},
		"/api/skills/" + skill2: map[string]any{"id": skill2, "name": "s2", "description": "d2", "content": "c2", "files": []any{}},
	})
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)

	tooMany := make([]string, decisionaction.MaxAgentSkillsTrimTargets+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf(`{"agent_id":"11111111-1111-4111-8111-%012d","skill_ids":[]}`, i+1)
	}

	for name, tc := range map[string]struct {
		manifest string
		wantHTTP int
		wantErr  string
	}{
		"empty manifest before http": {
			manifest: `[]`,
			wantHTTP: 0,
			wantErr:  "1 to 25",
		},
		"26 targets before http": {
			manifest: `[` + strings.Join(tooMany, ",") + `]`,
			wantHTTP: 0,
			wantErr:  "1 to 25",
		},
		"duplicate agent before http": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":[]},{"agent_id":"` + proposeAgentID + `","skill_ids":[]}]`,
			wantHTTP: 0,
			wantErr:  "duplicate",
		},
		"null skill_ids before http": {
			manifest: `[{"agent_id":"` + proposeAgentID + `"}]`,
			wantHTTP: 0,
			wantErr:  "skill_ids",
		},
		"unknown field before http": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":[],"extra":1}]`,
			wantHTTP: 0,
			wantErr:  "JSON array",
		},
		"unexpected positional target before http": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":[]}]`,
			wantHTTP: 0,
			wantErr:  "target id",
		},
		"adding unassigned skill rejected": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":["` + skill3 + `"]}]`,
			wantHTTP: 1,
			wantErr:  "not_subset_only",
		},
		"re-enabling disabled skill rejected": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":["` + skill1 + `","` + skill2 + `"]}]`,
			wantHTTP: 1,
			wantErr:  "not_subset_only",
		},
		"ineffective no-op trim rejected": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":["` + skill1 + `"]}]`,
			wantHTTP: 1,
			wantErr:  "not_subset_only",
		},
		"drifted base_sha256 rejected": {
			manifest: `[{"agent_id":"` + proposeAgentID + `","skill_ids":[],"base_sha256":"` + strings.Repeat("0", 64) + `"}]`,
			wantHTTP: 3,
			wantErr:  "precondition_drift",
		},
	} {
		t.Run(name, func(t *testing.T) {
			*seen = nil
			m := writeInput(t, tc.manifest)
			args := []string{"agent.skills_trim_batch"}
			if name == "unexpected positional target before http" {
				args = append(args, proposeAgentID)
			}
			_, err := propose(t, map[string]string{"file": m, "dry-run": "true"}, args...)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if len(*seen) != tc.wantHTTP {
				t.Fatalf("HTTP requests = %d (%v), want %d", len(*seen), *seen, tc.wantHTTP)
			}
		})
	}
}

// CHE-12636: turning the runaway umbrella to block says what stays off and
// what falls back to a default.
func TestRunawayBlockWarnings(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	t.Run("explicit off sub-modes are named as staying off", func(t *testing.T) {
		stored := map[string]json.RawMessage{
			"run_budget": raw(`{"mode":"off"}`),
			"run_guard":  raw(`{"mode":"off","stop_loss":{"mode":"off"}}`),
		}
		got := strings.Join(runawayBlockWarnings(stored, map[string]json.RawMessage{"run_guards": raw(`{"runaway":"block"}`)}), "\n")
		for _, want := range []string{"run_budget.mode", "run_guard.mode", "run_guard.stop_loss.mode", "stays off"} {
			if !strings.Contains(got, want) {
				t.Errorf("warnings %q lack %q", got, want)
			}
		}
	})
	t.Run("unset sub-modes warn that a default applies (off to block)", func(t *testing.T) {
		stored := map[string]json.RawMessage{"run_guards": raw(`{"runaway":"off"}`)}
		got := runawayBlockWarnings(stored, map[string]json.RawMessage{"run_guards": raw(`{"runaway":"block"}`)})
		if len(got) != 3 || !strings.Contains(got[0], "unset") {
			t.Fatalf("want three unset warnings, got %q", got)
		}
	})
	t.Run("no warning when runaway is not block or all sub-modes are set", func(t *testing.T) {
		if got := runawayBlockWarnings(nil, map[string]json.RawMessage{"run_guards": raw(`{"runaway":"warn"}`)}); got != nil {
			t.Fatalf("warn must not warn, got %q", got)
		}
		stored := map[string]json.RawMessage{
			"run_budget": raw(`{"mode":"block"}`),
			"run_guard":  raw(`{"mode":"warn","stop_loss":{"mode":"warn"}}`),
		}
		if got := runawayBlockWarnings(stored, map[string]json.RawMessage{"run_guards": raw(`{"runaway":"block"}`)}); got != nil {
			t.Fatalf("explicit non-off sub-modes must not warn, got %q", got)
		}
	})
}

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/agentpreset"
	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// capability_routing (CHE-7666): type -> author and reviewers, written only
// through the settings patch (a passkey card), never by a generic save.

func capabilityTable(author string, reviewers ...string) map[string]any {
	ids := make([]any, len(reviewers))
	for i, id := range reviewers {
		ids[i] = id
	}
	return map[string]any{"feat": map[string]any{"author": author, "reviewers": ids}}
}

func TestCapabilityRoutingSettingValidation(t *testing.T) {
	a, b := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	good, _ := json.Marshal(capabilityTable(a, b))
	if err := validateSettingsPatchValue(capabilityrouting.SettingsKey, good); err != nil {
		t.Fatalf("valid table refused: %v", err)
	}
	for name, table := range map[string]any{
		"not an object":   "feat",
		"empty table":     map[string]any{},
		"empty reviewers": capabilityTable(a),
		"author reviews":  capabilityTable(a, a),
		"bad uuid":        capabilityTable("sonnet", b),
	} {
		raw, _ := json.Marshal(table)
		if err := validateSettingsPatchValue(capabilityrouting.SettingsKey, raw); err == nil {
			t.Errorf("%s: invalid table accepted", name)
		}
	}
}

func TestSettingsPatchCapabilityRoutingNeedsWorkspaceAgents(t *testing.T) {
	author := createHandlerTestAgent(t, "cr author", []byte("[]"))
	reviewer := createHandlerTestAgent(t, "cr reviewer", []byte("[]"))
	ghost := "00000000-0000-4000-8000-000000000009"

	_, body := requestSettings(t, http.StatusBadRequest, map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, ghost)}, nil)
	mustContain(t, body, "invalid_params")
	mustContain(t, body, ghost)
	_, body = requestSettings(t, http.StatusBadRequest, map[string]any{capabilityrouting.SettingsKey: capabilityTable(ghost, reviewer)}, nil)
	mustContain(t, body, ghost)
	// A valid table is accepted at request time.
	requestSettings(t, http.StatusCreated, map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, reviewer)}, nil)
}

func TestCapabilityRoutingGenericSettingsSaveKeepsIt(t *testing.T) {
	// Real workspace agents: since CHE-12272 a generic save that names an
	// unknown or unroutable agent is refused (see
	// TestUpdateWorkspaceSettingsRefusesUnroutableCapabilityRouting); a save of
	// routable agents is still never applied.
	wsID := testWorkspaceID
	a := createHandlerTestAgent(t, "cr generic a", []byte("[]"))
	b := createHandlerTestAgent(t, "cr generic b", []byte("[]"))
	table := capabilityTable(a, b)
	stored, _ := json.Marshal(map[string]any{capabilityrouting.SettingsKey: table})
	setWorkspaceSettings(t, string(stored))

	// A generic save cannot replace, change or drop the table.
	for name, settings := range map[string]map[string]any{
		"replace": {capabilityrouting.SettingsKey: capabilityTable(b, a)},
		"null":    {capabilityrouting.SettingsKey: nil},
		"omit":    {"github_pr_sidebar_enabled": false},
	} {
		got := saveWorkspaceSettings(t, wsID, settings)
		have, _ := json.Marshal(got[capabilityrouting.SettingsKey])
		want, _ := json.Marshal(table)
		if string(have) != string(want) {
			t.Fatalf("%s: generic save left %s, want %s", name, have, want)
		}
	}
	// A generic save cannot set it on a workspace that has none.
	setWorkspaceSettings(t, `{}`)
	if got := saveWorkspaceSettings(t, wsID, map[string]any{capabilityrouting.SettingsKey: table}); got[capabilityrouting.SettingsKey] != nil {
		t.Fatalf("generic save set the table: %v", got)
	}
}

func TestAgentLabReadsTheRuntimeProviderAndModel(t *testing.T) {
	t.Setenv("MULTICA_VOTE_GATE_LABS", `{"codex/gpt-5.5":"openai","claude/claude-sonnet-5-5":"anthropic"}`)
	if got := presetLabs().Of("codex", "gpt-5.5"); got != "openai" {
		t.Fatalf("lab = %q, want openai", got)
	}
	var _ agentpreset.Labs = presetLabs()
}

// CHE-12272: a private or archived agent in a routing slot is skipped at
// resolve time, so the write is refused instead.
func TestSettingsPatchCapabilityRoutingRefusesUnroutableAgents(t *testing.T) {
	author := createHandlerTestAgent(t, "cr ok author", []byte("[]"))
	reviewer := createHandlerTestAgent(t, "cr ok reviewer", []byte("[]"))
	private := createHandlerTestAgent(t, "cr private reviewer", []byte("[]"))
	archived := createHandlerTestAgent(t, "cr archived author", []byte("[]"))
	dbfx.Exec(t, `UPDATE agent SET visibility = 'private' WHERE id = $1`, private)
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, archived)

	_, body := requestSettings(t, http.StatusBadRequest, map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, private)}, nil)
	mustContain(t, body, "invalid_params")
	mustContain(t, body, "capability_routing.feat.reviewers[0]")
	mustContain(t, body, private)
	mustContain(t, body, "cr private reviewer")
	mustContain(t, body, "visibility must be workspace")

	_, body = requestSettings(t, http.StatusBadRequest, map[string]any{capabilityrouting.SettingsKey: capabilityTable(private, reviewer)}, nil)
	mustContain(t, body, "capability_routing.feat.author")
	mustContain(t, body, private)

	_, body = requestSettings(t, http.StatusBadRequest, map[string]any{capabilityrouting.SettingsKey: capabilityTable(archived, reviewer)}, nil)
	mustContain(t, body, "archived")
	mustContain(t, body, archived)

	// Workspace agents still save.
	requestSettings(t, http.StatusCreated, map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, reviewer)}, nil)
}

func TestCapabilityRoutingIneligibleNamesTheFirstUnroutableSlot(t *testing.T) {
	ok, bad := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	cfg := capabilitytable(t, map[string]capabilityrouting.Entry{
		"feat": {Author: ok, Reviewers: []string{ok2(), bad}},
	})
	agents := map[string]db.Agent{ok: {Visibility: "workspace"}, ok2(): {Visibility: "workspace"}, bad: {Visibility: "private"}}
	field, id, reason := capabilityRoutingIneligible(cfg, func(id string) db.Agent { return agents[id] })
	if field != "capability_routing.feat.reviewers[1]" || id != bad || !strings.Contains(reason, "visibility must be workspace") {
		t.Fatalf("got %q %q %q", field, id, reason)
	}
	agents[bad] = db.Agent{Visibility: "workspace"}
	if field, _, _ := capabilityRoutingIneligible(cfg, func(id string) db.Agent { return agents[id] }); field != "" {
		t.Fatalf("routable table refused at %s", field)
	}
}

func ok2() string { return "33333333-3333-4333-8333-333333333333" }

func capabilitytable(t *testing.T, entries map[string]capabilityrouting.Entry) capabilityrouting.Config {
	t.Helper()
	return capabilityrouting.Config(entries)
}

// The owner cannot take a routed agent private; an unrouted agent can go
// private, and a routed agent can change anything else.
func TestUpdateAgentRefusesPrivateWhileRoutedByCapabilityRouting(t *testing.T) {
	routed := createHandlerTestAgent(t, "cr routed agent", []byte("[]"))
	other := createHandlerTestAgent(t, "cr other agent", []byte("[]"))
	free := createHandlerTestAgent(t, "cr free agent", []byte("[]"))
	stored, _ := json.Marshal(map[string]any{capabilityrouting.SettingsKey: capabilityTable(routed, other)})
	setWorkspaceSettings(t, string(stored))

	put := func(id string, body map[string]any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		testHandler.UpdateAgent(w, withURLParam(newRequest(http.MethodPut, "/api/agents/"+id, body), "id", id))
		return w
	}
	w := put(routed, map[string]any{"visibility": "private"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("private on routed author: %d %s", w.Code, w.Body.String())
	}
	mustContain(t, w.Body.String(), "capability_routing.feat.author")
	mustContain(t, w.Body.String(), "visibility must be workspace")
	w = put(other, map[string]any{"visibility": "private"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("private on routed reviewer: %d %s", w.Code, w.Body.String())
	}
	mustContain(t, w.Body.String(), "capability_routing.feat.reviewers")
	var visibility string
	dbfx.QueryRow(t, `SELECT visibility FROM agent WHERE id = $1`, routed).Scan(&visibility)
	if visibility != "workspace" {
		t.Fatalf("refused write changed visibility to %q", visibility)
	}
	if w = put(routed, map[string]any{"description": "still editable"}); w.Code != http.StatusOK {
		t.Fatalf("unrelated edit of a routed agent: %d %s", w.Code, w.Body.String())
	}
	if w = put(free, map[string]any{"visibility": "private"}); w.Code != http.StatusOK {
		t.Fatalf("private on an unrouted agent: %d %s", w.Code, w.Body.String())
	}
}

// CHE-12272 review: an ordinary settings save used to drop capability_routing
// without a word. It now refuses an unroutable agent with a 400 naming the
// slot, keeps the stored table, and does not trip on a client round-trip of a
// stored legacy table.
func TestUpdateWorkspaceSettingsRefusesUnroutableCapabilityRouting(t *testing.T) {
	author := createHandlerTestAgent(t, "cr save author", []byte("[]"))
	reviewer := createHandlerTestAgent(t, "cr save reviewer", []byte("[]"))
	private := createHandlerTestAgent(t, "cr save private", []byte("[]"))
	dbfx.Exec(t, `UPDATE agent SET visibility = 'private' WHERE id = $1`, private)
	setWorkspaceSettings(t, `{}`)

	save := func(settings map[string]any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		testHandler.UpdateWorkspace(w, withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, map[string]any{"settings": settings}), "id", testWorkspaceID))
		return w
	}
	w := save(map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, private)})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("private reviewer in an ordinary save: %d %s", w.Code, w.Body.String())
	}
	mustContain(t, w.Body.String(), "capability_routing.feat.reviewers[0]")
	mustContain(t, w.Body.String(), private)
	mustContain(t, w.Body.String(), "cr save private")
	mustContain(t, w.Body.String(), "visibility must be workspace")
	var stored string
	dbfx.QueryRow(t, `SELECT settings::text FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&stored)
	if strings.Contains(stored, capabilityrouting.SettingsKey) {
		t.Fatalf("refused save stored a table: %s", stored)
	}

	// A table of workspace agents is accepted (the governed key itself stays
	// patch-only, so the stored value is unchanged).
	if w = save(map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, reviewer)}); w.Code != http.StatusOK {
		t.Fatalf("routable table in an ordinary save: %d %s", w.Code, w.Body.String())
	}

	// A legacy stored table naming a now-private agent round-trips untouched.
	legacy, _ := json.Marshal(map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, private)})
	setWorkspaceSettings(t, string(legacy))
	if w = save(map[string]any{capabilityrouting.SettingsKey: capabilityTable(author, private), "context_note": "x"}); w.Code != http.StatusOK {
		t.Fatalf("round-trip of a stored legacy table: %d %s", w.Code, w.Body.String())
	}
}

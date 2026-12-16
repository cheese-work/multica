package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/capabilityrouting"
	"github.com/multica-ai/multica/server/internal/decisionaction"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// routing_rules: an ordered rule list that routes by project, label, title
// type or title pattern. This step stores and validates it; no reader exists.

func routingRule(id, author string, match map[string]any, reviewers ...string) map[string]any {
	ids := make([]any, len(reviewers))
	for i, reviewer := range reviewers {
		ids[i] = reviewer
	}
	return map[string]any{
		"id": id, "name": "Rule " + id, "enabled": true, "match": match,
		"action": map[string]any{"author": author, "reviewers": ids},
	}
}

// routingRulesFixture is a workspace with routable agents, a project and a
// label, and a foreign workspace's project and label.
type routingRulesFixture struct {
	author, reviewer, private, archived string
	project, label                      string
	foreignProject, foreignLabel        string
}

func newRoutingRulesFixture(t *testing.T) routingRulesFixture {
	t.Helper()
	f := routingRulesFixture{
		author:   createHandlerTestAgent(t, "rr author", []byte("[]")),
		reviewer: createHandlerTestAgent(t, "rr reviewer", []byte("[]")),
		private:  createHandlerTestAgent(t, "rr private", []byte("[]")),
		archived: createHandlerTestAgent(t, "rr archived", []byte("[]")),
	}
	dbfx.Exec(t, `UPDATE agent SET visibility = 'private' WHERE id = $1`, f.private)
	dbfx.Exec(t, `UPDATE agent SET archived_at = now() WHERE id = $1`, f.archived)
	dbfx.QueryRow(t, `INSERT INTO project (workspace_id, title) VALUES ($1, 'rr project') RETURNING id`, testWorkspaceID).Scan(&f.project)
	dbfx.Cleanup(t, `DELETE FROM project WHERE id = $1`, f.project)
	dbfx.QueryRow(t, `INSERT INTO issue_label (workspace_id, name, color) VALUES ($1, 'rr label', '#000') RETURNING id`, testWorkspaceID).Scan(&f.label)
	dbfx.Cleanup(t, `DELETE FROM issue_label WHERE id = $1`, f.label)
	foreign := foreignWorkspaceID(t)
	dbfx.QueryRow(t, `INSERT INTO project (workspace_id, title) VALUES ($1, 'rr foreign project') RETURNING id`, foreign).Scan(&f.foreignProject)
	dbfx.Cleanup(t, `DELETE FROM project WHERE id = $1`, f.foreignProject)
	dbfx.QueryRow(t, `INSERT INTO issue_label (workspace_id, name, color) VALUES ($1, 'rr foreign label', '#000') RETURNING id`, foreign).Scan(&f.foreignLabel)
	dbfx.Cleanup(t, `DELETE FROM issue_label WHERE id = $1`, f.foreignLabel)
	return f
}

func (f routingRulesFixture) valid() []any {
	return []any{routingRule("web-ui", f.author, map[string]any{"projects": []any{f.project}, "labels": []any{f.label}, "types": []any{"feat"}, "title_regex": "(?i)settings"}, f.reviewer)}
}

func storedRoutingRules(t *testing.T) string {
	t.Helper()
	return string(storedSettings(t)[routingRulesKey])
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCheckRoutingRulesValueNeedsWorkspaceAgentsProjectsAndLabels(t *testing.T) {
	f := newRoutingRulesFixture(t)
	ghost := "00000000-0000-4000-8000-000000000009"
	check := func(rules []any) error {
		return checkRoutingRulesValue(t.Context(), testHandler.Queries, parseUUID(testWorkspaceID), json.RawMessage(jsonOf(t, rules)))
	}
	if err := check(f.valid()); err != nil {
		t.Fatalf("valid rules refused: %v", err)
	}
	for name, tc := range map[string]struct {
		rules []any
		want  []string
	}{
		"private author":   {[]any{routingRule("a", f.private, map[string]any{"types": []any{"feat"}}, f.reviewer)}, []string{"routing_rules[0].action.author", f.private, "rr private", "visibility must be workspace"}},
		"private reviewer": {[]any{routingRule("a", f.author, map[string]any{"types": []any{"feat"}}, f.reviewer, f.private)}, []string{"routing_rules[0].action.reviewers[1]", f.private}},
		"archived author":  {[]any{routingRule("a", f.archived, map[string]any{"types": []any{"feat"}}, f.reviewer)}, []string{"routing_rules[0].action.author", "archived"}},
		"unknown agent":    {[]any{routingRule("a", f.author, map[string]any{"types": []any{"feat"}}, ghost)}, []string{ghost, "not an agent of this workspace"}},
		"foreign project":  {[]any{routingRule("a", f.author, map[string]any{"projects": []any{f.foreignProject}}, f.reviewer)}, []string{f.foreignProject, "not a project of this workspace"}},
		"unknown project":  {[]any{routingRule("a", f.author, map[string]any{"projects": []any{ghost}}, f.reviewer)}, []string{ghost, "project"}},
		"foreign label":    {[]any{routingRule("a", f.author, map[string]any{"labels": []any{f.foreignLabel}}, f.reviewer)}, []string{f.foreignLabel, "not a label of this workspace"}},
		"bad shape":        {[]any{routingRule("a", f.author, map[string]any{}, f.reviewer)}, []string{"invalid_params", "at least one"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := check(tc.rules)
			if err == nil {
				t.Fatal("invalid rules accepted")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
		})
	}
	if err := checkRoutingRulesValue(t.Context(), testHandler.Queries, parseUUID(testWorkspaceID), nil); err != nil {
		t.Fatalf("an absent value is a removal: %v", err)
	}
	if err := checkRoutingRulesValue(t.Context(), testHandler.Queries, parseUUID(testWorkspaceID), json.RawMessage(`null`)); err != nil {
		t.Fatalf("null is a removal: %v", err)
	}
}

func saveWorkspaceBody(t *testing.T, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	testHandler.UpdateWorkspace(w, withURLParam(newRequest(http.MethodPatch, "/api/workspaces/"+testWorkspaceID, body), "id", testWorkspaceID))
	return w
}

func TestGenericSettingsSaveGovernsRoutingRules(t *testing.T) {
	f := newRoutingRulesFixture(t)
	stored := f.valid()
	other := []any{routingRule("other", f.reviewer, map[string]any{"types": []any{"fix"}}, f.author)}
	setWorkspaceSettings(t, jsonOf(t, map[string]any{routingRulesKey: stored, "mermaid_orientation": "auto"}))
	want := storedRoutingRules(t)

	t.Run("absent keeps the stored value", func(t *testing.T) {
		w := saveWorkspaceBody(t, map[string]any{"settings": map[string]any{"mermaid_orientation": "author"}})
		if w.Code != http.StatusOK {
			t.Fatalf("save: %d %s", w.Code, w.Body.String())
		}
		if got := storedRoutingRules(t); got != want {
			t.Fatalf("stored = %s, want %s", got, want)
		}
	})
	t.Run("an equal value is a no-op", func(t *testing.T) {
		w := saveWorkspaceBody(t, map[string]any{"settings": map[string]any{routingRulesKey: stored, "mermaid_orientation": "auto"}})
		if w.Code != http.StatusOK {
			t.Fatalf("round trip: %d %s", w.Code, w.Body.String())
		}
		if got := storedRoutingRules(t); got != want {
			t.Fatalf("stored = %s, want %s", got, want)
		}
	})
	for name, value := range map[string]any{"different rules": other, "null": nil, "empty list": []any{}, "a string": "x"} {
		t.Run(name+" is refused", func(t *testing.T) {
			w := saveWorkspaceBody(t, map[string]any{"settings": map[string]any{routingRulesKey: value, "mermaid_orientation": "block"}})
			if w.Code != http.StatusBadRequest {
				t.Fatalf("save: %d %s", w.Code, w.Body.String())
			}
			var body map[string]string
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if body["code"] != "routing_rules_governed" {
				t.Fatalf("code = %q, body %s", body["code"], w.Body.String())
			}
			mustContain(t, body["error"], "workspace.settings.patch")
			mustContain(t, body["error"], "Settings routing rules editor")
			if got := storedRoutingRules(t); got != want {
				t.Fatalf("refused save changed the stored value to %s", got)
			}
			if got := storedSettings(t)["mermaid_orientation"]; string(got) != `"auto"` {
				t.Fatalf("refused save wrote another key: %s", got)
			}
		})
	}
	t.Run("a non-object body is refused while rules are stored", func(t *testing.T) {
		w := saveWorkspaceBody(t, map[string]any{"settings": "x"})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("save: %d %s", w.Code, w.Body.String())
		}
		if got := storedRoutingRules(t); got != want {
			t.Fatalf("stored = %s, want %s", got, want)
		}
	})
}

func TestGenericSettingsSaveCannotSetRoutingRules(t *testing.T) {
	f := newRoutingRulesFixture(t)
	setWorkspaceSettings(t, `{}`)
	w := saveWorkspaceBody(t, map[string]any{"settings": map[string]any{routingRulesKey: f.valid()}})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "routing_rules_governed") {
		t.Fatalf("set on a workspace without rules: %d %s", w.Code, w.Body.String())
	}
	if _, present := storedSettings(t)[routingRulesKey]; present {
		t.Fatal("refused save stored rules")
	}
	// null against an unset key is equal to the stored state: a no-op.
	if w = saveWorkspaceBody(t, map[string]any{"settings": map[string]any{routingRulesKey: nil}}); w.Code != http.StatusOK {
		t.Fatalf("null on an unset key: %d %s", w.Code, w.Body.String())
	}
	if _, present := storedSettings(t)[routingRulesKey]; present {
		t.Fatal("null stored a key")
	}
}

func TestWakeupsPauseSaveGovernsRoutingRules(t *testing.T) {
	f := newRoutingRulesFixture(t)
	stored := f.valid()
	other := []any{routingRule("other", f.reviewer, map[string]any{"types": []any{"fix"}}, f.author)}
	setWorkspaceSettings(t, jsonOf(t, map[string]any{routingRulesKey: stored}))
	want := storedRoutingRules(t)

	// A pause-only save starts from the stored settings and keeps the rules.
	w := saveWorkspaceBody(t, map[string]any{"wakeups_paused": true})
	if w.Code != http.StatusOK {
		t.Fatalf("pause: %d %s", w.Code, w.Body.String())
	}
	if got := storedRoutingRules(t); got != want {
		t.Fatalf("pause changed the rules to %s", got)
	}
	// A pause that carries a different value is refused whole.
	w = saveWorkspaceBody(t, map[string]any{"wakeups_paused": false, "settings": map[string]any{routingRulesKey: other}})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "routing_rules_governed") {
		t.Fatalf("resume with a different value: %d %s", w.Code, w.Body.String())
	}
	if got := storedRoutingRules(t); got != want {
		t.Fatalf("refused save changed the rules to %s", got)
	}
	if got := storedSettings(t)["wakeups_paused"]; string(got) != "true" {
		t.Fatalf("refused save changed the pause: %s", got)
	}
	// The same save with the equal value goes through and resumes.
	w = saveWorkspaceBody(t, map[string]any{"wakeups_paused": false, "settings": map[string]any{routingRulesKey: stored}})
	if w.Code != http.StatusOK {
		t.Fatalf("resume with an equal value: %d %s", w.Code, w.Body.String())
	}
	if got := storedRoutingRules(t); got != want {
		t.Fatalf("resume changed the rules to %s", got)
	}
}

func TestReconcileRoutingRulesUnit(t *testing.T) {
	rules := []any{map[string]any{"id": "a"}}
	incoming := map[string]any{"x": 1.0}
	if err := reconcileRoutingRules(map[string]any{routingRulesKey: rules}, incoming); err != nil || incoming[routingRulesKey] == nil {
		t.Fatalf("absent key: err %v, incoming %v", err, incoming)
	}
	incoming = map[string]any{routingRulesKey: []any{map[string]any{"id": "a"}}}
	if err := reconcileRoutingRules(map[string]any{routingRulesKey: rules}, incoming); err != nil {
		t.Fatalf("equal value refused: %v", err)
	}
	incoming = map[string]any{routingRulesKey: []any{map[string]any{"id": "b"}}}
	if err := reconcileRoutingRules(map[string]any{routingRulesKey: rules}, incoming); err == nil {
		t.Fatal("different value accepted")
	}
	incoming = map[string]any{}
	if err := reconcileRoutingRules(map[string]any{}, incoming); err != nil {
		t.Fatal(err)
	}
	if _, present := incoming[routingRulesKey]; present {
		t.Fatal("an unset key appeared")
	}
}

func TestSettingsPatchRoutingRulesAppliesAValidSet(t *testing.T) {
	f := newRoutingRulesFixture(t)
	patch := map[string]any{routingRulesKey: f.valid()}
	request, _ := requestSettings(t, http.StatusCreated, patch, nil)
	request.approveOwner(t, withVerifier(acceptingVerifier), http.StatusOK)

	var got, want []map[string]any
	if err := json.Unmarshal([]byte(storedRoutingRules(t)), &got); err != nil {
		t.Fatalf("stored rules: %v", err)
	}
	_ = json.Unmarshal([]byte(jsonOf(t, f.valid())), &want)
	if jsonOf(t, got) != jsonOf(t, want) {
		t.Fatalf("stored %s, want %s", jsonOf(t, got), jsonOf(t, want))
	}
	if live, after := liveSettingsDigest(t, routingRulesKey), patchDigest(t, patch); live != after {
		t.Fatalf("stored digest %s, want the agent's after_sha256 %s", live, after)
	}
	// capability_routing is never written by this path.
	if _, present := storedSettings(t)[capabilityrouting.SettingsKey]; present {
		t.Fatal("capability_routing appeared")
	}
}

func TestSettingsPatchRoutingRulesRefusedAtRead(t *testing.T) {
	f := newRoutingRulesFixture(t)
	ghost := "00000000-0000-4000-8000-000000000009"
	for name, tc := range map[string]struct {
		rules []any
		want  string
	}{
		"private agent":   {[]any{routingRule("a", f.author, map[string]any{"types": []any{"feat"}}, f.private)}, "visibility must be workspace"},
		"archived agent":  {[]any{routingRule("a", f.archived, map[string]any{"types": []any{"feat"}}, f.reviewer)}, "archived"},
		"unknown agent":   {[]any{routingRule("a", ghost, map[string]any{"types": []any{"feat"}}, f.reviewer)}, ghost},
		"foreign project": {[]any{routingRule("a", f.author, map[string]any{"projects": []any{f.foreignProject}}, f.reviewer)}, f.foreignProject},
		"foreign label":   {[]any{routingRule("a", f.author, map[string]any{"labels": []any{f.foreignLabel}}, f.reviewer)}, f.foreignLabel},
		"empty match":     {[]any{routingRule("a", f.author, map[string]any{}, f.reviewer)}, "at least one"},
		"bad regex":       {[]any{routingRule("a", f.author, map[string]any{"title_regex": `(a+)+\1`}, f.reviewer)}, "title_regex"},
		"author reviews":  {[]any{routingRule("a", f.author, map[string]any{"types": []any{"feat"}}, f.author)}, "cannot also be a reviewer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, body := requestSettings(t, http.StatusBadRequest, map[string]any{routingRulesKey: tc.rules}, nil)
			mustContain(t, body, "invalid_params")
			mustContain(t, body, tc.want)
		})
	}
}

func TestSettingsPatchRoutingRulesRefusedAtApply(t *testing.T) {
	f := newRoutingRulesFixture(t)
	request, _ := requestSettings(t, http.StatusCreated, map[string]any{routingRulesKey: f.valid()}, nil)
	// The agent leaves workspace visibility after the card was read.
	dbfx.Exec(t, `UPDATE agent SET visibility = 'private' WHERE id = $1`, f.reviewer)
	body := request.approveOwner(t, withVerifier(acceptingVerifier), http.StatusBadRequest)
	mustContain(t, body, "visibility must be workspace")
	if _, present := storedSettings(t)[routingRulesKey]; present {
		t.Fatal("a refused approval stored the rules")
	}
	request.action.assertUntouched(t)
}

func TestRoutingRulesIsOnTheCardAllowTable(t *testing.T) {
	if err := decisionaction.CheckConfigChange(decisionaction.SettingsField, []string{routingRulesKey}); err != nil {
		t.Fatalf("routing_rules refused on the allow table: %v", err)
	}
}

func TestUpdateAgentRefusesPrivateWhileRoutedByRoutingRules(t *testing.T) {
	f := newRoutingRulesFixture(t)
	free := createHandlerTestAgent(t, "rr free agent", []byte("[]"))
	setWorkspaceSettings(t, jsonOf(t, map[string]any{routingRulesKey: f.valid()}))

	put := func(id string, body map[string]any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		testHandler.UpdateAgent(w, withURLParam(newRequest(http.MethodPut, "/api/agents/"+id, body), "id", id))
		return w
	}
	w := put(f.author, map[string]any{"visibility": "private"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("private on a rule author: %d %s", w.Code, w.Body.String())
	}
	mustContain(t, w.Body.String(), "routing_rules[0].action.author")
	mustContain(t, w.Body.String(), "visibility must be workspace")
	w = put(f.reviewer, map[string]any{"visibility": "private"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("private on a rule reviewer: %d %s", w.Code, w.Body.String())
	}
	mustContain(t, w.Body.String(), "routing_rules[0].action.reviewers[0]")
	var visibility string
	dbfx.QueryRow(t, `SELECT visibility FROM agent WHERE id = $1`, f.author).Scan(&visibility)
	if visibility != "workspace" {
		t.Fatalf("refused write changed visibility to %q", visibility)
	}
	if w = put(f.author, map[string]any{"description": "still editable"}); w.Code != http.StatusOK {
		t.Fatalf("unrelated edit of a rule agent: %d %s", w.Code, w.Body.String())
	}
	if w = put(free, map[string]any{"visibility": "private"}); w.Code != http.StatusOK {
		t.Fatalf("private on an agent no rule names: %d %s", w.Code, w.Body.String())
	}
}

// applySettingsPatch is the second line of defence: it validates the rules
// itself, whatever the read step decided. The test calls it directly after a
// successful read and an eligibility change, so it does not depend on the
// approval path re-running the read.
func TestApplySettingsPatchRoutingRulesValidatesItself(t *testing.T) {
	f := newRoutingRulesFixture(t)
	setWorkspaceSettings(t, jsonOf(t, map[string]any{"mermaid_orientation": "auto"}))
	params := json.RawMessage(jsonOf(t, map[string]any{
		"workspace_id": testWorkspaceID,
		"settings":     map[string]any{routingRulesKey: f.valid()},
	}))
	ctx := t.Context()
	read, err := readSettingsPatch(ctx, testHandler.Queries, parseUUID(testWorkspaceID), params)
	if err != nil {
		t.Fatalf("read refused a valid patch: %v", err)
	}
	execution := decisionActionExecution{
		Queries: testHandler.Queries,
		Action:  db.DecisionAction{WorkspaceID: parseUUID(testWorkspaceID), Params: params},
	}
	before := storedSettings(t)

	// The reviewer turns private after the read and before the apply.
	dbfx.Exec(t, `UPDATE agent SET visibility = 'private' WHERE id = $1`, f.reviewer)
	err = applySettingsPatch(ctx, execution, read)
	if err == nil || !strings.Contains(err.Error(), "visibility must be workspace") || !strings.Contains(err.Error(), "routing_rules[0].action.reviewers[0]") {
		t.Fatalf("apply after the agent turned private: %v", err)
	}
	if after := storedSettings(t); jsonOf(t, after) != jsonOf(t, before) {
		t.Fatalf("a refused apply changed the settings: %v", after)
	}

	// A project removed after the read is refused the same way.
	dbfx.Exec(t, `UPDATE agent SET visibility = 'workspace' WHERE id = $1`, f.reviewer)
	dbfx.Exec(t, `DELETE FROM project WHERE id = $1`, f.project)
	err = applySettingsPatch(ctx, execution, read)
	if err == nil || !strings.Contains(err.Error(), "not a project of this workspace") {
		t.Fatalf("apply after the project was removed: %v", err)
	}
	if _, present := storedSettings(t)[routingRulesKey]; present {
		t.Fatal("a refused apply stored the rules")
	}
}

func TestApplySettingsPatchRoutingRulesStoresAValidSet(t *testing.T) {
	f := newRoutingRulesFixture(t)
	setWorkspaceSettings(t, `{}`)
	params := json.RawMessage(jsonOf(t, map[string]any{
		"workspace_id": testWorkspaceID,
		"settings":     map[string]any{routingRulesKey: f.valid()},
	}))
	read, err := readSettingsPatch(t.Context(), testHandler.Queries, parseUUID(testWorkspaceID), params)
	if err != nil {
		t.Fatal(err)
	}
	execution := decisionActionExecution{
		Queries: testHandler.Queries,
		Action:  db.DecisionAction{WorkspaceID: parseUUID(testWorkspaceID), Params: params},
	}
	if err := applySettingsPatch(t.Context(), execution, read); err != nil {
		t.Fatalf("apply refused a valid set: %v", err)
	}
	if got := storedRoutingRules(t); got == "" {
		t.Fatal("apply stored nothing")
	}
}

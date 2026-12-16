package capabilityrouting

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	projectID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	projectTo = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	labelID   = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	labelTwo  = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
)

func ruleJSON(id, match string) string {
	return `{"id":"` + id + `","name":"Rule ` + id + `","enabled":true,"match":` + match + `,"action":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"]}}`
}

func rulesJSON(rules ...string) string { return "[" + strings.Join(rules, ",") + "]" }

func TestParseRulesAcceptsAFullRule(t *testing.T) {
	raw := rulesJSON(ruleJSON("web-ui", `{"projects":["`+projectID+`"],"labels":["`+labelID+`"],"types":["feat","fix"],"title_regex":"(?i)settings"}`))
	rules, err := ParseRules([]byte(raw))
	if err != nil {
		t.Fatalf("valid rules refused: %v", err)
	}
	if len(rules) != 1 {
		t.Fatalf("got %d rules, want 1", len(rules))
	}
	got := rules[0]
	if got.ID != "web-ui" || !got.Enabled || got.Action.Author != authorID || got.Action.Reviewers[0] != reviewerID {
		t.Fatalf("rule = %+v", got)
	}
	if ids := rules.AgentIDs(); len(ids) != 2 || ids[0] != authorID || ids[1] != reviewerID {
		t.Fatalf("AgentIDs = %v", ids)
	}
	if ids := rules.ProjectIDs(); len(ids) != 1 || ids[0] != projectID {
		t.Fatalf("ProjectIDs = %v", ids)
	}
	if ids := rules.LabelIDs(); len(ids) != 1 || ids[0] != labelID {
		t.Fatalf("LabelIDs = %v", ids)
	}
}

func TestParseRulesCanonicalizesUUIDs(t *testing.T) {
	upper := strings.ToUpper(projectID)
	raw := rulesJSON(ruleJSON("a", `{"projects":["`+upper+`"]}`))
	rules, err := ParseRules([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if rules[0].Match.Projects[0] != projectID {
		t.Fatalf("project = %q, want canonical lowercase %q", rules[0].Match.Projects[0], projectID)
	}
}

func TestParseRulesRefuses(t *testing.T) {
	okMatch := `{"types":["feat"]}`
	long := func(n int) string { return strings.Repeat("a", n) }
	var fifty, fiftyOne []string
	for i := 0; i < 51; i++ {
		id := "r" + strings.Repeat("x", i%5) + string(rune('a'+i/26)) + string(rune('a'+i%26))
		rule := ruleJSON(id, okMatch)
		if i < 50 {
			fifty = append(fifty, rule)
		}
		fiftyOne = append(fiftyOne, rule)
	}
	if _, err := ParseRules([]byte(rulesJSON(fifty...))); err != nil {
		t.Fatalf("50 rules refused: %v", err)
	}
	withAction := func(action string) string {
		return rulesJSON(`{"id":"a","name":"A","enabled":true,"match":` + okMatch + `,"action":` + action + `}`)
	}
	for name, tc := range map[string]struct{ raw, want string }{
		"not an array":              {`{"id":"a"}`, "array"},
		"null":                      {`null`, "array"},
		"empty list":                {`[]`, "at least one"},
		"51 rules":                  {rulesJSON(fiftyOne...), "50"},
		"rule not an object":        {`["a"]`, "routing_rules[0]"},
		"unknown rule field":        {rulesJSON(strings.Replace(ruleJSON("a", okMatch), `"enabled"`, `"extra":1,"enabled"`, 1)), "extra"},
		"unknown match field":       {rulesJSON(ruleJSON("a", `{"types":["feat"],"repo_globs":["x"]}`)), "repo_globs"},
		"unknown action":            {withAction(`{"author":"` + authorID + `","reviewers":["` + reviewerID + `"],"x":1}`), "x"},
		"trailing data":             {rulesJSON(ruleJSON("a", okMatch)) + `[]`, "trailing"},
		"missing enabled":           {rulesJSON(strings.Replace(ruleJSON("a", okMatch), `"enabled":true,`, ``, 1)), "enabled"},
		"missing id":                {rulesJSON(strings.Replace(ruleJSON("a", okMatch), `"id":"a",`, ``, 1)), "id"},
		"id upper case":             {rulesJSON(ruleJSON("Web", okMatch)), "slug"},
		"id with space":             {rulesJSON(ruleJSON("a b", okMatch)), "slug"},
		"id leading dash":           {rulesJSON(ruleJSON("-a", okMatch)), "slug"},
		"id 65 characters":          {rulesJSON(ruleJSON(long(65), okMatch)), "64"},
		"duplicate id":              {rulesJSON(ruleJSON("a", okMatch), ruleJSON("a", `{"types":["fix"]}`)), "twice"},
		"empty name":                {rulesJSON(strings.Replace(ruleJSON("a", okMatch), `"name":"Rule a"`, `"name":""`, 1)), "name"},
		"name 101 characters":       {rulesJSON(strings.Replace(ruleJSON("a", okMatch), `"name":"Rule a"`, `"name":"`+long(101)+`"`, 1)), "100"},
		"empty match":               {rulesJSON(ruleJSON("a", `{}`)), "at least one"},
		"empty projects with types": {rulesJSON(ruleJSON("a", `{"projects":[],"types":["feat"]}`)), "projects must not be empty"},
		"empty labels with types":   {rulesJSON(ruleJSON("a", `{"labels":[],"types":["feat"]}`)), "labels must not be empty"},
		"empty types with project":  {rulesJSON(ruleJSON("a", `{"types":[],"projects":["`+projectID+`"]}`)), "types must not be empty"},
		"all arrays empty":          {rulesJSON(ruleJSON("a", `{"projects":[],"labels":[],"types":[]}`)), "must not be empty"},
		"null projects with types":  {rulesJSON(ruleJSON("a", `{"projects":null,"types":["feat"]}`)), "projects must be an array"},
		"null types":                {rulesJSON(ruleJSON("a", `{"types":null,"title_regex":"x"}`)), "types must be an array"},
		"null label item":           {rulesJSON(ruleJSON("a", `{"labels":[null]}`)), "labels[0]"},
		"projects not an array":     {rulesJSON(ruleJSON("a", `{"projects":"`+projectID+`"}`)), "projects must be an array"},
		"empty regex with types":    {rulesJSON(ruleJSON("a", `{"title_regex":"","types":["feat"]}`)), "title_regex must be a non-empty string"},
		"null regex with types":     {rulesJSON(ruleJSON("a", `{"title_regex":null,"types":["feat"]}`)), "title_regex must be a non-empty string"},
		"regex not a string":        {rulesJSON(ruleJSON("a", `{"title_regex":1}`)), "title_regex must be a non-empty string"},
		"project not a uuid":        {rulesJSON(ruleJSON("a", `{"projects":["web"]}`)), "projects"},
		"label not a uuid":          {rulesJSON(ruleJSON("a", `{"labels":["bug"]}`)), "labels"},
		"type upper case":           {rulesJSON(ruleJSON("a", `{"types":["Feat"]}`)), "types"},
		"type with space":           {rulesJSON(ruleJSON("a", `{"types":["my type"]}`)), "types"},
		"type with colon":           {rulesJSON(ruleJSON("a", `{"types":["feat:"]}`)), "types"},
		"type empty":                {rulesJSON(ruleJSON("a", `{"types":[""]}`)), "types"},
		"regex backreference":       {rulesJSON(ruleJSON("a", `{"title_regex":"(a+)+\\1"}`)), "title_regex"},
		"regex 257 chars":           {rulesJSON(ruleJSON("a", `{"title_regex":"`+long(257)+`"}`)), "256"},
		"author missing":            {withAction(`{"reviewers":["` + reviewerID + `"]}`), "author"},
		"author not a uuid":         {withAction(`{"author":"sonnet","reviewers":["` + reviewerID + `"]}`), "author"},
		"no reviewers":              {withAction(`{"author":"` + authorID + `","reviewers":[]}`), "reviewers"},
		"reviewers missing":         {withAction(`{"author":"` + authorID + `"}`), "reviewers"},
		"reviewer not a uuid":       {withAction(`{"author":"` + authorID + `","reviewers":["terra"]}`), "reviewers"},
		"author reviews":            {withAction(`{"author":"` + authorID + `","reviewers":["` + authorID + `"]}`), "author"},
		"duplicate reviewer":        {withAction(`{"author":"` + authorID + `","reviewers":["` + reviewerID + `","` + reviewerID + `"]}`), "twice"},
		"action missing":            {rulesJSON(`{"id":"a","name":"A","enabled":true,"match":` + okMatch + `}`), "action"},
		"match missing":             {rulesJSON(`{"id":"a","name":"A","enabled":true,"action":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"]}}`), "match"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRules([]byte(tc.raw))
			if err == nil {
				t.Fatalf("%.120s accepted", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestParseRulesKeepsOmittedConditionsValid(t *testing.T) {
	rules, err := ParseRules([]byte(rulesJSON(ruleJSON("a", `{"types":["feat"]}`), ruleJSON("b", `{"projects":["`+projectID+`"],"title_regex":"x"}`))))
	if err != nil {
		t.Fatalf("omitted conditions refused: %v", err)
	}
	// A rule with only types must match in any project; this is what an
	// explicitly empty projects array would have wrongly looked like.
	if _, _, ok := Match(rules[:1], Input{Title: "feat: y", ProjectID: projectTo}); !ok {
		t.Fatal("types-only rule did not match")
	}
}

func TestParseRulesAccepts256CharacterRegexAndLongestNames(t *testing.T) {
	raw := rulesJSON(strings.Replace(ruleJSON(strings.Repeat("a", 64), `{"title_regex":"`+strings.Repeat("a", 256)+`"}`), `"name":"Rule `+strings.Repeat("a", 64)+`"`, `"name":"`+strings.Repeat("n", 100)+`"`, 1))
	if _, err := ParseRules([]byte(raw)); err != nil {
		t.Fatalf("limit-sized rule refused: %v", err)
	}
}

func TestValidateRulesIsParseRules(t *testing.T) {
	if err := ValidateRules([]byte(`[]`)); err == nil {
		t.Fatal("empty list accepted")
	}
	if err := ValidateRules([]byte(rulesJSON(ruleJSON("a", `{"types":["feat"]}`)))); err != nil {
		t.Fatal(err)
	}
}

func mustRules(t *testing.T, rules ...string) Rules {
	t.Helper()
	parsed, err := ParseRules([]byte(rulesJSON(rules...)))
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestMatchFirstEnabledRuleWins(t *testing.T) {
	rules := mustRules(t,
		ruleJSON("first", `{"projects":["`+projectID+`"]}`),
		ruleJSON("second", `{"projects":["`+projectID+`"]}`),
	)
	rule, index, ok := Match(rules, Input{Title: "feat: x", ProjectID: projectID})
	if !ok || rule.ID != "first" || index != 0 {
		t.Fatalf("got %q %d %v, want first 0 true", rule.ID, index, ok)
	}
}

func TestMatchSkipsDisabledRules(t *testing.T) {
	rules := mustRules(t,
		strings.Replace(ruleJSON("off", `{"projects":["`+projectID+`"]}`), `"enabled":true`, `"enabled":false`, 1),
		ruleJSON("on", `{"projects":["`+projectID+`"]}`),
	)
	rule, index, ok := Match(rules, Input{Title: "x", ProjectID: projectID})
	if !ok || rule.ID != "on" || index != 1 {
		t.Fatalf("got %q %d %v, want on 1 true", rule.ID, index, ok)
	}
}

func TestMatchIsAndAcrossFieldsOrWithinAnArray(t *testing.T) {
	rules := mustRules(t, ruleJSON("r", `{"projects":["`+projectID+`","`+projectTo+`"],"labels":["`+labelID+`","`+labelTwo+`"],"types":["feat","fix"],"title_regex":"(?i)settings"}`))
	for name, tc := range map[string]struct {
		in   Input
		want bool
	}{
		"all fields, first of each":  {Input{"feat: Settings page", projectID, []string{labelID}}, true},
		"all fields, other of each":  {Input{"fix(ui): SETTINGS", projectTo, []string{"x", labelTwo}}, true},
		"project mismatch":           {Input{"feat: settings", "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", []string{labelID}}, false},
		"no project":                 {Input{"feat: settings", "", []string{labelID}}, false},
		"label mismatch":             {Input{"feat: settings", projectID, []string{"x"}}, false},
		"no labels":                  {Input{"feat: settings", projectID, nil}, false},
		"type mismatch":              {Input{"docs: settings", projectID, []string{labelID}}, false},
		"untyped title":              {Input{"settings", projectID, []string{labelID}}, false},
		"regex mismatch":             {Input{"feat: other", projectID, []string{labelID}}, false},
		"upper case ids are matched": {Input{"feat: settings", strings.ToUpper(projectID), []string{strings.ToUpper(labelID)}}, true},
		"type is case-insensitive":   {Input{"FEAT: settings", projectID, []string{labelID}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, ok := Match(rules, tc.in); ok != tc.want {
				t.Fatalf("Match = %v, want %v", ok, tc.want)
			}
		})
	}
}

func TestMatchSingleFieldRules(t *testing.T) {
	rules := mustRules(t,
		ruleJSON("by-type", `{"types":["docs"]}`),
		ruleJSON("by-regex", `{"title_regex":"^hotfix"}`),
	)
	if rule, _, ok := Match(rules, Input{Title: "docs(x): y"}); !ok || rule.ID != "by-type" {
		t.Fatalf("type rule: %q %v", rule.ID, ok)
	}
	if rule, idx, ok := Match(rules, Input{Title: "hotfix prod"}); !ok || rule.ID != "by-regex" || idx != 1 {
		t.Fatalf("regex rule: %q %d %v", rule.ID, idx, ok)
	}
	if _, _, ok := Match(rules, Input{Title: "feat: nothing"}); ok {
		t.Fatal("unrelated title matched")
	}
	if _, _, ok := Match(nil, Input{Title: "x"}); ok {
		t.Fatal("nil rules matched")
	}
}

func TestMatchWithAHandBuiltRuleCompilesItsRegex(t *testing.T) {
	rules := Rules{{ID: "a", Enabled: true, Match: RuleMatch{TitleRegex: "^fix"}}}
	if _, _, ok := Match(rules, Input{Title: "fix: y"}); !ok {
		t.Fatal("hand-built rule did not match")
	}
	bad := Rules{{ID: "a", Enabled: true, Match: RuleMatch{TitleRegex: "("}}}
	if _, _, ok := Match(bad, Input{Title: "fix: y"}); ok {
		t.Fatal("an invalid regex matched")
	}
}

func TestRulesFromSettingsIsLenient(t *testing.T) {
	good := ruleJSON("good", `{"types":["feat"]}`)
	bad := `{"id":"bad","name":"Bad","enabled":true,"match":{},"action":{"author":"x","reviewers":[]}}`
	var settings map[string]any
	if err := json.Unmarshal([]byte(`{"routing_rules":[`+bad+`,`+good+`]}`), &settings); err != nil {
		t.Fatal(err)
	}
	rules := RulesFromSettings(settings)
	if len(rules) != 1 || rules[0].ID != "good" {
		t.Fatalf("rules = %+v, want only the good rule", rules)
	}
	for name, s := range map[string]map[string]any{
		"nil":        nil,
		"absent":     {},
		"null":       {RulesKey: nil},
		"not a list": {RulesKey: "x"},
		"object":     {RulesKey: map[string]any{}},
	} {
		if got := RulesFromSettings(s); len(got) != 0 {
			t.Errorf("%s: got %v, want none", name, got)
		}
	}
}

func TestRulesKeyIsDistinctFromCapabilityRouting(t *testing.T) {
	if RulesKey != "routing_rules" || RulesKey == SettingsKey {
		t.Fatalf("RulesKey = %q", RulesKey)
	}
}

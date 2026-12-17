package capabilityrouting

import (
	"encoding/json"
	"strings"
	"testing"
)

const (
	authorID    = "11111111-1111-4111-8111-111111111111"
	reviewerID  = "22222222-2222-4222-8222-222222222222"
	reviewerTwo = "33333333-3333-4333-8333-333333333333"
)

func TestValidateAcceptsATypeToAuthorAndReviewers(t *testing.T) {
	raw := `{"feat":{"author":"` + authorID + `","reviewers":["` + reviewerID + `","` + reviewerTwo + `"]},"fix":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"]}}`
	if err := Validate([]byte(raw)); err != nil {
		t.Fatalf("valid table refused: %v", err)
	}
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg["feat"]; got.Author != authorID || len(got.Reviewers) != 2 || got.Reviewers[0] != reviewerID {
		t.Fatalf("feat = %+v", got)
	}
	if ids := cfg.AgentIDs(); len(ids) != 3 || ids[0] != authorID {
		t.Fatalf("AgentIDs = %v, want 3 sorted ids", ids)
	}
}

func TestValidateRefusesBadTables(t *testing.T) {
	for name, tc := range map[string]struct{ raw, want string }{
		"not an object":       {`"feat"`, "object"},
		"null":                {`null`, "object"},
		"empty table":         {`{}`, "at least one"},
		"entry not an object": {`{"feat":"x"}`, "feat"},
		"empty reviewers":     {`{"feat":{"author":"` + authorID + `","reviewers":[]}}`, "reviewers"},
		"missing reviewers":   {`{"feat":{"author":"` + authorID + `"}}`, "reviewers"},
		"missing author":      {`{"feat":{"reviewers":["` + reviewerID + `"]}}`, "author"},
		"author not a uuid":   {`{"feat":{"author":"sonnet","reviewers":["` + reviewerID + `"]}}`, "author"},
		"reviewer not a uuid": {`{"feat":{"author":"` + authorID + `","reviewers":["terra"]}}`, "reviewers"},
		"author reviews":      {`{"feat":{"author":"` + authorID + `","reviewers":["` + authorID + `"]}}`, "author"},
		"duplicate reviewer":  {`{"feat":{"author":"` + authorID + `","reviewers":["` + reviewerID + `","` + reviewerID + `"]}}`, "twice"},
		"unknown field":       {`{"feat":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"],"extra":1}}`, "extra"},
		"uppercase type":      {`{"Feat":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"]}}`, "lowercase"},
		"space in type":       {`{"my type":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"]}}`, "lowercase"},
	} {
		t.Run(name, func(t *testing.T) {
			err := Validate([]byte(tc.raw))
			if err == nil {
				t.Fatalf("%s accepted", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestParseCanonicalizesUUIDForms(t *testing.T) {
	undashed := strings.ReplaceAll(strings.ToUpper(authorID), "-", "")
	for name, raw := range map[string]string{
		"undashed author as reviewer":  `{"feat":{"author":"` + authorID + `","reviewers":["` + undashed + `"]}}`,
		"uppercase author as reviewer": `{"feat":{"author":"` + authorID + `","reviewers":["` + strings.ToUpper(authorID) + `"]}}`,
		"dashed and undashed twice":    `{"feat":{"author":"` + authorID + `","reviewers":["` + reviewerID + `","` + strings.ReplaceAll(reviewerID, "-", "") + `"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(raw)); err == nil {
				t.Fatalf("%s accepted", raw)
			}
		})
	}
	cfg, err := Parse([]byte(`{"feat":{"author":"` + undashed + `","reviewers":["` + strings.ReplaceAll(reviewerID, "-", "") + `"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg["feat"]; got.Author != authorID || got.Reviewers[0] != reviewerID {
		t.Fatalf("ids not canonical: %+v", got)
	}
}

func TestFromSettingsReadsLeniently(t *testing.T) {
	settings := map[string]any{SettingsKey: map[string]any{
		"feat": map[string]any{"author": authorID, "reviewers": []any{reviewerID}},
		"bad":  "skipped",
	}}
	cfg := FromSettings(settings)
	if len(cfg) != 1 || cfg["feat"].Author != authorID {
		t.Fatalf("cfg = %+v, want only feat", cfg)
	}
	for _, empty := range []map[string]any{nil, {}, {SettingsKey: "x"}, {SettingsKey: nil}} {
		if got := FromSettings(empty); len(got) != 0 {
			t.Fatalf("FromSettings(%v) = %+v, want empty", empty, got)
		}
	}
}

// CHE-9318: a type the table does not list, or no type, takes the default entry.
func TestConfigForFallsBackToTheDefaultEntry(t *testing.T) {
	cfg := Config{"feat": {Author: "a"}, DefaultKey: {Author: "d"}}
	for typ, want := range map[string]string{"feat": "a", "task": "d", "": "d"} {
		if got, ok := cfg.For(typ); !ok || got.Author != want {
			t.Errorf("For(%q) = %q, %v; want %q", typ, got.Author, ok, want)
		}
	}
	if _, ok := (Config{"feat": {Author: "a"}}).For("task"); ok {
		t.Error("For(task) with no default entry routed")
	}
}

const capAuthor = "44444444-4444-4444-8444-444444444444"

func TestParseAcceptsCapabilityAuthors(t *testing.T) {
	raw := `{"default":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"],"capability_authors":{"needs:postgres":"` + capAuthor + `","host:gpubox":"` + capAuthor + `"}}}`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg["default"].CapabilityAuthors["needs:postgres"]; got != capAuthor {
		t.Fatalf("needs:postgres author = %q", got)
	}
	if ids := cfg.AgentIDs(); !slicesContains(ids, capAuthor) {
		t.Fatalf("AgentIDs %v omits the capability author", ids)
	}
	if got := FromSettingsFor(t, raw)["default"].CapabilityAuthors["host:gpubox"]; got != capAuthor {
		t.Fatalf("lenient reader lost capability_authors: %q", got)
	}
}

func TestParseRefusesBadCapabilityAuthors(t *testing.T) {
	base := func(caps string) string {
		return `{"default":{"author":"` + authorID + `","reviewers":["` + reviewerID + `"],"capability_authors":` + caps + `}}`
	}
	for name, tc := range map[string]struct{ raw, want string }{
		"key without a known prefix": {base(`{"postgres":"` + capAuthor + `"}`), "needs:"},
		"uppercase key":              {base(`{"needs:Postgres":"` + capAuthor + `"}`), "lowercase"},
		"empty capability":           {base(`{"needs:":"` + capAuthor + `"}`), "needs:"},
		"not a uuid":                 {base(`{"needs:postgres":"gpubox"}`), "agent id"},
		"capability author reviews":  {base(`{"needs:postgres":"` + reviewerID + `"}`), "reviewer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want mention of %q", err, tc.want)
			}
		})
	}
}

func TestNeedsFromLabels(t *testing.T) {
	got := NeedsFromLabels([]string{"Needs:Docker", "bug", "host:gpubox", "needs:postgres", "needs:docker", "needs:"})
	want := []string{"host:gpubox", "needs:docker", "needs:postgres"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("NeedsFromLabels = %v, want %v", got, want)
	}
	if got := NeedsFromLabels([]string{"bug"}); len(got) != 0 {
		t.Fatalf("no capability labels must give none, got %v", got)
	}
}

func TestAuthorForCapabilities(t *testing.T) {
	e := Entry{Author: authorID, Reviewers: []string{reviewerID}, CapabilityAuthors: map[string]string{
		"needs:postgres": capAuthor, "needs:docker": capAuthor, "host:other": reviewerTwo,
	}}
	if id, err := e.AuthorFor(nil); err != nil || id != authorID {
		t.Fatalf("no needs: got %q, %v; want the default author (zero-config unchanged)", id, err)
	}
	if id, err := e.AuthorFor([]string{"needs:docker", "needs:postgres"}); err != nil || id != capAuthor {
		t.Fatalf("both mapped to one agent: got %q, %v", id, err)
	}
	_, err := e.AuthorFor([]string{"needs:gpu"})
	if err == nil || !strings.Contains(err.Error(), "no eligible runtime for capability needs:gpu") {
		t.Fatalf("unmapped capability must fail closed with a reason, got %v", err)
	}
	_, err = e.AuthorFor([]string{"needs:postgres", "host:other"})
	if err == nil || !strings.Contains(err.Error(), "no eligible runtime for capabilities") {
		t.Fatalf("capabilities split across agents must fail closed, got %v", err)
	}
	bare := Entry{Author: authorID, Reviewers: []string{reviewerID}}
	if _, err := bare.AuthorFor([]string{"needs:postgres"}); err == nil {
		t.Fatal("an entry with no capability_authors must fail closed when the issue needs one")
	}
}

func slicesContains(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

func FromSettingsFor(t *testing.T, raw string) Config {
	t.Helper()
	var table map[string]any
	if err := json.Unmarshal([]byte(raw), &table); err != nil {
		t.Fatal(err)
	}
	return FromSettings(map[string]any{SettingsKey: table})
}

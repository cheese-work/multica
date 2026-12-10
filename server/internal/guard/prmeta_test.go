package guard

import (
	"strings"
	"testing"
)

func TestChangelogProblems(t *testing.T) {
	long := strings.Repeat("a", 141)
	cases := []struct {
		name, title, body, head string
		files                   []string
		want                    string // substring of the one problem; "" means none
	}{
		{"feat without line", "feat(x): add y", "no line here", "", nil, "needs a Changelog line"},
		{"fix with sentence", "fix(x): y", "Changelog: Fixes the crash on save.", "", nil, ""},
		{"scoped override line", "chore: y", "Changelog(fix): Fixes it.", "", nil, ""},
		{"chore without line passes", "chore: y", "", "", nil, ""},
		{"placeholder", "feat: y", "Changelog: <sentence>", "", nil, "placeholder"},
		{"issue id", "feat: y", "Changelog: Fixes CHE-123 for users.", "", nil, "issue id"},
		{"credential", "feat: y", "Changelog: token ghp_abcdefghijklmnop leaked", "", nil, "credential"},
		{"over limit", "feat: y", "Changelog: " + long, "", nil, "141 characters"},
		{"exactly the cap passes", "feat: y", "Changelog: " + strings.Repeat("a", 140), "", nil, ""},
		{"none on internal files", "feat: y", "Changelog: none", "", []string{"scripts/a.mjs", "docs/b.md"}, ""},
		{"none on user-facing files", "fix: y", "Changelog: none", "", []string{"server/a.go", "docs/b.md"}, "user-facing"},
		{"none with unknown files passes", "fix: y", "Changelog: none", "", nil, ""},
		{"line inside a fence is ignored", "feat: y", "```\nChangelog: Hidden.\n```", "", nil, "needs a Changelog line"},
		{"line inside a comment is ignored", "feat: y", "<!-- Changelog: Hidden. -->", "", nil, "needs a Changelog line"},
		{"upstream-sync head passes", "feat: y", "", "upstream-sync/x", nil, ""},
		{"body-only edit judges a present line", "", "Changelog: " + long, "", nil, "141 characters"},
		{"body-only edit with no line passes", "", "text", "", nil, ""},
		{"invisible chars are stripped", "feat: y", "Changelog: \u200b\u200c  ", "", nil, "needs a Changelog line"},
	}
	for _, c := range cases {
		got := ChangelogProblems(c.title, c.body, c.head, c.files)
		if c.want == "" {
			if len(got) != 0 {
				t.Errorf("%s: want no problem, got %v", c.name, got)
			}
			continue
		}
		if len(got) != 1 || !strings.Contains(got[0], c.want) {
			t.Errorf("%s: want one problem containing %q, got %v", c.name, c.want, got)
		}
	}
}

func TestRepoRulesProblems(t *testing.T) {
	raw := []byte("version: 1\ntitle:\n  require: [\"(CHE-\"]\ntrailer: \"Refs:\"\n")
	got, err := RepoRulesProblems(raw, "feat: x [squash]", "body")
	if err != nil || len(got) != 2 {
		t.Fatalf("want two problems, got %v, %v", got, err)
	}
	got, err = RepoRulesProblems(raw, "feat: x (CHE-1) [squash]", "Refs: CHE-1")
	if err != nil || len(got) != 0 {
		t.Fatalf("want none, got %v, %v", got, err)
	}
	if _, err := RepoRulesProblems([]byte("version: 99\n"), "t", "b"); err == nil {
		t.Fatal("a malformed rules file must be an error")
	}
}

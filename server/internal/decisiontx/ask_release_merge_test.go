package decisiontx

import "testing"

func TestReleaseIntegrationMergeBranch(test *testing.T) {
	for _, tc := range []struct {
		name  string
		texts []string
		want  string
	}{
		{"incident wording", []string{"Should PR #30 (release/1.0.5 to main) be merged to main now?"}, "release/1.0.5"},
		{"merge into default branch", []string{"Merge release/2.1.0 into the default branch?"}, "release/2.1.0"},
		{"vietnamese wording", []string{"Có merge PR release/1.0.5 vào main không?"}, "release/1.0.5"},
		{"branch in one field, verb in another", []string{"Merge now?", "PR from release/1.0.5 to master"}, "release/1.0.5"},
		{"trailing punctuation is not part of the branch", []string{"Merge `release/1.0.5`, then main?"}, "release/1.0.5"},
		{"no merge verb", []string{"Deploy release/1.0.5 to main hosts?"}, ""},
		{"no release branch", []string{"Should PR #30 (feature/x to main) be merged to main now?"}, ""},
		{"no default branch", []string{"Merge release/1.0.5 into release/1.0.6?"}, ""},
		{"main inside a word", []string{"Merge release/1.0.5 into maintenance?"}, ""},
		{"empty", nil, ""},
	} {
		test.Run(tc.name, func(test *testing.T) {
			if got := ReleaseIntegrationMergeBranch(tc.texts...); got != tc.want {
				test.Fatalf("ReleaseIntegrationMergeBranch(%q) = %q, want %q", tc.texts, got, tc.want)
			}
		})
	}
}

func TestAskReleaseIntegrationMergeBranchReadsProse(test *testing.T) {
	ask := Ask{Decision: "Merge now?", Options: []AskOption{{Label: "Merge release/1.0.5 to main"}, {Label: "Wait"}}}
	if got := ask.ReleaseIntegrationMergeBranch(); got != "release/1.0.5" {
		test.Fatalf("got %q", got)
	}
	if got := (Ask{Decision: "Publish the app?"}).ReleaseIntegrationMergeBranch(); got != "" {
		test.Fatalf("got %q", got)
	}
}

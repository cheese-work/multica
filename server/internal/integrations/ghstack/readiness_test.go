package ghstack

import (
	"fmt"
	"testing"
)

func TestReadiness(t *testing.T) {
	green := Health{ChecksOK: true}
	tests := []struct {
		name   string
		f      Facts
		health map[int]Health
		want   string // "" = ready
	}{
		{"base is default", Facts{N: 1, Default: "main", PRs: []PR{o(1, "b1", "main")}}, nil, ""},
		{"linear chain all green", Facts{N: 3, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1"), o(3, "b3", "b2")}},
			map[int]Health{1: green, 2: green}, ""},
		{"linear chain: bottom conflicting", Facts{N: 3, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1"), o(3, "b3", "b2")}},
			map[int]Health{1: {Conflicting: true, ChecksOK: true}, 2: green}, "ancestor #1 is CONFLICTING"},
		{"names the bottom-most unhealthy ancestor", Facts{N: 3, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1"), o(3, "b3", "b2")}},
			map[int]Health{1: {Conflicting: true, ChecksOK: true}, 2: {Conflicting: true, ChecksOK: true}}, "ancestor #1 is CONFLICTING"},
		{"middle ancestor red checks", Facts{N: 3, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1"), o(3, "b3", "b2")}},
			map[int]Health{1: green, 2: {ChecksWhy: "build is failure"}}, "ancestor #2 checks are not green (build is failure)"},
		{"unknown mergeability fails closed", Facts{N: 2, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1")}},
			map[int]Health{1: {ChecksOK: true, Unknown: true}}, "ancestor #1 mergeability is unknown"},
		{"unknown health is unhealthy (fail closed)", Facts{N: 2, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1")}},
			nil, "ancestor #1 health is unknown"},
		{"branching tree: sibling of N does not matter", Facts{N: 3, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1"), o(3, "b3", "b1"), with(o(4, "b4", "b1"), Open, false)}},
			map[int]Health{1: green}, ""},
		{"unlinked dependent PR (no native stack) is still walked", Facts{N: 2, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b2", "b1")}, Stacks: nil},
			map[int]Health{1: {Conflicting: true}}, "ancestor #1 is CONFLICTING"},
		{"closed ancestor", Facts{N: 2, Default: "main", PRs: []PR{with(o(1, "b1", "main"), Closed, false), o(2, "b2", "b1")}}, nil, "ancestor #1 is CLOSED"},
		{"merged ancestor: retarget", Facts{N: 2, Default: "main", PRs: []PR{with(o(1, "b1", "main"), Merged, false), o(2, "b2", "b1")}}, nil, "ancestor #1 is MERGED; retarget this PR"},
		{"base has no PR", Facts{N: 1, Default: "main", PRs: []PR{o(1, "b1", "release")}}, nil, "base branch release has no open PR"},
		{"ambiguous base", Facts{N: 3, Default: "main", PRs: []PR{o(1, "b1", "main"), o(2, "b1", "main"), o(3, "b3", "b1")}}, nil, "base branch b1 has several open PRs"},
		{"cycle", Facts{N: 1, Default: "main", PRs: []PR{o(1, "a", "b"), o(2, "b", "a")}}, map[int]Health{2: green}, "base chain loops back on itself"},
		{"N missing", Facts{N: 9, Default: "main"}, nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Readiness(tc.f, tc.health).Line(); got != tc.want {
				t.Fatalf("Line() = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("deep chain is walked in full", func(t *testing.T) {
		prs := []PR{o(1, "b1", "main")}
		health := map[int]Health{}
		for i := 2; i <= 15; i++ {
			prs = append(prs, o(i, fmt.Sprintf("b%d", i), fmt.Sprintf("b%d", i-1)))
			health[i-1] = green
		}
		health[1] = Health{Conflicting: true}
		got := Readiness(Facts{N: 15, Default: "main", PRs: prs}, health)
		if got.Ancestor != 1 {
			t.Fatalf("blocker = %+v, want ancestor 1", got)
		}
	})
}

func TestRequiredCheckProblems(t *testing.T) {
	ok := CheckResult{Name: "build", Done: true, Conclusion: "success"}
	tests := []struct {
		name     string
		required []string
		results  []CheckResult
		want     []string
	}{
		{"none required", nil, nil, nil},
		{"required success", []string{"build"}, []CheckResult{ok}, nil},
		{"phantom green: required never ran, other checks green", []string{"build", "lint", "test"},
			[]CheckResult{{Name: "pull_request_target/a", Done: true, Conclusion: "success"}, {Name: "b", Done: true, Conclusion: "success"}},
			[]string{"required check build has no success on the head (not run)", "required check lint has no success on the head (not run)", "required check test has no success on the head (not run)"}},
		{"skipped does not satisfy", []string{"build"}, []CheckResult{{Name: "build", Done: true, Conclusion: "skipped"}},
			[]string{"required check build has no success on the head (skipped)"}},
		{"neutral does not satisfy", []string{"build"}, []CheckResult{{Name: "build", Done: true, Conclusion: "neutral"}},
			[]string{"required check build has no success on the head (neutral)"}},
		{"pending does not satisfy", []string{"build"}, []CheckResult{{Name: "build"}},
			[]string{"required check build has no success on the head (not completed)"}},
		{"failure does not satisfy", []string{"build"}, []CheckResult{{Name: "build", Done: true, Conclusion: "failure"}},
			[]string{"required check build has no success on the head (failure)"}},
		{"a success among reruns satisfies", []string{"build"}, []CheckResult{{Name: "build", Done: true, Conclusion: "failure"}, ok}, nil},
		{"duplicates in required list reported once", []string{"build", "build"}, nil,
			[]string{"required check build has no success on the head (not run)"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RequiredCheckProblems(tc.required, tc.results)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

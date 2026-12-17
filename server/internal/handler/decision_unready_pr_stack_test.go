package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// fakeGH serves the GitHub reads probeLivePR makes. Routes are matched by
// path suffix; the query string is ignored except for the head filter.
type fakeGH struct {
	routes map[string]string // path suffix -> JSON body
	heads  map[string]string // pulls?head=o:<branch> -> JSON list
}

func (f fakeGH) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls") {
			head := strings.TrimPrefix(r.URL.Query().Get("head"), "o:")
			if body, ok := f.heads[head]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
			_, _ = w.Write([]byte(`[]`))
			return
		}
		for suffix, body := range f.routes {
			if strings.HasSuffix(r.URL.Path, suffix) {
				_, _ = w.Write([]byte(body))
				return
			}
		}
		http.NotFound(w, r)
	})
}

func runs(names map[string]string) string { // name -> conclusion
	var parts []string
	for n, c := range names {
		parts = append(parts, fmt.Sprintf(`{"name":%q,"status":"completed","conclusion":%q}`, n, c))
	}
	return fmt.Sprintf(`{"total_count":%d,"check_runs":[%s]}`, len(parts), strings.Join(parts, ","))
}

const noStatus = `{"state":"pending","total_count":0,"statuses":[]}`
const rulesetRequires = `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"build"},{"context":"lint"}]}}]`

func probe(t *testing.T, f fakeGH, pr db.GithubPullRequest) livePRState {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	pr.RepoOwner, pr.RepoName = "o", "r"
	live, err := probeLivePR(context.Background(), srv.Client(), "t", srv.URL, pr)
	if err != nil {
		t.Fatal(err)
	}
	return live
}

// Phantom green (CHE-12559): a PR on a non-default base with 0 core CI runs
// and 6 pull_request_target checks green is not green.
func TestProbeLivePRPhantomGreen(t *testing.T) {
	pull := `{"state":"open","head":{"sha":"abc","ref":"b2"},"base":{"ref":"b1"}}`
	six := map[string]string{"pr-target-1": "success", "pr-target-2": "success", "pr-target-3": "success", "pr-target-4": "success", "pr-target-5": "success", "pr-target-6": "success"}
	f := fakeGH{routes: map[string]string{
		"/pulls/5":                pull,
		"/commits/abc/check-runs": runs(six),
		"/commits/abc/status":     noStatus,
		"/rules/branches/main":    rulesetRequires,
		"/rules/branches/b1":      `[]`,
		"/branches/main/protection/required_status_checks": `{"contexts":["test"],"checks":[]}`,
		"/repos/o/r": `{"default_branch":"main"}`,
	}, heads: map[string]string{
		"b1": `[{"number":3,"state":"open","merged_at":null,"head":{"sha":"h3","ref":"b1"},"base":{"ref":"main"}}]`,
	}}
	// ancestor #3 is healthy so only the missing required checks block
	f.routes["/pulls/3"] = `{"state":"open","mergeable_state":"clean","head":{"sha":"h3","ref":"b1"},"base":{"ref":"main"}}`
	f.routes["/commits/h3/check-runs"] = runs(map[string]string{"build": "success", "lint": "success", "test": "success"})
	f.routes["/commits/h3/status"] = noStatus
	live := probe(t, f, db.GithubPullRequest{PrNumber: 5})
	if live.ChecksOK {
		t.Fatalf("phantom green passed: %+v", live)
	}
	for _, want := range []string{"required check build", "required check lint", "required check test"} {
		if !strings.Contains(live.Checks, want) {
			t.Errorf("Checks = %q, missing %q", live.Checks, want)
		}
	}
	if live.StackBlocker != "" {
		t.Errorf("StackBlocker = %q, want none", live.StackBlocker)
	}
}

func TestProbeLivePRSkippedRequiredCheckIsNotGreen(t *testing.T) {
	f := fakeGH{routes: map[string]string{
		"/pulls/5":                `{"state":"open","head":{"sha":"abc","ref":"b2"},"base":{"ref":"main"}}`,
		"/commits/abc/check-runs": runs(map[string]string{"build": "skipped", "lint": "success"}),
		"/commits/abc/status":     noStatus,
		"/rules/branches/main":    rulesetRequires,
		"/branches/main/protection/required_status_checks": `{"contexts":[],"checks":[]}`,
		"/repos/o/r": `{"default_branch":"main"}`,
	}}
	live := probe(t, f, db.GithubPullRequest{PrNumber: 5})
	if live.ChecksOK || !strings.Contains(live.Checks, "required check build has no success on the head (skipped)") {
		t.Fatalf("live = %+v", live)
	}
}

func TestProbeLivePRRulesetOnlyRequiredChecksMet(t *testing.T) {
	f := fakeGH{routes: map[string]string{
		"/pulls/5":                `{"state":"open","head":{"sha":"abc","ref":"b2"},"base":{"ref":"main"}}`,
		"/commits/abc/check-runs": runs(map[string]string{"build": "success", "lint": "success"}),
		"/commits/abc/status":     noStatus,
		"/rules/branches/main":    rulesetRequires,
		"/repos/o/r":              `{"default_branch":"main"}`,
	}}
	if live := probe(t, f, db.GithubPullRequest{PrNumber: 5}); !live.ChecksOK {
		t.Fatalf("live = %+v", live)
	}
}

func TestProbeLivePRStackBlocker(t *testing.T) {
	green := runs(map[string]string{"build": "success"})
	mk := func(mergeable string) fakeGH {
		return fakeGH{routes: map[string]string{
			"/pulls/5":                `{"state":"open","head":{"sha":"abc","ref":"b3"},"base":{"ref":"b2"}}`,
			"/commits/abc/check-runs": green,
			"/commits/abc/status":     noStatus,
			"/repos/o/r":              `{"default_branch":"main"}`,
			"/pulls/2":                `{"state":"open","mergeable_state":"clean","head":{"sha":"h2","ref":"b2"},"base":{"ref":"b1"}}`,
			"/pulls/1":                `{"state":"open","mergeable_state":"` + mergeable + `","head":{"sha":"h1","ref":"b1"},"base":{"ref":"main"}}`,
			"/commits/h1/check-runs":  green, "/commits/h1/status": noStatus,
			"/commits/h2/check-runs": green, "/commits/h2/status": noStatus,
		}, heads: map[string]string{
			"b2": `[{"number":2,"state":"open","merged_at":null,"head":{"sha":"h2","ref":"b2"},"base":{"ref":"b1"}}]`,
			"b1": `[{"number":1,"state":"open","merged_at":null,"head":{"sha":"h1","ref":"b1"},"base":{"ref":"main"}}]`,
		}}
	}
	t.Run("bottom conflicting is named", func(t *testing.T) {
		live := probe(t, mk("dirty"), db.GithubPullRequest{PrNumber: 5})
		if live.StackBlocker != "ancestor #1 is CONFLICTING" {
			t.Fatalf("StackBlocker = %q", live.StackBlocker)
		}
	})
	t.Run("healthy chain passes", func(t *testing.T) {
		live := probe(t, mk("clean"), db.GithubPullRequest{PrNumber: 5})
		if live.StackBlocker != "" || !live.ChecksOK {
			t.Fatalf("live = %+v", live)
		}
	})
	t.Run("unlinked: base has no PR", func(t *testing.T) {
		f := mk("clean")
		f.heads = map[string]string{}
		live := probe(t, f, db.GithubPullRequest{PrNumber: 5})
		if live.StackBlocker != "base branch b2 has no open PR" {
			t.Fatalf("StackBlocker = %q", live.StackBlocker)
		}
	})
}

// An ancestor owes the default branch's required checks on its own head too:
// six unrelated successes and no core CI on the ancestor block the child.
func TestProbeLivePRAncestorPhantomGreen(t *testing.T) {
	green := runs(map[string]string{"build": "success", "lint": "success", "test": "success"})
	six := map[string]string{"pr-target-1": "success", "pr-target-2": "success", "pr-target-3": "success", "pr-target-4": "success", "pr-target-5": "success", "pr-target-6": "success"}
	f := fakeGH{routes: map[string]string{
		"/pulls/5":                `{"state":"open","head":{"sha":"abc","ref":"b2"},"base":{"ref":"b1"}}`,
		"/commits/abc/check-runs": green,
		"/commits/abc/status":     noStatus,
		"/rules/branches/main":    rulesetRequires,
		"/rules/branches/b1":      `[]`,
		"/branches/main/protection/required_status_checks": `{"contexts":["test"],"checks":[]}`,
		"/repos/o/r":             `{"default_branch":"main"}`,
		"/pulls/3":               `{"state":"open","mergeable_state":"clean","head":{"sha":"h3","ref":"b1"},"base":{"ref":"main"}}`,
		"/commits/h3/check-runs": runs(six),
		"/commits/h3/status":     noStatus,
	}, heads: map[string]string{
		"b1": `[{"number":3,"state":"open","merged_at":null,"head":{"sha":"h3","ref":"b1"},"base":{"ref":"main"}}]`,
	}}
	live := probe(t, f, db.GithubPullRequest{PrNumber: 5})
	if !strings.HasPrefix(live.StackBlocker, "ancestor #3 checks are not green (") || !strings.Contains(live.StackBlocker, "required check build") {
		t.Fatalf("StackBlocker = %q", live.StackBlocker)
	}
}

// GitHub computes mergeability lazily; "unknown" must not read as healthy.
func TestProbeLivePRAncestorUnknownMergeabilityFailsClosed(t *testing.T) {
	for _, state := range []string{"unknown", ""} {
		f := fakeGH{routes: map[string]string{
			"/pulls/5":                `{"state":"open","head":{"sha":"abc","ref":"b2"},"base":{"ref":"b1"}}`,
			"/commits/abc/check-runs": runs(map[string]string{"build": "success"}),
			"/commits/abc/status":     noStatus,
			"/repos/o/r":              `{"default_branch":"main"}`,
			"/pulls/3":                `{"state":"open","mergeable_state":"` + state + `","head":{"sha":"h3","ref":"b1"},"base":{"ref":"main"}}`,
			"/commits/h3/check-runs":  runs(map[string]string{"build": "success"}),
			"/commits/h3/status":      noStatus,
		}, heads: map[string]string{
			"b1": `[{"number":3,"state":"open","merged_at":null,"head":{"sha":"h3","ref":"b1"},"base":{"ref":"main"}}]`,
		}}
		live := probe(t, f, db.GithubPullRequest{PrNumber: 5})
		if live.StackBlocker != "ancestor #3 mergeability is unknown" {
			t.Fatalf("state %q: StackBlocker = %q", state, live.StackBlocker)
		}
	}
}

func TestLiveMergeAskProblemsNamesStackBlocker(t *testing.T) {
	h := &Handler{
		livePRProbe: func(context.Context, db.GithubPullRequest) (livePRState, error) {
			return livePRState{State: "open", HeadSHA: "abc", ChecksOK: true, StackBlocker: "ancestor #206 is CONFLICTING"}, nil
		},
		livePRPass: func(context.Context, db.Issue, db.GithubPullRequest, string) bool { return true },
	}
	got := h.liveMergeAskProblems(context.Background(), db.Issue{}, db.GithubPullRequest{RepoOwner: "o", RepoName: "r", PrNumber: 224})
	if len(got) != 1 || !strings.Contains(got[0], "ancestor #206 is CONFLICTING") {
		t.Fatalf("problems = %q", got)
	}
}

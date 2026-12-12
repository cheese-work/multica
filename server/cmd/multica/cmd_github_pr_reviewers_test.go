package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// CHE-12340 (part 2 of CHE-12334): `multica github pr-reviewers`.

const prReviewersTestBody = `{"repo":"acme/widget","pr":206,"issue_id":"01a216e3-7195-7649-819f-023aafeeb7f4","attribute":"lab","pr_author":{"agent_id":"11111111-1111-4111-8111-111111111111","agent_name":"author-agent","lab":"anthropic"},"reviewers":[{"agent_id":"22222222-2222-4222-8222-222222222222","agent_name":"reviewer-agent","lab":"openai"}],"future_field":"kept"}`

func newPRReviewersTestCmd(output, repo string, pr int, issue string) *cobra.Command {
	cmd := &cobra.Command{Use: "pr-reviewers"}
	cmd.Flags().String("repo", repo, "")
	cmd.Flags().Int("pr", pr, "")
	cmd.Flags().String("issue", issue, "")
	cmd.Flags().String("output", output, "")
	return cmd
}

func TestGitHubPRReviewersSendsTheFlagsAsAGetAndPrintsTheContractJSON(t *testing.T) {
	var gotMethod, gotPath string
	var gotQuery map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.Query()
		_, _ = w.Write([]byte(prReviewersTestBody))
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	out, err := captureStdout(t, func() error {
		return runGitHubPRReviewers(newPRReviewersTestCmd("json", "acme/widget", 206, "CHE-12340"), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/github/pull-requests/reviewers" {
		t.Fatalf("request = %s %s, want GET /api/github/pull-requests/reviewers", gotMethod, gotPath)
	}
	for key, want := range map[string]string{"repo": "acme/widget", "pr": "206", "issue": "CHE-12340"} {
		if got := gotQuery[key]; len(got) != 1 || got[0] != want {
			t.Errorf("query %s = %v, want %q", key, got, want)
		}
	}
	var parsed struct {
		Reviewers []struct {
			AgentName string `json:"agent_name"`
		} `json:"reviewers"`
		FutureField string `json:"future_field"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || len(parsed.Reviewers) != 1 || parsed.Reviewers[0].AgentName != "reviewer-agent" || parsed.FutureField != "kept" {
		t.Fatalf("--output json = %q, %v: want the server body unchanged", out, err)
	}
}

func TestGitHubPRReviewersTableListsTheAuthorAndReviewers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(prReviewersTestBody))
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	out, err := captureStdout(t, func() error {
		return runGitHubPRReviewers(newPRReviewersTestCmd("table", "acme/widget", 206, "CHE-12340"), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"author-agent", "anthropic", "reviewer-agent", "openai"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestGitHubPRReviewersRequiresEveryFlagBeforeCallingTheServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("an incomplete command must not call the server: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	for flag, cmd := range map[string]*cobra.Command{
		"--repo":  newPRReviewersTestCmd("json", "", 206, "CHE-1"),
		"--pr":    newPRReviewersTestCmd("json", "a/b", 0, "CHE-1"),
		"--issue": newPRReviewersTestCmd("json", "a/b", 206, ""),
	} {
		if err := runGitHubPRReviewers(cmd, nil); err == nil || !strings.Contains(err.Error(), flag) {
			t.Errorf("missing %s: err = %v, want an error naming the flag", flag, err)
		}
	}
}

func TestGitHubPRReviewersSurfacesProviderDiversityNotSatisfiable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"review-gate: provider diversity not satisfiable: no reachable reviewer","code":"provider_diversity_not_satisfiable"}`))
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	err := runGitHubPRReviewers(newPRReviewersTestCmd("json", "a/b", 206, "CHE-1"), nil)
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "provider diversity not satisfiable") {
		t.Fatalf("err = %v, want the 409 naming provider diversity not satisfiable", err)
	}
}

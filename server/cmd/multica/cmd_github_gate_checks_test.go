package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// CHE-12341 (CHE-12334 part 3): `multica github gate-checks`.

const gateChecksTestHead = "0123456789012345678901234567890123456789"

const gateChecksTestBody = `{"repo":"acme/widget","pr":206,"head_sha":"0123456789012345678901234567890123456789","issue_id":"01a216e3-7195-7649-819f-023aafeeb7f4","linked":true,"head_current":true,"snapshot_current":true,"snapshot_fresh":true,"checks_rollup":"FAILURE","ci_green":false,"ci_reason":"checks failed: build","checks":[{"name":"build","status":"completed","conclusion":"failure","state":"failed","is_status_context":false},{"name":"security-gate","status":"completed","conclusion":"success","state":"passed","is_status_context":true}],"security_gate":{"present":true,"state":"success","success":true},"pass":false,"future_field":"kept"}`

func newGateChecksTestCmd(output, repo string, pr int, head, issue string) *cobra.Command {
	cmd := &cobra.Command{Use: "gate-checks"}
	cmd.Flags().String("repo", repo, "")
	cmd.Flags().Int("pr", pr, "")
	cmd.Flags().String("head", head, "")
	cmd.Flags().String("issue", issue, "")
	cmd.Flags().String("output", output, "")
	return cmd
}

func TestGitHubGateChecksSendsTheFlagsAsAGetAndPrintsTheContractJSON(t *testing.T) {
	var gotMethod, gotPath string
	var gotQuery map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.Query()
		_, _ = w.Write([]byte(gateChecksTestBody))
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	out, err := captureStdout(t, func() error {
		return runGitHubGateChecks(newGateChecksTestCmd("json", "acme/widget", 206, gateChecksTestHead, "CHE-12341"), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/github/pull-requests/gate-checks" {
		t.Fatalf("request = %s %s, want GET /api/github/pull-requests/gate-checks", gotMethod, gotPath)
	}
	for key, want := range map[string]string{"repo": "acme/widget", "pr": "206", "head": gateChecksTestHead, "issue": "CHE-12341"} {
		if got := gotQuery[key]; len(got) != 1 || got[0] != want {
			t.Errorf("query %s = %v, want %q", key, got, want)
		}
	}
	var parsed struct {
		CIGreen     bool   `json:"ci_green"`
		FutureField string `json:"future_field"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.CIGreen || parsed.FutureField != "kept" {
		t.Fatalf("--output json = %q, %v: want the server body unchanged", out, err)
	}
}

func TestGitHubGateChecksTableShowsTheVerdictAndEachCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(gateChecksTestBody))
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	out, err := captureStdout(t, func() error {
		return runGitHubGateChecks(newGateChecksTestCmd("table", "acme/widget", 206, gateChecksTestHead, "CHE-12341"), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ci green: no (checks failed: build)", "security-gate: success", "gate: FAIL", "build", "failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestGitHubGateChecksRequiresEveryFlagBeforeCallingTheServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("an incomplete command must not call the server: %s %s", r.Method, r.URL)
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	for flag, cmd := range map[string]*cobra.Command{
		"--repo":  newGateChecksTestCmd("json", "", 206, gateChecksTestHead, "CHE-1"),
		"--pr":    newGateChecksTestCmd("json", "a/b", 0, gateChecksTestHead, "CHE-1"),
		"--head":  newGateChecksTestCmd("json", "a/b", 206, "", "CHE-1"),
		"--issue": newGateChecksTestCmd("json", "a/b", 206, gateChecksTestHead, ""),
	} {
		if err := runGitHubGateChecks(cmd, nil); err == nil || !strings.Contains(err.Error(), flag) {
			t.Errorf("missing %s: err = %v, want an error naming the flag", flag, err)
		}
	}
}

func TestGitHubGateChecksSurfacesAServerRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"issue is not linked to the pull request"}`))
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	err := runGitHubGateChecks(newGateChecksTestCmd("json", "a/b", 206, gateChecksTestHead, "CHE-1"), nil)
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("err = %v, want the 409 from the server", err)
	}
}

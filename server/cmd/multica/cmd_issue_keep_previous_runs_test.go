package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
)

// CHE-12534: the server stops the previous assignee's runs unless the request
// says stop_previous_assignee_runs=false. --keep-previous-runs is that opt-out,
// and the CLI sends nothing without it.
func TestKeepPreviousRunsFlagIsRegisteredOnEveryAssigneeChangingCommand(t *testing.T) {
	for name, cmd := range map[string]*cobra.Command{
		"update": issueUpdateCmd, "status": issueStatusCmd, "route": issueRouteCmd,
		"assign": issueAssignCmd, "batch update": issueBatchUpdateCmd,
	} {
		if cmd.Flags().Lookup("keep-previous-runs") == nil {
			t.Errorf("issue %s has no --keep-previous-runs flag", name)
		}
	}
}

func TestRunIssueStatusSendsTheKeepPreviousRunsOptOut(t *testing.T) {
	for _, keep := range []bool{false, true} {
		var got map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/issues/MUL-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "issue-1", "identifier": "MUL-1", "status": "backlog"})
			case r.Method == http.MethodPut && r.URL.Path == "/api/issues/issue-1":
				_ = json.NewDecoder(r.Body).Decode(&got)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "issue-1", "identifier": "MUL-1", "status": "todo"})
			default:
				http.NotFound(w, r)
			}
		}))
		setCLITestServerEnv(t, srv.URL)
		t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
		t.Setenv("MULTICA_TOKEN", "mat_test-token")

		stderr := captureStderr(t)
		cmd := newIssueStatusTestCmd()
		cmd.Flags().Bool("keep-previous-runs", false, "")
		if keep {
			_ = cmd.Flags().Set("keep-previous-runs", "true")
		}
		err := runIssueStatus(cmd, []string{"MUL-1", "todo"})
		stderr.restore()
		srv.Close()
		if err != nil {
			t.Fatalf("keep=%v: runIssueStatus: %v", keep, err)
		}
		value, sent := got["stop_previous_assignee_runs"]
		if keep && (!sent || value != false) {
			t.Errorf("--keep-previous-runs: stop_previous_assignee_runs = %v (sent %v), want false", value, sent)
		}
		if !keep && sent {
			t.Errorf("default: stop_previous_assignee_runs = %v sent, want it omitted so the server default applies", value)
		}
	}
}

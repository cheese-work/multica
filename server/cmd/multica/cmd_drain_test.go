package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func drainTestServer(t *testing.T, reply string) *[]presetCall {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	var calls []presetCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := presetCall{Method: r.Method, Path: r.URL.Path}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			_ = json.Unmarshal(raw, &c.Body)
		}
		calls = append(calls, c)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	setCLITestServerEnv(t, srv.URL)
	return &calls
}

func drainCmd() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().String("output", "table", "")
	cmd.Flags().Bool("all", false, "")
	cmd.Flags().String("profile", "", "")
	return cmd
}

func TestIssueDrainPostsIssueScope(t *testing.T) {
	calls := drainTestServer(t, `{"steered":2,"task_ids":["a","b"]}`)
	out, err := captureStdout(t, func() error { return runIssueDrain(drainCmd(), []string{"CHE-1", "CHE-2"}) })
	if err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0].Method != "POST" || (*calls)[0].Path != "/api/tasks/graceful-stop" {
		t.Fatalf("calls = %+v", *calls)
	}
	ids, _ := (*calls)[0].Body["issue_ids"].([]any)
	if len(ids) != 2 || ids[0] != "CHE-1" || ids[1] != "CHE-2" {
		t.Fatalf("issue_ids = %v", ids)
	}
	if !strings.Contains(out, "2 running turn") {
		t.Fatalf("output = %q", out)
	}
}

func TestAgentDrainByIDAndAll(t *testing.T) {
	calls := drainTestServer(t, `{"steered":0,"task_ids":[]}`)
	out, err := captureStdout(t, func() error { return runAgentDrain(drainCmd(), []string{presetAgentID}) })
	if err != nil {
		t.Fatal(err)
	}
	if (*calls)[0].Body["agent_id"] != presetAgentID || !strings.Contains(out, "No running turn") {
		t.Fatalf("body = %v, output = %q", (*calls)[0].Body, out)
	}

	cmd := drainCmd()
	_ = cmd.Flags().Set("all", "true")
	if _, err := captureStdout(t, func() error { return runAgentDrain(cmd, nil) }); err != nil {
		t.Fatal(err)
	}
	if (*calls)[1].Body["all"] != true {
		t.Fatalf("body = %v", (*calls)[1].Body)
	}
}

func TestAgentDrainRejectsBadScope(t *testing.T) {
	calls := drainTestServer(t, `{}`)
	if err := runAgentDrain(drainCmd(), nil); err == nil {
		t.Fatal("no agent and no --all must fail")
	}
	cmd := drainCmd()
	_ = cmd.Flags().Set("all", "true")
	if err := runAgentDrain(cmd, []string{presetAgentID}); err == nil {
		t.Fatal("agent and --all together must fail")
	}
	if len(*calls) != 0 {
		t.Fatalf("rejected scopes must not call the server: %+v", *calls)
	}
}

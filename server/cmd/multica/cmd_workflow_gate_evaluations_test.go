package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func gateEvaluationsServer(t *testing.T, body map[string]any) func() (string, string) {
	t.Helper()
	var mu sync.Mutex
	var path, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path, query = r.URL.Path, r.URL.RawQuery
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	setCLITestServerEnv(t, srv.URL)
	return func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return path, query
	}
}

func newGateEvaluationsTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "gate-evaluations", Args: workflowGateEvaluationsCmd.Args}
	cmd.Flags().String("since", "", "")
	cmd.Flags().String("until", "", "")
	cmd.Flags().Int("limit", 0, "")
	cmd.Flags().Bool("compare", false, "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

func TestWorkflowGateEvaluationsReadsTheWindow(t *testing.T) {
	seen := gateEvaluationsServer(t, map[string]any{"evaluations": []any{map[string]any{"gate": "qa_proof", "verdict": "deny"}}})
	cmd := newGateEvaluationsTestCmd()
	_ = cmd.Flags().Set("since", "2026-12-01T00:00:00Z")
	_ = cmd.Flags().Set("until", "2026-12-02T00:00:00+07:00")
	_ = cmd.Flags().Set("limit", "50")

	out, err := captureStdout(t, func() error { return runWorkflowGateEvaluations(cmd, []string{testWorkflowID}) })
	if err != nil {
		t.Fatal(err)
	}

	path, query := seen()
	if path != "/api/issue-workflows/"+testWorkflowID+"/gate-evaluations" {
		t.Fatalf("path = %s", path)
	}
	for _, want := range []string{"since=2026-12-01T00%3A00%3A00Z", "until=2026-12-01T17%3A00%3A00Z", "limit=50"} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q lacks %s", query, want)
		}
	}
	if strings.Contains(query, "compare") || !strings.Contains(out, `"verdict": "deny"`) {
		t.Fatalf("query = %q, out = %s", query, out)
	}
}

func TestWorkflowGateEvaluationsCompareSendsBothGates(t *testing.T) {
	seen := gateEvaluationsServer(t, map[string]any{"summary": map[string]any{"match": 3, "mismatch": 1}, "attempts": []any{}})
	cmd := newGateEvaluationsTestCmd()
	_ = cmd.Flags().Set("compare", "true")
	args := []string{testWorkflowID, "qa_proof", "plugin(com.example.qa, qa-proof)"}
	if err := cmd.Args(cmd, args); err != nil {
		t.Fatal(err)
	}

	out, err := captureStdout(t, func() error { return runWorkflowGateEvaluations(cmd, args) })
	if err != nil {
		t.Fatal(err)
	}

	_, query := seen()
	if !strings.Contains(query, "compare_core=qa_proof") || !strings.Contains(query, "compare_plugin=plugin%28com.example.qa%2C+qa-proof%29") {
		t.Fatalf("query = %q", query)
	}
	if !strings.Contains(out, `"mismatch": 1`) {
		t.Fatalf("out = %s", out)
	}
}

func TestWorkflowGateEvaluationsArgs(t *testing.T) {
	cmd := newGateEvaluationsTestCmd()
	if err := cmd.Args(cmd, []string{testWorkflowID, "qa_proof", "plugin(a, b)"}); err == nil {
		t.Fatal("two gates without --compare must be refused")
	}
	_ = cmd.Flags().Set("compare", "true")
	if err := cmd.Args(cmd, []string{testWorkflowID, "qa_proof"}); err == nil || !strings.Contains(err.Error(), "--compare") {
		t.Fatalf("one gate with --compare = %v, want a refusal naming --compare", err)
	}
}

func TestGateTime(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"":                          "",
		"24h":                       "2026-12-12T12:00:00Z",
		"2026-12-01T00:00:00+07:00": "2026-11-30T17:00:00Z",
	} {
		got, err := gateTime(in, now)
		if err != nil || got != want {
			t.Errorf("gateTime(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := gateTime("yesterday", now); err == nil {
		t.Error("a word is neither a time nor a duration")
	}
}

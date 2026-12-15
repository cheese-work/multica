package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestRunSessionState(t *testing.T) {
	cases := []struct {
		name    string
		receipt map[string]any
		want    string
	}{
		{"no receipt", nil, runSessionNotReported},
		{"resumed", map[string]any{"resumed_session": true}, runSessionResumed},
		{"fresh retry", map[string]any{"resumed_session": false, "fresh_retry": true}, runSessionFreshRetry},
		{"new", map[string]any{"resumed_session": false}, runSessionNew},
	}
	for _, tc := range cases {
		if got := runSessionState(tc.receipt); got != tc.want {
			t.Errorf("%s: state = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRunCacheTotals(t *testing.T) {
	usage := []any{
		map[string]any{"input_tokens": 100.0, "cache_read_tokens": 700.0, "cache_write_tokens": 200.0},
		map[string]any{"input_tokens": 0.0, "cache_read_tokens": 100.0, "cache_write_tokens": 0.0},
	}
	read, total, ratio := runCacheTotals(usage)
	if read != 800 || total != 1100 || ratio < 0.727 || ratio > 0.728 {
		t.Fatalf("read=%d total=%d ratio=%v", read, total, ratio)
	}
	if _, total, ratio := runCacheTotals(nil); total != 0 || ratio != -1 {
		t.Fatalf("empty usage: total=%d ratio=%v, want 0 and -1", total, ratio)
	}
}

func runIssueRunsSessionForTest(t *testing.T, output string, session bool) (string, error) {
	t.Helper()
	t.Chdir(t.TempDir())
	const runA, runB, runC = "aaaaaaaa-1111-4222-8333-444444444444", "bbbbbbbb-1111-4222-8333-444444444444", "cccccccc-1111-4222-8333-444444444444"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/issues/" + initCtxIssueID + "/task-runs":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": runA, "status": "completed"},
				{"id": runB, "status": "completed"},
				{"id": runC, "status": "completed"},
			})
		case "/api/tasks/" + runA + "/context-receipt":
			_, _ = w.Write([]byte(`{"receipt":{"schema_version":1,"runtime":"claude","resumed_session":false}}`))
		case "/api/tasks/" + runB + "/context-receipt":
			_, _ = w.Write([]byte(`{"receipt":{"schema_version":1,"runtime":"claude","resumed_session":true}}`))
		case "/api/tasks/" + runC + "/context-receipt":
			_, _ = w.Write([]byte(`{"receipt":null}`))
		case "/api/tasks/" + runA + "/usage":
			_, _ = w.Write([]byte(`{"usage":[{"input_tokens":1000,"cache_read_tokens":0,"cache_write_tokens":0}]}`))
		case "/api/tasks/" + runB + "/usage":
			_, _ = w.Write([]byte(`{"usage":[{"input_tokens":100,"cache_read_tokens":900,"cache_write_tokens":0}]}`))
		case "/api/tasks/" + runC + "/usage":
			_, _ = w.Write([]byte(`{"usage":[]}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "test-token")
	cmd := &cobra.Command{Use: "runs"}
	cmd.Flags().String("output", output, "")
	cmd.Flags().Bool("full-id", false, "")
	cmd.Flags().Bool("active", false, "")
	cmd.Flags().Bool("siblings", false, "")
	cmd.Flags().Bool("init-context", false, "")
	cmd.Flags().Bool("session", session, "")
	return captureStdout(t, func() error { return runIssueRuns(cmd, []string{initCtxIssueID}) })
}

func TestRunIssueRunsSessionTable(t *testing.T) {
	out, err := runIssueRunsSessionForTest(t, "table", true)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"SESSION", "CACHE_RATIO", "new", "resumed", "not_reported", "0.0%", "90.0%"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRunIssueRunsSessionJSONAddsSessionObject(t *testing.T) {
	out, err := runIssueRunsSessionForTest(t, "json", true)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	var runs []map[string]any
	if err := json.Unmarshal([]byte(out), &runs); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	want := []string{runSessionNew, runSessionResumed, runSessionNotReported}
	for i, r := range runs {
		info, _ := r["session"].(map[string]any)
		if info["state"] != want[i] {
			t.Errorf("run %d state = %v, want %s", i, info["state"], want[i])
		}
	}
	resumed, _ := runs[1]["session"].(map[string]any)
	if resumed["cache_read_tokens"] != 900.0 || resumed["input_tokens"] != 1000.0 || resumed["cache_read_ratio"] != 0.9 {
		t.Errorf("resumed run cache fields = %+v", resumed)
	}
	if unmetered, _ := runs[2]["session"].(map[string]any); unmetered["cache_read_ratio"] != nil {
		t.Errorf("unmetered run must have a null ratio, got %+v", unmetered)
	}
}

// Without the flag the listing makes no per-run reads and adds no field.
func TestRunIssueRunsWithoutSessionFlagIsUnchanged(t *testing.T) {
	out, err := runIssueRunsSessionForTest(t, "json", false)
	if err == nil && strings.Contains(out, `"session"`) {
		t.Fatalf("session object leaked into default output:\n%s", out)
	}
}

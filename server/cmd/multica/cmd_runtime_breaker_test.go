package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func newBreakerTestCmd(t *testing.T, serverURL string) *cobra.Command {
	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_TOKEN", "mat_test-token") // task-scoped prefix also passes the agent-context guard
	cmd := newRuntimeDeleteTestCmd(serverURL)
	_ = cmd.Flags().Set("workspace-id", "ws-123")
	return cmd
}

func TestRunRuntimeBreakerListPrintsBreakers(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		w.Write([]byte(`{"breakers":[{"provider":"openai","state":"half_open","failure_count":3,"opened_at":"2026-11-07T05:00:00Z","next_probe_at":"2026-11-07T05:05:00Z","last_probe_at":"2026-11-07T05:04:00Z","probe_mode":"probe","canary_task_id":"task-canary-1"}]}`))
	}))
	defer srv.Close()

	out, err := captureRuntimeStdout(t, func() error { return runRuntimeBreakerList(newBreakerTestCmd(t, srv.URL), nil) })
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "GET /api/workspaces/ws-123/provider-breakers" {
		t.Fatalf("request = %q", gotPath)
	}
	for _, want := range []string{"openai", "half_open", "3", "2026-11-07T05:05:00Z", "2026-11-07T05:04:00Z", "probe", "task-canary-1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunRuntimeBreakerListJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"breakers":[{"provider":"openai","state":"closed","failure_count":0,"trip_evidence":[]}]}`))
	}))
	defer srv.Close()
	cmd := newBreakerTestCmd(t, srv.URL)
	if err := cmd.Flags().Set("output", "json"); err != nil {
		t.Fatal(err)
	}
	out, err := captureRuntimeStdout(t, func() error { return runRuntimeBreakerList(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"provider": "openai"`, `"state": "closed"`, `"trip_evidence": []`} {
		if !strings.Contains(out, want) {
			t.Fatalf("JSON missing %q: %s", want, out)
		}
	}
}

func TestRunRuntimeBreakerResetPostsToProvider(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		w.Write([]byte(`{"provider":"openai","previous_state":"open","state":"closed"}`))
	}))
	defer srv.Close()

	out, err := captureRuntimeStdout(t, func() error { return runRuntimeBreakerReset(newBreakerTestCmd(t, srv.URL), []string{"openai"}) })
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /api/workspaces/ws-123/provider-breakers/openai/reset" {
		t.Fatalf("request = %q", gotPath)
	}
	if !strings.Contains(out, "openai") || !strings.Contains(out, "closed") {
		t.Fatalf("output = %q, want the provider and its new state", out)
	}
}

// CHE-12422: route-scoped breakers show their route and reset by their full key.
func TestRunRuntimeBreakerListShowsRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"breakers":[{"provider":"anthropic@group-7","base_provider":"anthropic","route":"group-7","state":"open","failure_count":3},{"provider":"anthropic","base_provider":"anthropic","route":"","state":"closed","failure_count":0}]}`))
	}))
	defer srv.Close()

	out, err := captureRuntimeStdout(t, func() error { return runRuntimeBreakerList(newBreakerTestCmd(t, srv.URL), nil) })
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "ROUTE") {
		t.Fatalf("want header with ROUTE and 2 rows:\n%s", out)
	}
	if !strings.Contains(lines[1], "anthropic@group-7") || !strings.Contains(lines[1], "group-7") || !strings.Contains(lines[1], "open") {
		t.Fatalf("scoped row = %q", lines[1])
	}
	if !strings.Contains(lines[2], "closed") || strings.Contains(lines[2], "@") {
		t.Fatalf("unscoped row = %q", lines[2])
	}
}

func TestRunRuntimeBreakerResetRouteScopedKey(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.EscapedPath()
		w.Write([]byte(`{"provider":"anthropic@group-7","previous_state":"open","state":"closed"}`))
	}))
	defer srv.Close()

	out, err := captureRuntimeStdout(t, func() error {
		return runRuntimeBreakerReset(newBreakerTestCmd(t, srv.URL), []string{"Anthropic@Group-7"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /api/workspaces/ws-123/provider-breakers/anthropic@group-7/reset" {
		t.Fatalf("request = %q", gotPath)
	}
	if !strings.Contains(out, "anthropic@group-7") || !strings.Contains(out, "closed") {
		t.Fatalf("output = %q", out)
	}
}

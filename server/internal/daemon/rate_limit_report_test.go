package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The broker hook posts the reset time to the task's github-rate-limit route
// and returns without waiting for the server (CHE-12263).
func TestGitHubRateLimitReporterPostsResetAt(t *testing.T) {
	got := make(chan map[string]string, 1)
	path := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		path <- r.Method + " " + r.URL.Path
		got <- body
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL)
	reset := time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC)
	c.GitHubRateLimitReporter("task-1", slog.New(slog.NewTextHandler(io.Discard, nil)))(reset)
	select {
	case p := <-path:
		if p != "POST /api/daemon/tasks/task-1/github-rate-limit" {
			t.Fatalf("request = %s", p)
		}
		if b := <-got; b["reset_at"] != "2026-12-11T04:00:00Z" {
			t.Fatalf("body = %v", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no report reached the server")
	}
}

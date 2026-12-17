package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRunIssueUpdateProjectFlagSendsMoveOnlyBody pins the CLI side of CHE-9934 S3: a
// `multica issue update --project` with no other field sends a move-only body, which the
// server admits into a paused project. Any extra field would keep the write refused.
func TestRunIssueUpdateProjectFlagSendsMoveOnlyBody(t *testing.T) {
	t.Chdir(t.TempDir())
	const projectID = "22222222-2222-4222-8222-222222222222"
	var got map[string]any
	var method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/issues/"+prAutoCompleteTestIssueID {
			http.NotFound(w, r)
			return
		}
		method = r.Method
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": prAutoCompleteTestIssueID, "identifier": "MUL-1", "title": "Move"})
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	cmd := newIssueUpdateTestCmd()
	_ = cmd.Flags().Set("project", projectID)
	_ = cmd.Flags().Set("no-start", "true")
	if _, err := captureStdout(t, func() error { return runIssueUpdate(cmd, []string{prAutoCompleteTestIssueID}) }); err != nil {
		t.Fatalf("runIssueUpdate: %v", err)
	}
	if method != http.MethodPut {
		t.Fatalf("method = %s, want PUT", method)
	}
	if got["project_id"] != projectID {
		t.Fatalf("project_id = %v, want %s", got["project_id"], projectID)
	}
	for field := range got {
		if field != "project_id" && field != "suppress_run" {
			t.Fatalf("move body carries %q: %v", field, got)
		}
	}
}

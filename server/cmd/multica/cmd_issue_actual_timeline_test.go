package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestReadIssueRequestFileRequiresStrictSingleJSONObject(t *testing.T) {
	for _, input := range []string{
		`{"scope":{},"unknown":true}`,
		`{"scope":{}} trailing`,
		`[]`,
	} {
		path := filepath.Join(t.TempDir(), "request.json")
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readIssueRequestFile(path, map[string]bool{"scope": true}); err == nil {
			t.Errorf("readIssueRequestFile(%q) succeeded, want strict JSON error", input)
		}
	}
}

func TestRunIssueReadPagePassesRequestAndOpaqueCursorThrough(t *testing.T) {
	const cursor = "opaque+/cursor=="
	var gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		b, _ := json.Marshal(req)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"entries":[{"issue_id":"i1"}],"next_cursor":"opaque+/cursor==","as_of":"now","window":{},"fingerprint":"fp"}`))
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	path := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(path, []byte(`{"scope":{"kind":"workspace"},"page":{"cursor":"opaque+/cursor=="}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.Flags().String("request-file", path, "")
	cmd.Flags().String("output", "json", "")
	cmd.SetContext(context.Background())
	var out strings.Builder
	cmd.SetOut(&out)
	if err := runIssueReadPage(cmd, "/api/issues/timeline", map[string]bool{"scope": true, "filters": true, "window": true, "page": true}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/issues/timeline" || !strings.Contains(gotBody, cursor) || !strings.Contains(out.String(), cursor) || !strings.Contains(out.String(), `"fingerprint":"fp"`) {
		t.Fatalf("path=%q body=%q response=%q", gotPath, gotBody, out.String())
	}
}

func TestRunIssueTableGroupsPreservesCompoundCountsAndCursor(t *testing.T) {
	const cursor = "next/opaque+token=="
	var gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var request map[string]any
		_ = json.NewDecoder(r.Body).Decode(&request)
		encoded, _ := json.Marshal(request)
		gotBody = string(encoded)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[{"project":"p1","status":"in_progress","count":4}],"total":4,"query_fingerprint":"qf","next_cursor":"next/opaque+token=="}`))
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	path := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(path, []byte(`{"query":{"scope":{"kind":"workspace"}},"group":{"kind":"project_status"},"page":{"cursor":"next/opaque+token=="}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := issueReadTestCommand(path)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := runIssueReadPage(cmd, "/api/issues/table/groups", map[string]bool{"query": true, "group": true, "page": true}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/api/issues/table/groups", cursor, "project_status"} {
		if !strings.Contains(gotPath+gotBody, want) {
			t.Errorf("request %q at %q does not contain %q", gotBody, gotPath, want)
		}
	}
	for _, want := range []string{cursor, "query_fingerprint", "\"total\":4"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q does not contain %q", out.String(), want)
		}
	}
}

func TestIssueReadPagePreservesServerErrorsAndContextCancellation(t *testing.T) {
	for _, status := range []int{403, 422, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "server detail", status) }))
			defer srv.Close()
			t.Setenv("MULTICA_SERVER_URL", srv.URL)
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
			t.Setenv("MULTICA_TOKEN", "mat_test-token")
			path := filepath.Join(t.TempDir(), "request.json")
			_ = os.WriteFile(path, []byte(`{}`), 0600)
			cmd := issueReadTestCommand(path)
			err := runIssueReadPage(cmd, "/api/issues/timeline", map[string]bool{"scope": true, "filters": true, "window": true, "page": true})
			if err == nil || !strings.Contains(err.Error(), "server detail") {
				t.Fatalf("error=%v", err)
			}
		})
	}
	t.Run("cancelled context", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"groups":[],"next_cursor":null}`))
		}))
		defer srv.Close()
		t.Setenv("MULTICA_SERVER_URL", srv.URL)
		t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
		t.Setenv("MULTICA_TOKEN", "mat_test-token")
		path := filepath.Join(t.TempDir(), "request.json")
		_ = os.WriteFile(path, []byte(`{}`), 0600)
		cmd := issueReadTestCommand(path)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cmd.SetContext(ctx)
		if err := runIssueReadPage(cmd, "/api/issues/timeline", map[string]bool{"scope": true, "filters": true, "window": true, "page": true}); !errors.Is(err, context.Canceled) {
			t.Fatalf("error=%v, want context.Canceled", err)
		}
	})
}

func TestIssueReadPageHonorsContextDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(250 * time.Millisecond):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[],"next_cursor":null}`))
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	path := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := issueReadTestCommand(path)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	cmd.SetContext(ctx)
	if err := runIssueReadPage(cmd, "/api/issues/table/groups", map[string]bool{"query": true, "group": true, "page": true}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error=%v, want context.DeadlineExceeded", err)
	}
}

func TestIssueReadPageRejectsPartialPageWithoutOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[`))
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	path := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := issueReadTestCommand(path)
	var out strings.Builder
	cmd.SetOut(&out)
	if err := runIssueReadPage(cmd, "/api/issues/table/groups", map[string]bool{"query": true, "group": true, "page": true}); err == nil {
		t.Fatal("expected error for truncated response")
	}
	if out.Len() != 0 {
		t.Fatalf("partial response was written: %q", out.String())
	}
}

func issueReadTestCommand(path string) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().String("request-file", path, "")
	cmd.Flags().String("output", "json", "")
	cmd.SetContext(context.Background())
	return cmd
}

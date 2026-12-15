package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// reasonServer serves MUL-2 and records its PUT body. mode picks the answer:
// "records" stores the code, "routes" moves the issue to need_decision, and
// "old" answers like a server that predates --reason-code.
func reasonServer(t *testing.T, mode string, body *map[string]any) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/MUL-2":
			json.NewEncoder(w).Encode(map[string]any{"id": "issue-2", "identifier": "MUL-2", "status": "todo"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/issues/issue-2":
			_ = json.NewDecoder(r.Body).Decode(body)
			resp := map[string]any{"id": "issue-2", "identifier": "MUL-2", "status": "blocked", "metadata": map[string]any{}}
			code, _ := (*body)["reason_code"].(string)
			switch {
			case mode == "records":
				meta := map[string]any{"blocked_reason_code": code}
				if ref, _ := (*body)["blocked_on"].(string); ref != "" {
					meta["blocked_on"] = ref
				}
				resp["metadata"] = meta
			case mode == "routes":
				resp["status"] = "need_decision"
			}
			json.NewEncoder(w).Encode(resp)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	setCLITestServerEnv(t, srv.URL)
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", t.TempDir())
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
}

func TestIssueStatusCommandHasReasonCodeFlag(t *testing.T) {
	if issueStatusCmd.Flags().Lookup("reason-code") == nil {
		t.Fatal("issue status has no --reason-code flag")
	}
}

func TestRunIssueStatusReasonCodeSendsEveryCode(t *testing.T) {
	for _, code := range blockedReasonCodes {
		var body map[string]any
		reasonServer(t, "records", &body)
		cmd := newIssueStatusTestCmd()
		_ = cmd.Flags().Set("reason-code", " "+code+" ")
		want := map[string]any{"status": "blocked", "reason_code": code}
		if code == "dependency" {
			_ = cmd.Flags().Set("blocked-on", "pr:checks")
			want["blocked_on"] = "pr:checks"
		}
		if err := runIssueStatus(cmd, []string{"MUL-2", "blocked"}); err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("%s: body = %#v, want %#v", code, body, want)
		}
	}
}

func TestRunIssueStatusReasonCodeRefusals(t *testing.T) {
	for name, c := range map[string][2]string{
		"unknown code":      {"nonsense", "blocked"},
		"empty":             {" ", "blocked"},
		"dependency no ref": {"dependency", "blocked"},
		"other status":      {"other", "in_review"},
	} {
		var body map[string]any
		reasonServer(t, "records", &body)
		cmd := newIssueStatusTestCmd()
		_ = cmd.Flags().Set("reason-code", c[0])
		if err := runIssueStatus(cmd, []string{"MUL-2", c[1]}); err == nil {
			t.Fatalf("%s: want an error", name)
		}
		if body != nil {
			t.Fatalf("%s: a refused move must not reach the server, got %#v", name, body)
		}
	}
}

func TestRunIssueStatusReasonCodeAcceptsARoutedMove(t *testing.T) {
	var body map[string]any
	reasonServer(t, "routes", &body)
	cmd := newIssueStatusTestCmd()
	_ = cmd.Flags().Set("reason-code", "human")
	if err := runIssueStatus(cmd, []string{"MUL-2", "blocked"}); err != nil {
		t.Fatalf("a routed move is a success: %v", err)
	}
}

func TestRunIssueStatusReasonCodeFailsWhenServerDoesNotRecordIt(t *testing.T) {
	var body map[string]any
	reasonServer(t, "old", &body)
	cmd := newIssueStatusTestCmd()
	_ = cmd.Flags().Set("reason-code", "other")
	err := runIssueStatus(cmd, []string{"MUL-2", "blocked"})
	if err == nil || !strings.Contains(err.Error(), "reason-code") {
		t.Fatalf("err = %v, want a --reason-code not recorded error", err)
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func structuredAskFixture() map[string]any {
	return map[string]any{
		"context_eli10": "A release is ready. You pick when it goes out.",
		"agent_did":     "Ran the scoped tests.", "decision": "Choose the deployment window.",
		"stakes_if_wrong": "A bad window could cut service.",
		"options": []map[string]any{
			{"label": "Now", "what_happens": "Deploy at once.", "pros": []string{"Fast"}, "cons": []string{"Risky"}, "cost_or_time": "No extra time"},
			{"label": "Tomorrow", "what_happens": "Deploy after the window opens.", "pros": []string{"Safer"}, "cons": []string{"Slower"}, "cost_or_time": "One day"},
		},
		"recommendation":      "Tomorrow",
		"default_if_no_reply": "Do not deploy.",
		"source_issue_id":     "11111111-1111-4111-8111-111111111111",
		"source_comment_id":   "44444444-4444-4444-8444-444444444444",
		"state_claims":        []map[string]any{{"claim": "The release is ready.", "readback_command": "gh release view v1", "observed_at": time.Now().Format(time.RFC3339)}},
	}
}

func structuredAskJSON(test *testing.T, decision string) string {
	test.Helper()
	ask := structuredAskFixture()
	ask["decision"] = decision
	content, err := json.Marshal(ask)
	if err != nil {
		test.Fatal(err)
	}
	return string(content)
}

func TestDecisionRequestRejectsMissingStructuredFields(test *testing.T) {
	command := decisionRequestCmd
	for _, name := range []string{"issue", "session", "for", "new-dm", "class", "ask-file"} {
		original := command.Flags().Lookup(name).Value.String()
		test.Cleanup(func() { _ = command.Flags().Set(name, original) })
	}
	for _, field := range []string{"context_eli10", "agent_did", "decision", "stakes_if_wrong", "options", "recommendation", "default_if_no_reply", "source_issue_id", "source_comment_id"} {
		test.Run(field, func(test *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests++
				_ = json.NewEncoder(writer).Encode(map[string]any{"id": "11111111-1111-4111-8111-111111111111"})
			}))
			defer server.Close()
			test.Setenv("MULTICA_SERVER_URL", server.URL)
			test.Setenv("MULTICA_TOKEN", "mat_test-token")
			test.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
			ask := structuredAskFixture()
			delete(ask, field)
			content, err := json.Marshal(ask)
			if err != nil {
				test.Fatal(err)
			}
			path := filepath.Join(test.TempDir(), "ask.json")
			if err := os.WriteFile(path, content, 0600); err != nil {
				test.Fatal(err)
			}
			for name, value := range map[string]string{"issue": "11111111-1111-4111-8111-111111111111", "session": "33333333-3333-4333-8333-333333333333", "for": "", "new-dm": "false", "class": "deploy", "ask-file": path} {
				_ = command.Flags().Set(name, value)
			}
			_, err = captureStdout(test, func() error { return runDecisionRequest(command, nil) })
			if err == nil || requests != 0 {
				test.Fatalf("missing %s accepted or sent to API: error=%v requests=%d", field, err, requests)
			}
		})
	}
}

func TestDecisionWithdrawCommand(test *testing.T) {
	command, _, err := rootCmd.Find([]string{"decision", "withdraw"})
	if err != nil || command.Name() != "withdraw" {
		test.Fatal("decision withdraw is unavailable")
	}
	const requestID = "22222222-2222-4222-8222-222222222222"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			test.Error(err)
		}
		if request.Method != http.MethodPost || request.URL.Path != "/api/decisions/"+requestID+"/withdraw" || body["reason"] != "Superseded by the newer candidate." {
			test.Errorf("wrong withdrawal: %s %s %+v", request.Method, request.URL, body)
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"id": requestID, "status": "cancelled"})
	}))
	defer server.Close()
	test.Setenv("MULTICA_SERVER_URL", server.URL)
	test.Setenv("MULTICA_TOKEN", "mat_test-token")
	test.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	_ = command.Flags().Set("reason", " ")
	if err := command.RunE(command, []string{requestID}); err == nil || requests != 0 {
		test.Fatal("empty reason reached the API")
	}
	_ = command.Flags().Set("reason", "Superseded by the newer candidate.")
	if _, err := captureStdout(test, func() error { return command.RunE(command, []string{requestID}) }); err != nil || requests != 1 {
		test.Fatalf("withdrawal: error=%v requests=%d", err, requests)
	}
}

func TestDecisionRevokeCommand(test *testing.T) {
	command, _, err := rootCmd.Find([]string{"decision", "revoke"})
	if err != nil || command.Name() != "revoke" {
		test.Fatal("decision revoke is unavailable")
	}
	const requestID = "33333333-3333-4333-8333-333333333333"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			test.Error(err)
		}
		if request.Method != http.MethodPost || request.URL.Path != "/api/decision-requests/"+requestID+"/revoke" || body["reason"] != "Paused the wrong agent." {
			test.Errorf("wrong revoke: %s %s %+v", request.Method, request.URL, body)
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"outcome": "revoked"})
	}))
	defer server.Close()
	test.Setenv("MULTICA_SERVER_URL", server.URL)
	test.Setenv("MULTICA_TOKEN", "mat_test-token")
	test.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	_ = command.Flags().Set("why", " ")
	if err := command.RunE(command, []string{requestID}); err == nil || requests != 0 {
		test.Fatal("empty --why reached the API")
	}
	_ = command.Flags().Set("why", "Paused the wrong agent.")
	if _, err := captureStdout(test, func() error { return command.RunE(command, []string{requestID}) }); err != nil || requests != 1 {
		test.Fatalf("revoke: error=%v requests=%d", err, requests)
	}
}

func TestDecisionGetTableShowsTheRevokeRecord(test *testing.T) {
	command, _, _ := rootCmd.Find([]string{"decision", "get"})
	_ = command.Flags().Set("output", "table")
	test.Cleanup(func() { _ = command.Flags().Set("output", "json") })
	out, err := captureStdout(test, func() error {
		return printDecisions(command, []map[string]any{{
			"id": "r1", "status": "answered", "escalation_class": "reversible", "ask": "Pause?",
			"revoke": map[string]any{"at": "2026-11-13T05:00:00Z", "by": "u1", "reason": "wrong agent"},
		}}, false)
	})
	if err != nil || !strings.Contains(out, "wrong agent") || !strings.Contains(out, "12:00 ICT") {
		test.Fatalf("table lacks the revoke record in ICT: err=%v out=%q", err, out)
	}
}

func TestDecisionListTableLeadsWithReadableContext(test *testing.T) {
	command, _, _ := rootCmd.Find([]string{"decision", "get"})
	_ = command.Flags().Set("output", "table")
	test.Cleanup(func() { _ = command.Flags().Set("output", "json") })
	out, err := captureStdout(test, func() error {
		return printDecisions(command, []map[string]any{{
			"id": "request-uuid", "issue_identifier": "CHE-42", "status": "open", "escalation_class": "reversible",
			"ask": "Approve the change?\nlong details", "card_link": "/ws/chat?session=s&message=m",
		}}, true)
	})
	if err != nil {
		test.Fatal(err)
	}
	issue, decision, uuid := strings.Index(out, "CHE-42"), strings.Index(out, "Approve the change?"), strings.Index(out, "request-uuid")
	if issue < 0 || decision < issue || uuid < decision || !strings.Contains(out, "/ws/chat?session=s&message=m") || strings.Contains(out, "long details") {
		test.Fatalf("table should show concise human context before UUID: %q", out)
	}
}

func TestPrintAskHintsDedupesAndKeepsStdoutShape(test *testing.T) {
	var stderr bytes.Buffer
	command := &cobra.Command{}
	command.SetErr(&stderr)
	result := map[string]any{"id": "x", "hints": []any{"a", "b"}}
	printAskHints(command, []string{"a"}, result)
	if got := stderr.String(); got != "hint: a\nhint: b\n" {
		test.Fatalf("stderr = %q", got)
	}
	if _, ok := result["hints"]; ok {
		test.Fatal("hints leaked into the JSON result")
	}
}

func TestAskFileHelpNamesBlockingAndAdvisoryRules(test *testing.T) {
	usage := decisionRequestCmd.Flags().Lookup("ask-file").Usage
	for _, want := range []string{"one request per question", "Advisory hints", "numbered list", "bare ID", "agent_did", "options[].label", "options[].cost_or_time"} {
		if !strings.Contains(usage, want) {
			test.Fatalf("--ask-file help lacks %q: %s", want, usage)
		}
	}
}

func TestDecisionRequestAskFileHelpListsHumanSteps(test *testing.T) {
	usage := decisionRequestCmd.Flags().Lookup("ask-file").Usage
	for _, field := range []string{"human_steps[{action, command, values[{name, value, source}], verify_done, observed, files[{path, repo, sha, attachment_id}], dry_run{host, result}}]", "probes[]", "after_done"} {
		if !strings.Contains(usage, field) {
			test.Fatalf("--ask-file help is missing %q: %s", field, usage)
		}
	}
}

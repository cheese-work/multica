package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecisionSupersedeCommandRoundTrip(t *testing.T) {
	const openID = "11111111-1111-4111-8111-111111111111"
	const byID = "22222222-2222-4222-8222-222222222222"
	const answerID = "33333333-3333-4333-8333-333333333333"

	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/decisions/"+openID+"/supersede" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                        openID,
			"status":                    "superseded",
			"superseded_by_decision_id": byID,
			"superseded_by_answer_id":   answerID,
			"superseded_reason":         "Covered by umbrella decision",
		})
	}))
	defer server.Close()

	t.Setenv("MULTICA_SERVER_URL", server.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")

	cmd, _, err := rootCmd.Find([]string{"decision", "supersede"})
	if err != nil || cmd.Name() != "supersede" {
		t.Fatalf("decision supersede command unavailable: %v", err)
	}
	_ = cmd.Flags().Set("output", "json")
	_ = cmd.Flags().Set("by-decision", byID)
	_ = cmd.Flags().Set("reason", "Covered by umbrella decision")

	out, err := captureStdout(t, func() error { return cmd.RunE(cmd, []string{openID}) })
	if err != nil {
		t.Fatalf("decision supersede failed: %v", err)
	}
	if !json.Valid([]byte(out)) || !strings.Contains(out, `"superseded"`) {
		t.Fatalf("unexpected CLI output: %q", out)
	}
	if gotBody["by_decision_id"] != byID || gotBody["reason"] != "Covered by umbrella decision" {
		t.Fatalf("wrong POST body: %+v", gotBody)
	}
}

func TestDecisionSupersedeCommandRejectsBlankInputs(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"decision", "supersede"})
	if err != nil {
		t.Fatal(err)
	}
	_ = cmd.Flags().Set("by-decision", "   ")
	_ = cmd.Flags().Set("reason", "Valid reason")
	if err := cmd.RunE(cmd, []string{"11111111-1111-4111-8111-111111111111"}); err == nil {
		t.Fatal("expected error for blank --by-decision")
	}
	_ = cmd.Flags().Set("by-decision", "22222222-2222-4222-8222-222222222222")
	_ = cmd.Flags().Set("reason", "   ")
	if err := cmd.RunE(cmd, []string{"11111111-1111-4111-8111-111111111111"}); err == nil {
		t.Fatal("expected error for blank --reason")
	}
}

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/cli"
)

func TestDecisionJevAnswerFlags(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"decision", "jev-answer"})
	if err != nil || cmd.Name() != "jev-answer" {
		t.Fatalf("decision jev-answer command missing: %v", err)
	}
	for _, flag := range []string{"request", "option", "confidence", "output"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Fatalf("decision jev-answer lacks --%s", flag)
		}
	}
}

func TestDecisionJevAnswerCommandSuccessAndDoubleCallExit3(t *testing.T) {
	var calls atomic.Int32
	var gotPath string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "comment-1", "content": "> Chose: Option A (Jev for owner, confidence 0.85)"})
			return
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "jev_answer_refused: request is not open", "code": "jev_answer_refused"})
	}))
	defer server.Close()

	t.Setenv("MULTICA_SERVER_URL", server.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")

	cmd, _, _ := rootCmd.Find([]string{"decision", "jev-answer"})
	_ = cmd.Flags().Set("request", "req-123")
	_ = cmd.Flags().Set("option", "Option A")
	_ = cmd.Flags().Set("confidence", "0.85")
	_ = cmd.Flags().Set("output", "json")

	out, err := captureStdout(t, func() error { return cmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	if gotPath != "POST /api/decisions/req-123/jev-answer" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotBody["option"] != "Option A" || gotBody["confidence"] != 0.85 {
		t.Fatalf("body = %+v", gotBody)
	}
	if !strings.Contains(out, "comment-1") {
		t.Fatalf("stdout = %q", out)
	}

	err2 := cmd.RunE(cmd, nil)
	if err2 == nil {
		t.Fatal("second call succeeded, want permanent refusal")
	}
	if code := cli.ExitCodeFor(err2); code != 3 {
		t.Fatalf("second call exit code = %d, want 3 (%v)", code, err2)
	}
}

func TestDecisionJevAnswerExitCodes(t *testing.T) {
	t.Run("permanent_refusal_exits_3", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "jev_answer_refused: refused", "code": "jev_answer_refused"})
			}))
			t.Setenv("MULTICA_SERVER_URL", server.URL)
			t.Setenv("MULTICA_TOKEN", "mat_test-token")
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
			cmd, _, _ := rootCmd.Find([]string{"decision", "jev-answer"})
			_ = cmd.Flags().Set("request", "req-1")
			_ = cmd.Flags().Set("option", "Option A")
			_ = cmd.Flags().Set("confidence", "0.8")
			err := cmd.RunE(cmd, nil)
			server.Close()
			if code := cli.ExitCodeFor(err); code != 3 {
				t.Fatalf("status %d -> exit code %d, want 3 (%v)", status, code, err)
			}
		}
	})

	t.Run("transient_failures_never_exit_3", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "temporary"})
			}))
			t.Setenv("MULTICA_SERVER_URL", server.URL)
			t.Setenv("MULTICA_TOKEN", "mat_test-token")
			t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
			cmd, _, _ := rootCmd.Find([]string{"decision", "jev-answer"})
			_ = cmd.Flags().Set("request", "req-1")
			_ = cmd.Flags().Set("option", "Option A")
			_ = cmd.Flags().Set("confidence", "0.8")
			err := cmd.RunE(cmd, nil)
			server.Close()
			if err == nil {
				t.Fatalf("status %d succeeded, want transient error", status)
			}
			if code := cli.ExitCodeFor(err); code == 0 || code == 3 {
				t.Fatalf("status %d -> exit code %d, want non-zero and not 3 (%v)", status, code, err)
			}
		}
	})

	t.Run("local_invalid_args_exit_3_without_http", func(t *testing.T) {
		for name, args := range map[string]struct{ req, opt, conf string }{
			"empty_request":   {" ", "Option A", "0.8"},
			"empty_option":    {"req-1", " ", "0.8"},
			"zero_confidence": {"req-1", "Option A", "0"},
			"high_confidence": {"req-1", "Option A", "1.1"},
		} {
			t.Run(name, func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
				}))
				defer server.Close()
				t.Setenv("MULTICA_SERVER_URL", server.URL)
				t.Setenv("MULTICA_TOKEN", "mat_test-token")
				t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
				cmd, _, _ := rootCmd.Find([]string{"decision", "jev-answer"})
				_ = cmd.Flags().Set("request", args.req)
				_ = cmd.Flags().Set("option", args.opt)
				_ = cmd.Flags().Set("confidence", args.conf)
				err := cmd.RunE(cmd, nil)
				if calls.Load() != 0 {
					t.Fatalf("made %d HTTP calls on local invalid input", calls.Load())
				}
				if code := cli.ExitCodeFor(err); code != 3 {
					t.Fatalf("exit code = %d, want 3 (%v)", code, err)
				}
			})
		}
	})
}

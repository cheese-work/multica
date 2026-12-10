package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestAntigravityCompactLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		env  map[string]string
		want int64
	}{
		{nil, 0},
		{map[string]string{}, 0},
		{map[string]string{antigravityAutoCompactEnv: "400000"}, 400000},
		{map[string]string{antigravityAutoCompactEnv: " 250000 "}, 250000},
		{map[string]string{antigravityAutoCompactEnv: "0"}, 0},
		{map[string]string{antigravityAutoCompactEnv: "-5"}, 0},
		{map[string]string{antigravityAutoCompactEnv: "lots"}, 0},
	} {
		if got := antigravityCompactLimit(tc.env); got != tc.want {
			t.Errorf("antigravityCompactLimit(%v) = %d, want %d", tc.env, got, tc.want)
		}
	}
}

func TestAntigravityContextTokensIsLargestStepPrompt(t *testing.T) {
	t.Parallel()
	steps := map[int]TokenUsage{
		1: {InputTokens: 1000, CacheReadTokens: 400, OutputTokens: 9999},
		2: {InputTokens: 100, CacheReadTokens: 500, CacheWriteTokens: 50},
	}
	if got := antigravityContextTokens(steps); got != 1400 {
		t.Fatalf("context tokens = %d, want 1400", got)
	}
	if got := antigravityContextTokens(nil); got != 0 {
		t.Fatalf("empty = %d, want 0", got)
	}
}

// fakeAgyCompactScript streams one DONE step whose prompt is `prompt` tokens
// and records every `conversations` invocation (and its exit code) in $REC.
func fakeAgyCompactScript(prompt string, compactExit int) string {
	return `#!/bin/sh
if [ "$1" = "conversations" ]; then
  printf '%s\n' "$*" >> "$REC"
  exit ` + strconv.Itoa(compactExit) + `
fi
cat <<'JSONL'
{"event":"init","conversation_id":"07a6d8f2-8523-46fc-8fc9-87e630cbe295","init":{}}
{"event":"step_update","step_update":{"conversation_id":"07a6d8f2-8523-46fc-8fc9-87e630cbe295","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"Hi","usage":{"input_tokens":` + prompt + `,"output_tokens":5,"cache_read_tokens":0,"cache_write_tokens":0,"total_tokens":5}}}
{"event":"result","result":{"conversation_id":"07a6d8f2-8523-46fc-8fc9-87e630cbe295","status":"SUCCESS","response":"Hi"}}
JSONL
exit 0
`
}

func runAntigravityCompactTurn(t *testing.T, prompt string, compactExit int, limit string) (Result, string) {
	t.Helper()
	dir := t.TempDir()
	rec := filepath.Join(dir, "rec")
	fakePath := filepath.Join(dir, "agy")
	writeTestExecutable(t, fakePath, []byte(fakeAgyCompactScript(prompt, compactExit)))
	env := map[string]string{"REC": rec}
	if limit != "" {
		env[antigravityAutoCompactEnv] = limit
	}
	backend, err := New("antigravity", Config{ExecutablePath: fakePath, Logger: quietAntigravityLogger(), Env: env})
	if err != nil {
		t.Fatal(err)
	}
	session, err := backend.Execute(context.Background(), "p", ExecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for range session.Messages {
	}
	result := <-session.Result
	got, _ := os.ReadFile(rec)
	return result, string(got)
}

func TestAntigravityAutoCompactRunsAtThreshold(t *testing.T) {
	t.Parallel()
	result, rec := runAntigravityCompactTurn(t, "400000", 0, "400000")
	if result.Status != "completed" {
		t.Fatalf("status = %q (%s)", result.Status, result.Error)
	}
	if !strings.Contains(rec, "conversations compact --yes 07a6d8f2-8523-46fc-8fc9-87e630cbe295") {
		t.Fatalf("compact not invoked for the conversation; recorded %q", rec)
	}
}

func TestAntigravityAutoCompactNoopBelowThreshold(t *testing.T) {
	t.Parallel()
	result, rec := runAntigravityCompactTurn(t, "399999", 0, "400000")
	if result.Status != "completed" || rec != "" {
		t.Fatalf("status %q, recorded %q; want completed with no compact call", result.Status, rec)
	}
}

func TestAntigravityAutoCompactNoopWithoutLimit(t *testing.T) {
	t.Parallel()
	_, rec := runAntigravityCompactTurn(t, "900000", 0, "")
	if rec != "" {
		t.Fatalf("compact ran with no limit configured: %q", rec)
	}
}

func TestAntigravityAutoCompactFailureNeverFailsTheRun(t *testing.T) {
	t.Parallel()
	result, rec := runAntigravityCompactTurn(t, "500000", 1, "400000")
	if rec == "" {
		t.Fatal("compact was not attempted")
	}
	if result.Status != "completed" || result.Output != "Hi" || result.Error != "" {
		t.Fatalf("a compact failure changed the run: status %q output %q error %q", result.Status, result.Output, result.Error)
	}
}

// A turn that fails after completed steps already reached the limit leaves an
// oversized conversation; the next resume would fail again, so compact it too.
func TestAntigravityAutoCompactRunsAfterFailedTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rec := filepath.Join(dir, "rec")
	fakePath := filepath.Join(dir, "agy")
	writeTestExecutable(t, fakePath, []byte(`#!/bin/sh
if [ "$1" = "conversations" ]; then printf '%s\n' "$*" >> "$REC"; exit 0; fi
cat <<'JSONL'
{"event":"step_update","step_update":{"conversation_id":"07a6d8f2-8523-46fc-8fc9-87e630cbe295","step_index":2,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":450000,"output_tokens":5,"total_tokens":5}}}
{"event":"result","result":{"conversation_id":"07a6d8f2-8523-46fc-8fc9-87e630cbe295","status":"ERROR","error":"context window exceeded"}}
JSONL
exit 1
`))
	backend, err := New("antigravity", Config{ExecutablePath: fakePath, Logger: quietAntigravityLogger(),
		Env: map[string]string{"REC": rec, antigravityAutoCompactEnv: "400000"}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := backend.Execute(context.Background(), "p", ExecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for range session.Messages {
	}
	result := <-session.Result
	if result.Status != "failed" {
		t.Fatalf("status = %q, want failed", result.Status)
	}
	got, _ := os.ReadFile(rec)
	if !strings.Contains(string(got), "conversations compact --yes 07a6d8f2-8523-46fc-8fc9-87e630cbe295") {
		t.Fatalf("failed turn at 450k was not compacted; recorded %q", got)
	}
}

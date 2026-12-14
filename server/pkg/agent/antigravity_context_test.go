package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

const agyContextConv = "07a6d8f2-8523-46fc-8fc9-87e630cbe295"

func TestAntigravityLatestStepContextUsesHighestStepWithPrompt(t *testing.T) {
	t.Parallel()
	steps := map[int]TokenUsage{
		1: {InputTokens: 9000, CacheReadTokens: 1000},
		3: {InputTokens: 100, CacheReadTokens: 2000, CacheWriteTokens: 50, OutputTokens: 7},
		4: {OutputTokens: 12}, // no prompt tokens: must be skipped
	}
	if got := antigravityLatestStepContext(steps); got != 2150 {
		t.Fatalf("latest step context = %d, want 2150", got)
	}
	if got := antigravityLatestStepContext(nil); got != 0 {
		t.Fatalf("empty = %d, want 0", got)
	}
}

func TestAntigravityContextWindow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model string
		want  int64
	}{
		{"gemini-4-pro", 1_000_000},
		{"gemini-3.1-pro-high", 1_000_000},
		{"Gemini 3.5 Flash (High)", 1_000_000},
		{"MODEL_GOOGLE_GEMINI_3_PRO", 1_000_000},
		{"claude-opus-4-7", 200_000},
		{"Claude Sonnet 4.6 (Thinking)", 200_000},
		{"claude-opus-4-7[1m]", 1_000_000},
		{"unknown", 1_000_000}, // no model named anywhere: agy's default Gemini model
		{"", 1_000_000},
		{"gpt-oss-120b", 0},
	} {
		if got := antigravityContextWindow(tc.model); got != tc.want {
			t.Errorf("antigravityContextWindow(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}
}

func TestReadAntigravityTranscriptContext(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	if err := os.WriteFile(logPath, []byte("I0630 14:19:40.582492 1 common.go:156] CLI app data directory: "+appDataDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedAntigravityTranscript(t, appDataDir, agyContextConv, []string{
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","step_index":0,"content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":1,"content":null,"input_tokens":5000,"cache_read_tokens":100,"output_tokens":3}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":3,"content":"ok","input_tokens":40,"cache_read_tokens":7000,"cache_write_tokens":60,"output_tokens":9}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"IN_PROGRESS","step_index":4,"input_tokens":99999}`,
		`{"type":"VIEW_FILE","source":"MODEL","status":"DONE","step_index":5,"input_tokens":88888}`,
	})
	if got := readAntigravityTranscriptContext(logPath, agyContextConv); got != 7100 {
		t.Fatalf("transcript context = %d, want 7100 (last DONE planner response)", got)
	}
	if got := readAntigravityTranscriptContext(logPath, "ffffffff-0000-0000-0000-000000000000"); got != 0 {
		t.Fatalf("unknown conversation = %d, want 0", got)
	}
	if got := readAntigravityTranscriptContext("", agyContextConv); got != 0 {
		t.Fatalf("empty log path = %d, want 0", got)
	}
}

// A resumed turn that recorded no usage must not report an earlier turn's.
func TestReadAntigravityTranscriptContextIgnoresEarlierTurns(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agy.log")
	if err := os.WriteFile(logPath, []byte("I0630 14:19:40.582492 1 common.go:156] CLI app data directory: "+appDataDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedAntigravityTranscript(t, appDataDir, agyContextConv, []string{
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","step_index":0,"content":"first"}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":1,"content":"a","input_tokens":5000,"cache_read_tokens":100}`,
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","step_index":2,"content":"second"}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":3,"content":"b"}`,
	})
	if got := readAntigravityTranscriptContext(logPath, agyContextConv); got != 0 {
		t.Fatalf("context = %d, want 0 (current turn recorded no usage)", got)
	}
}

func runAntigravityContextTurn(t *testing.T, script string, env map[string]string, opts ExecOptions) Result {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixture is POSIX-only")
	}
	fakePath := filepath.Join(t.TempDir(), "agy")
	writeTestExecutable(t, fakePath, []byte(script))
	backend, err := New("antigravity", Config{ExecutablePath: fakePath, Logger: quietAntigravityLogger(), Env: env})
	if err != nil {
		t.Fatal(err)
	}
	session, err := backend.Execute(context.Background(), "p", opts)
	if err != nil {
		t.Fatal(err)
	}
	for range session.Messages {
	}
	return <-session.Result
}

func agyInitLine(model string) string {
	return `{"event":"init","conversation_id":"` + agyContextConv + `","init":{"model":"` + model + `"}}`
}

func agyStepLine(step int, in, read, write int) string {
	return `{"event":"step_update","step_update":{"conversation_id":"` + agyContextConv + `","step_index":` + strconv.Itoa(step) +
		`,"state":"DONE","step_type":"agent_response","text_delta":"Hi","usage":{"input_tokens":` + strconv.Itoa(in) +
		`,"output_tokens":5,"cache_read_tokens":` + strconv.Itoa(read) + `,"cache_write_tokens":` + strconv.Itoa(write) + `,"total_tokens":5}}}`
}

// The context meter needs the LAST model call's prompt size and the model's
// window, like claude.go and codex.go report.
func TestAntigravityExecuteReportsLatestStepContext(t *testing.T) {
	t.Parallel()
	script := "#!/bin/sh\ncat <<'JSONL'\n" +
		agyInitLine("gemini-4-pro") + "\n" +
		agyStepLine(1, 9000, 1000, 0) + "\n" +
		agyStepLine(3, 100, 2000, 50) + "\n" +
		`{"event":"result","result":{"conversation_id":"` + agyContextConv + `","status":"SUCCESS","response":"Hi"}}` + "\nJSONL\nexit 0\n"
	result := runAntigravityContextTurn(t, script, nil, ExecOptions{})
	tokens, window := resultContext(t, result)
	if tokens != 2150 || window != 1_000_000 {
		t.Fatalf("context = %d of %d, want 2150 of 1000000", tokens, window)
	}
}

func TestAntigravityExecuteReportsClaudeWindow(t *testing.T) {
	t.Parallel()
	script := "#!/bin/sh\ncat <<'JSONL'\n" +
		agyInitLine("claude-opus-4-7") + "\n" +
		agyStepLine(2, 100, 400, 0) + "\n" +
		`{"event":"result","result":{"conversation_id":"` + agyContextConv + `","status":"SUCCESS","response":"Hi"}}` + "\nJSONL\nexit 0\n"
	result := runAntigravityContextTurn(t, script, nil, ExecOptions{})
	tokens, window := resultContext(t, result)
	if tokens != 500 || window != 200_000 {
		t.Fatalf("context = %d of %d, want 500 of 200000", tokens, window)
	}
}

// Print-mode turns recovered from the transcript carry no step usage on
// stdout; the context size then comes from the last planner response.
func TestAntigravityExecuteContextFallsBackToTranscript(t *testing.T) {
	t.Parallel()
	appDataDir := t.TempDir()
	seedAntigravityTranscript(t, appDataDir, agyContextConv, []string{
		`{"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","step_index":0,"content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":1,"content":"Recovered","input_tokens":30,"cache_read_tokens":8000,"cache_write_tokens":70}`,
	})
	script := `#!/bin/sh
log=""
while [ $# -gt 0 ]; do
  case "$1" in
    --log-file) log="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'I0630 14:19:40.582492 1 common.go:156] CLI app data directory: %s\n' "$APPDATA_DIR" >> "$log"
printf 'I0630 14:19:46.755801 1 printmode.go:179] Print mode: conversation=` + agyContextConv + `, sending message\n' >> "$log"
printf 'I0630 14:19:47.000000 1 x.go:1] Propagating selected model override to backend: label="Gemini 3.1 Pro (High)"\n' >> "$log"
exit 0
`
	result := runAntigravityContextTurn(t, script, map[string]string{"APPDATA_DIR": appDataDir}, ExecOptions{})
	if result.Output != "Recovered" {
		t.Fatalf("output = %q, want recovered transcript text", result.Output)
	}
	tokens, window := resultContext(t, result)
	if tokens != 8100 || window != 1_000_000 {
		t.Fatalf("context = %d of %d, want 8100 of 1000000", tokens, window)
	}
}

// A turn that compacted the conversation must not report the stale pre-compact
// prompt size; both fields stay unknown until the next turn.
func TestAntigravityExecuteDropsContextAfterCompaction(t *testing.T) {
	t.Parallel()
	script := "#!/bin/sh\nif [ \"$1\" = \"conversations\" ]; then exit 0; fi\ncat <<'JSONL'\n" +
		agyInitLine("gemini-4-pro") + "\n" +
		agyStepLine(2, 450000, 0, 0) + "\n" +
		`{"event":"result","result":{"conversation_id":"` + agyContextConv + `","status":"SUCCESS","response":"Hi"}}` + "\nJSONL\nexit 0\n"
	result := runAntigravityContextTurn(t, script, map[string]string{antigravityAutoCompactEnv: "400000"}, ExecOptions{})
	if tokens, window := resultContext(t, result); tokens != 0 || window != 0 {
		t.Fatalf("context after compaction = %d of %d, want unknown (0 of 0)", tokens, window)
	}
}

// A failed compaction leaves the conversation as it was, so the size stays.
func TestAntigravityExecuteKeepsContextWhenCompactionFails(t *testing.T) {
	t.Parallel()
	script := "#!/bin/sh\nif [ \"$1\" = \"conversations\" ]; then exit 1; fi\ncat <<'JSONL'\n" +
		agyInitLine("gemini-4-pro") + "\n" +
		agyStepLine(2, 450000, 0, 0) + "\n" +
		`{"event":"result","result":{"conversation_id":"` + agyContextConv + `","status":"SUCCESS","response":"Hi"}}` + "\nJSONL\nexit 0\n"
	result := runAntigravityContextTurn(t, script, map[string]string{antigravityAutoCompactEnv: "400000"}, ExecOptions{})
	if tokens, window := resultContext(t, result); tokens != 450000 || window != 1_000_000 {
		t.Fatalf("context = %d of %d, want 450000 of 1000000", tokens, window)
	}
}

// No model in init, log or options: agy runs its default Gemini model.
func TestAntigravityExecuteReportsDefaultModelWindow(t *testing.T) {
	t.Parallel()
	script := "#!/bin/sh\ncat <<'JSONL'\n" +
		agyStepLine(2, 300, 200, 0) + "\n" +
		`{"event":"result","result":{"conversation_id":"` + agyContextConv + `","status":"SUCCESS","response":"Hi"}}` + "\nJSONL\nexit 0\n"
	result := runAntigravityContextTurn(t, script, nil, ExecOptions{})
	if tokens, window := resultContext(t, result); tokens != 500 || window != 1_000_000 {
		t.Fatalf("context = %d of %d, want 500 of 1000000", tokens, window)
	}
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuiltCLIRefusesAgentInlineCommentBeforeHTTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows built-CLI receipt is collected on the Windows lane")
	}

	var mu sync.Mutex
	var requests int
	var posts []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			posts = append(posts, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"comment-test","content":"file-body"}`))
			return
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"issue-test","identifier":"MUL-1"}`))
	}))
	defer server.Close()

	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test source")
	}
	root := filepath.Dir(source)
	bin := filepath.Join(t.TempDir(), "multica")
	moduleRoot := filepath.Join(root, "..", "..")
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", bin, "./cmd/multica")
	build.Dir = moduleRoot
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI from %s: %v\n%s", moduleRoot, err, output)
	}

	policyPath := filepath.Join(t.TempDir(), "policy.json")
	policy := `{"version":1,"plugins":[{"name":"comment-content-file","match":{"tool":"multica","subcommand":["issue","comment","add"]},"action":"deny","builtin":"multica-comment"}]}`
	if err := os.WriteFile(policyPath, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(policy))

	for _, output := range []string{"json", "table"} {
		t.Run(output, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			work := t.TempDir()
			logPath := filepath.Join(work, "guard.log")
			cmd := exec.CommandContext(ctx, bin, "issue", "comment", "add", "MUL-1", "--content", "inline-sensitive-sentinel", "--output", output)
			cmd.Dir = work
			cmd.Stdin = strings.NewReader("stdin-sentinel")
			cmd.Env = append(os.Environ(),
				"MULTICA_SERVER_URL="+server.URL,
				"MULTICA_WORKSPACE_ID=ws-test",
				"MULTICA_TOKEN=mat_test-task-token",
				"MULTICA_TASK_ID=task-test",
				"MULTICA_AGENT_ID=agent-test",
				"MULTICA_TASK_CONFIG_ROOT="+t.TempDir(),
				"MULTICA_GUARD_POLICY="+policyPath,
				"MULTICA_GUARD_POLICY_SHA256="+hex.EncodeToString(sum[:]),
				"MULTICA_GUARD_LOG="+logPath,
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			runErr := cmd.Run()
			if runErr == nil || exitCode(runErr) != 1 {
				t.Fatalf("exit error = %v, want exit code 1", runErr)
			}
			if got := stdout.String(); got != "" {
				t.Fatalf("stdout = %q, want empty", got)
			}
			mu.Lock()
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 0 {
				t.Fatalf("HTTP requests = %d, want zero", gotRequests)
			}
			line := strings.SplitN(stderr.String(), "\n", 2)[0]
			var diagnostic map[string]any
			if err := json.Unmarshal([]byte(line), &diagnostic); err != nil {
				t.Fatalf("first stderr line is not JSON: %q (%v)", line, err)
			}
			if diagnostic["rule_id"] != "cli.comment.content_file_required" {
				t.Fatalf("rule_id = %#v, want stable comment-content rule", diagnostic["rule_id"])
			}
			fix, _ := diagnostic["fix"].(string)
			if !strings.HasPrefix(fix, `"$MULTICA_CLI_PATH" issue comment add`) {
				t.Fatalf("fix = %q, want runnable CLI invocation", fix)
			}
			if strings.Contains(stderr.String(), "inline-sensitive-sentinel") || strings.Contains(stderr.String(), "mat_test-task-token") {
				t.Fatalf("stderr leaked comment content or token: %q", stderr.String())
			}
			logs, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"inline-sensitive-sentinel", "mat_test-task-token", work, "--content"} {
				if strings.Contains(string(logs), secret) {
					t.Fatalf("guard log leaked %q: %s", secret, logs)
				}
			}
		})
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdinCmd := exec.CommandContext(context.Background(), bin, "issue", "comment", "add", "MUL-1", "--content-stdin")
	stdinCmd.Dir = t.TempDir()
	stdinCmd.Stdin = stdinR
	stdinCmd.Env = commentGateTestEnv(server.URL, policyPath, hex.EncodeToString(sum[:]))
	var stdinOut, stdinErr bytes.Buffer
	stdinCmd.Stdout, stdinCmd.Stderr = &stdinOut, &stdinErr
	stdinDone := make(chan error, 1)
	go func() { stdinDone <- stdinCmd.Run() }()
	select {
	case runErr := <-stdinDone:
		_ = stdinW.Close()
		_ = stdinR.Close()
		if runErr == nil || exitCode(runErr) != 1 {
			t.Fatalf("stdin refusal exit error = %v, want exit code 1", runErr)
		}
	case <-time.After(5 * time.Second):
		_ = stdinCmd.Process.Kill()
		_ = stdinW.Close()
		_ = stdinR.Close()
		<-stdinDone
		t.Fatal("stdin refusal blocked while stdin remained open")
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if stdinOut.Len() != 0 || gotRequests != 0 {
		t.Fatalf("stdin refusal stdout=%q, requests=%d; want empty stdout and zero HTTP requests", stdinOut.String(), gotRequests)
	}

	mixed := exec.Command(bin, "issue", "comment", "add", "MUL-1", "--content-file", "reply.md", "--content", "inline-sensitive-sentinel")
	mixed.Dir = t.TempDir()
	mixed.Env = commentGateTestEnv(server.URL, policyPath, hex.EncodeToString(sum[:]))
	var mixedOut, mixedErr bytes.Buffer
	mixed.Stdout, mixed.Stderr = &mixedOut, &mixedErr
	if runErr := mixed.Run(); runErr == nil || exitCode(runErr) != 1 {
		t.Fatalf("mixed input exit error = %v, want exit code 1", runErr)
	}
	mu.Lock()
	gotRequests = requests
	mu.Unlock()
	if mixedOut.Len() != 0 || gotRequests != 0 {
		t.Fatalf("mixed refusal stdout=%q, requests=%d; want empty stdout and zero HTTP requests", mixedOut.String(), gotRequests)
	}

	for _, policyCase := range []struct {
		name   string
		data   []byte
		digest string
	}{
		{name: "corrupt", data: []byte("{"), digest: func() string { sum := sha256.Sum256([]byte("{")); return hex.EncodeToString(sum[:]) }()},
		{name: "missing", data: nil, digest: strings.Repeat("a", 64)},
		{name: "digest mismatch", data: []byte(policy), digest: strings.Repeat("0", 64)},
	} {
		t.Run("file-only-policy-"+policyCase.name, func(t *testing.T) {
			badPolicy := filepath.Join(t.TempDir(), "policy.json")
			if policyCase.name != "missing" {
				if err := os.WriteFile(badPolicy, policyCase.data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			work := t.TempDir()
			bodyPath := filepath.Join(work, "reply.md")
			if err := os.WriteFile(bodyPath, []byte("file-body"), 0o600); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			before := len(posts)
			mu.Unlock()
			cmd := exec.Command(bin, "issue", "comment", "add", "MUL-1", "--content-file", bodyPath, "--parent", "parent-test", "--output", "json")
			cmd.Dir = work
			cmd.Env = commentGateTestEnv(server.URL, badPolicy, policyCase.digest)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if runErr := cmd.Run(); runErr != nil {
				t.Fatalf("file-only delivery failed: %v; stderr=%q", runErr, stderr.String())
			}
			if !json.Valid(stdout.Bytes()) || stderr.Len() != 0 {
				t.Fatalf("stdout=%q validJSON=%v stderr=%q", stdout.String(), json.Valid(stdout.Bytes()), stderr.String())
			}
			mu.Lock()
			gotPosts := append([]map[string]any(nil), posts[before:]...)
			mu.Unlock()
			if len(gotPosts) != 1 || gotPosts[0]["content"] != "file-body" || gotPosts[0]["parent_id"] != "parent-test" {
				t.Fatalf("POSTs = %#v; want one file-body POST with parent", gotPosts)
			}
		})
	}
}

func commentGateTestEnv(serverURL, policyPath, digest string) []string {
	return append(os.Environ(),
		"MULTICA_SERVER_URL="+serverURL,
		"MULTICA_WORKSPACE_ID=ws-test",
		"MULTICA_TOKEN=mat_test-task-token",
		"MULTICA_TASK_ID=task-test",
		"MULTICA_AGENT_ID=agent-test",
		"MULTICA_TASK_CONFIG_ROOT="+os.TempDir(),
		"MULTICA_GUARD_POLICY="+policyPath,
		"MULTICA_GUARD_POLICY_SHA256="+digest,
	)
}

func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

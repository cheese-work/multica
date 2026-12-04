package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestBuiltCLIRefusesAgentInlineCommentBeforeHTTP(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows built-CLI receipt is collected on the Windows lane")
	}

	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	}))
	defer server.Close()

	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test source")
	}
	root := filepath.Dir(source)
	bin := filepath.Join(t.TempDir(), "multica")
	moduleRoot := filepath.Clean(filepath.Join(root, "../.."))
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
			if runErr == nil {
				t.Fatal("built CLI accepted inline comment input from an agent task")
			}
			if got := stdout.String(); got != "" {
				t.Fatalf("stdout = %q, want empty", got)
			}
			if requests != 0 {
				t.Fatalf("HTTP requests = %d, want zero", requests)
			}
			line := strings.SplitN(stderr.String(), "\n", 2)[0]
			var diagnostic map[string]any
			if err := json.Unmarshal([]byte(line), &diagnostic); err != nil {
				t.Fatalf("first stderr line is not JSON: %q (%v)", line, err)
			}
			if diagnostic["rule_id"] != "cli.comment.content_file_required" {
				t.Fatalf("rule_id = %#v, want stable comment-content rule", diagnostic["rule_id"])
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
}

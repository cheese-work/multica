package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

func TestRefuseAgentInlineCommentBeforeResolution(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TOKEN", "mat_test-task-token")
	policy := `{"version":1,"plugins":[{"name":"comment-content-file","match":{"tool":"multica","subcommand":["issue","comment","add"]},"action":"deny","builtin":"multica-comment"}]}`
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(policy))
	t.Setenv("MULTICA_GUARD_POLICY", policyPath)
	t.Setenv("MULTICA_GUARD_POLICY_SHA256", hex.EncodeToString(sum[:]))
	cmd := newIssueCommentAddTestCmd()
	if err := cmd.Flags().Set("content", ""); err != nil {
		t.Fatal(err)
	}
	err := runIssueCommentAdd(cmd, []string{"TST-1"})
	if err == nil {
		t.Fatal("runIssueCommentAdd() accepted the comment body")
	}
	var userMessage *cli.UserMessageError
	if !errors.As(err, &userMessage) {
		t.Fatalf("refusal error = %T, want cli.UserMessageError", err)
	}
	if got := cli.FormatError(err, false); !json.Valid([]byte(got)) {
		t.Fatalf("formatted refusal is not one JSON object: %q", got)
	}
	line := strings.SplitN(userMessage.Msg, "\n", 2)[0]
	if !strings.Contains(line, `"rule_id":"cli.comment.content_file_required"`) || strings.Contains(line, "test-task-token") {
		t.Fatalf("unexpected refusal diagnostic: %q", line)
	}
}

func TestAgentCommentClassificationUsesTaskTokenWithoutProfile(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")
	t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
	t.Setenv("MULTICA_WORKDIR", "")
	t.Setenv("MULTICA_TOKEN", "mat_explicit-task-token")
	cmd := newIssueCommentAddTestCmd()
	if !agentCommentTask(cmd) {
		t.Fatal("task-token prefix did not classify agent comment")
	}
	t.Setenv("MULTICA_TOKEN", "mul_member-token")
	if agentCommentTask(cmd) {
		t.Fatal("member token classified as agent without task identity")
	}
}

func TestHumanCommentClassificationDoesNotReadProfile(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv("MULTICA_DAEMON_PORT", "")
	t.Setenv("MULTICA_TOKEN", "")
	cmd := newIssueCommentAddTestCmd()
	if agentCommentTask(cmd) {
		t.Fatal("human context classified as agent")
	}
}

func TestCommentGateRequiresExplicitPolicyAndHonorsShadow(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TOKEN", "mat_task")
	t.Setenv("MULTICA_GUARD_POLICY", "")
	cmd := newIssueCommentAddTestCmd()
	if err := cmd.Flags().Set("content", "inline"); err != nil {
		t.Fatal(err)
	}
	if err := refuseAgentInlineComment(cmd, []string{"TST-1"}); err != nil {
		t.Fatal("fresh-workspace policy did not stay off")
	}
	cmd.SetErr(&bytes.Buffer{})
	policy := `{"version":1,"plugins":[{"name":"comment-content-file","match":{"tool":"multica","subcommand":["issue","comment","add"]},"action":"shadow","builtin":"multica-comment"}]}`
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(policy))
	t.Setenv("MULTICA_GUARD_POLICY", policyPath)
	t.Setenv("MULTICA_GUARD_POLICY_SHA256", hex.EncodeToString(sum[:]))
	if err := refuseAgentInlineComment(cmd, []string{"TST-1"}); err != nil {
		t.Fatal("shadow policy refused inline content")
	}
}

func TestCommentGateRefusesEveryExplicitInlineAndStdinSource(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TOKEN", "mat_task")
	policy := `{"version":1,"plugins":[{"name":"comment-content-file","match":{"tool":"multica","subcommand":["issue","comment","add"]},"action":"deny","builtin":"multica-comment"}]}`
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(policy))
	t.Setenv("MULTICA_GUARD_POLICY", policyPath)
	t.Setenv("MULTICA_GUARD_POLICY_SHA256", hex.EncodeToString(sum[:]))

	cases := map[string]func(*testing.T, *cobra.Command){
		"empty inline": func(t *testing.T, cmd *cobra.Command) { _ = cmd.Flags().Set("content", "") },
		"repeated inline": func(t *testing.T, cmd *cobra.Command) {
			_ = cmd.Flags().Set("content", "first-sensitive")
			_ = cmd.Flags().Set("content", "second-sensitive")
		},
		"stdin": func(t *testing.T, cmd *cobra.Command) { _ = cmd.Flags().Set("content-stdin", "true") },
		"mixed file and stdin": func(t *testing.T, cmd *cobra.Command) {
			_ = cmd.Flags().Set("content-file", "reply.md")
			_ = cmd.Flags().Set("content-stdin", "true")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			cmd := newIssueCommentAddTestCmd()
			setup(t, cmd)
			if err := refuseAgentInlineComment(cmd, []string{"TST-1"}); err == nil {
				t.Fatal("explicit prohibited source was not refused")
			}
		})
	}
}

func TestCommentInputLogIsRedactedAndBestEffort(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TOKEN", "mat_sensitive-token")
	cmd := newIssueCommentAddTestCmd()
	_ = cmd.Flags().Set("content", "body-sensitive")
	logPath := filepath.Join(t.TempDir(), "guard.log")
	t.Setenv("MULTICA_GUARD_LOG", logPath)
	log := newCommentInputLog(cmd, []string{"TST-1"})
	log.record("refused", "refused")
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"body-sensitive", "mat_sensitive-token", "--content", "reply.md"} {
		if strings.Contains(string(contents), secret) {
			t.Fatalf("guard log contains %q: %s", secret, contents)
		}
	}
	if !strings.Contains(string(contents), `"action":"refused"`) || !strings.Contains(string(contents), "phase=refused") {
		t.Fatalf("guard log lacks refusal metadata: %s", contents)
	}
	t.Setenv("MULTICA_GUARD_LOG", filepath.Join(t.TempDir(), "missing", "guard.log"))
	newCommentInputLog(cmd, []string{"TST-1"}).record("pass", "posted")
}

func TestCommentFixArgvPreservesSafeFlagsAndQuotesHostileValues(t *testing.T) {
	cmd := newIssueCommentAddTestCmd()
	cmd.Flags().StringArray("excerpt", nil, "")
	cmd.Flags().String("token", "", "")
	_ = cmd.Flags().Set("parent", `x';$(touch nope)`)
	_ = cmd.Flags().Set("attachment", `./screen one.png`)
	_ = cmd.Flags().Set("excerpt", "body-must-not-be-copied")
	_ = cmd.Flags().Set("token", "credential-must-not-be-copied")

	argv := appendSafeCommentFlags(cmd, []string{"issue", "comment", "add", "TST-1", "--content-file", "./reply.md"})
	joined := strings.Join(argv, " ")
	if strings.Contains(joined, "excerpt") || strings.Contains(joined, "body-must-not-be-copied") || strings.Contains(joined, "credential-must-not-be-copied") {
		t.Fatalf("unsafe argument preserved: %q", joined)
	}
	if !strings.Contains(joined, `--parent x';$(touch nope)`) || !strings.Contains(joined, `--attachment ./screen one.png`) {
		t.Fatalf("safe routing/attachment flags missing: %q", joined)
	}
	quoted := quoteCommentCommand(argv)
	if !strings.Contains(quoted, `\'`) || !strings.Contains(quoted, `'./screen one.png'`) {
		t.Fatalf("hostile values were not shell-quoted literally: %q", quoted)
	}
	fix := `"$MULTICA_CLI_PATH" ` + quoteCommentCommand(argv)
	if !strings.HasPrefix(fix, `"$MULTICA_CLI_PATH" issue comment add`) {
		t.Fatalf("fix does not start with the runnable CLI invocation: %q", fix)
	}
}

func TestFileOnlyAndBodylessDecisionInputsPassEvenWithUnverifiablePolicy(t *testing.T) {
	t.Setenv("MULTICA_AGENT_ID", "agent-test")
	t.Setenv("MULTICA_TASK_ID", "task-test")
	t.Setenv("MULTICA_TOKEN", "mat_task")
	badPolicy := filepath.Join(t.TempDir(), "missing-policy.json")
	t.Setenv("MULTICA_GUARD_POLICY", badPolicy)
	t.Setenv("MULTICA_GUARD_POLICY_SHA256", strings.Repeat("0", 64))

	fileCmd := newIssueCommentAddTestCmd()
	_ = fileCmd.Flags().Set("content-file", "reply.md")
	if err := refuseAgentInlineComment(fileCmd, []string{"TST-1"}); err != nil {
		t.Fatal("file-only reporting was blocked by unverifiable policy")
	}
	decisionCmd := newIssueCommentAddTestCmd()
	_ = decisionCmd.Flags().Set("decision-record", "true")
	if err := refuseAgentInlineComment(decisionCmd, []string{"TST-1"}); err != nil {
		t.Fatal("bodyless attested decision record was blocked")
	}
}

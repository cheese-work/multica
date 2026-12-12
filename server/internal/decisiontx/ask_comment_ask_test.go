package decisiontx

import "testing"

// CHE-9902: the comment ask check read agent verdicts, agent handoffs and
// status comments as asks to a person.
func TestCheckCommentAskAllowsAgentComments(t *testing.T) {
	agent := CommentAudience{MentionsAgent: true}
	cases := []struct {
		name     string
		content  string
		audience CommentAudience
	}{
		{"agent handoff with a command", "Run `go test ./internal/handler/...` on the build host and post the output. See docs/setup/runner.md.", agent},
		{"agent handoff with human action none", "Human action: none. Execute scripts/check.sh and report.", agent},
		{"reply under an agent comment", "Run `make test` and report the result.", CommentAudience{ReplyToAgent: true}},
		{"declared no-ask", "Next: run `bash scripts/sweep.sh` and download the report.", CommentAudience{NoAsk: true}},
		{"review verdict with a test file", "Verdict FAIL\nReviewer: reviewer-a\nSHA: 0123456789abcdef0123456789abcdef01234567\n\nFinding: server/internal/handler/ask_guard_comment_test.go does not cover the edit path. Please run `go test ./internal/handler/...` and add the case.", CommentAudience{}},
		{"markdown verdict heading", "## Verdict: PASS\n\nChecked docs/setup/runner.md. Run `go vet ./...` clean.", CommentAudience{}},
		{"status with a command", "Status: build green. Ran `go test ./internal/handler/...` and edited docs/setup/runner.md.", CommentAudience{}},
		{"status sweep with human action none", "## Status sweep\n- ISSUE-1: in_progress, see scripts/sweep.sh\n- Human action: none", CommentAudience{}},
		{"third person mention in a status", "Status: the operator approved the plan. Ran `go test ./...` and edited docs/setup/runner.md.", CommentAudience{}},
		{"sentence opener with a comma", "Handoff to the reviewer.\nNext, run `bash scripts/sweep.sh` and report.", agent},
		{"android component name", "Status: com.example.app/.MainActivity launched; ran `adb logcat`.", CommentAudience{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckCommentAskFor(tc.content, tc.audience); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}

// A comment that asks a person to act still needs a decision request, also
// when it mentions an agent, declares no ask, is a verdict or is a status.
func TestCheckCommentAskStillRefusesPersonAsks(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		audience CommentAudience
	}{
		{"human action required, agent mentioned", "Human action: open Workspace settings → Governed writes and toggle it on.", CommentAudience{MentionsAgent: true}},
		{"human action required, reply to agent", "Human action: open Workspace settings → Governed writes and toggle it on.", CommentAudience{ReplyToAgent: true}},
		{"steps for you", "Steps for you: run `./setup.sh` then paste the token.", CommentAudience{NoAsk: true}},
		{"verdict naming a human action", "Verdict PASS\n\nHuman action: run `bash scripts/setup.sh <token>` to finish.", CommentAudience{}},
		{"status naming owner action", "Status: blocked.\nOwner action: run `bash scripts/setup.sh <token>`.", CommentAudience{}},
		{"status addressing a person by name", "Status: blocked.\nOperator, please run `bash scripts/setup.sh <token>`.", CommentAudience{}},
		{"verdict addressing a person by name", "Verdict PASS\n\nOperator, run `bash scripts/setup.sh <token>` to finish.", CommentAudience{}},
		{"agent mention addressing a person by name", "Operator, please run `bash scripts/setup.sh <token>`. cc the reviewer.", CommentAudience{MentionsAgent: true}},
		{"reply to agent addressing a list item", "- Operator, you need to run `bash scripts/setup.sh <token>`.", CommentAudience{ReplyToAgent: true}},
		{"imperative without an agent audience", "Run `bash scripts/setup.sh <token>` on the host.", CommentAudience{}},
		{"please without an agent audience", "Please run `bash scripts/setup.sh <token>` on the host.", CommentAudience{}},
		{"explicit member audience beats an agent mention", "Run `bash scripts/setup.sh <token>` on the host.", CommentAudience{AsksPerson: true, MentionsAgent: true}},
		{"explicit member audience, agent mention opens the sentence", "[@A](mention://agent/00000000-0000-4000-8000-000000000001) Run `bash scripts/setup.sh <token>` on the host.", CommentAudience{AsksPerson: true, MentionsAgent: true}},
		{"explicit member audience beats a verdict", "Verdict PASS\n\nRun `bash scripts/setup.sh <token>` on the host.", CommentAudience{AsksPerson: true}},
		{"explicit member audience beats a status", "Status: done.\n\nRun `bash scripts/setup.sh <token>` on the host.", CommentAudience{AsksPerson: true, ReplyToAgent: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckCommentAskFor(tc.content, tc.audience); err == nil {
				t.Error("allowed, want refused")
			}
		})
	}
}

func TestCheckCommentAskKeepsOldBehaviour(t *testing.T) {
	if err := CheckCommentAsk("Please open Workspace settings → Delegated governed writes and run bash scripts/setup.sh <token>."); err == nil {
		t.Error("allowed, want refused")
	}
	if err := CheckCommentAsk("Fixed docs/setup/runner.md and ran `go test ./...`."); err != nil {
		t.Errorf("refused a report: %v", err)
	}
}

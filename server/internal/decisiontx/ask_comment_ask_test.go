package decisiontx

import "testing"

// CHE-9902: the comment ask check read agent verdicts, agent handoffs and
// status comments as asks to a person. Each case below was refused in
// production (WE006, 25 Nov 2026, and the CHE-11397/CHE-11398 recurrence of
// 11 Dec 2026).
func TestCheckCommentAskAllowsAgentComments(t *testing.T) {
	agent := CommentAudience{MentionsAgent: true}
	cases := []struct {
		name     string
		content  string
		audience CommentAudience
	}{
		{"agent handoff with a command", "Run `go test ./internal/handler/...` on X99 and post the output. See docs/setup/runner.md.", agent},
		{"agent handoff naming Cheese in the third person", "Cheese approved the plan on 11 Dec. Open server/internal/handler/comment.go and fix line 2106.", agent},
		{"agent handoff with human action none", "Human action: none. Execute scripts/check.sh and report.", agent},
		{"reply under an agent comment", "Run `make test` and report the result.", CommentAudience{ReplyToAgent: true}},
		{"declared no-ask", "Next: run `bash scripts/sweep.sh` and download the report.", CommentAudience{NoAsk: true}},
		{"review verdict with a test file", "Verdict FAIL\nReviewer: x99-terra\nSHA: 0123456789abcdef0123456789abcdef01234567\n\nFinding: server/internal/handler/ask_guard_comment_test.go does not cover the edit path. Please run `go test ./internal/handler/...` and add the case.", CommentAudience{}},
		{"markdown verdict heading", "## Verdict: PASS\n\nChecked docs/setup/runner.md. Run `go vet ./...` clean.", CommentAudience{}},
		{"status sweep with human action none", "Status sweep, 25 Nov.\n- CHE-9402: in_progress\n- Human action: none\nCheese approved the scope earlier.", CommentAudience{}},
		{"android component name", "Report: com.example.app/.MainActivity launched; ran `adb logcat`.", CommentAudience{}},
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
// when it mentions an agent or declares no ask: the person is addressed.
func TestCheckCommentAskStillRefusesPersonAsks(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		audience CommentAudience
	}{
		{"cheese asked to run a command", "Cheese, run `bash scripts/setup.sh <token>` on the host.", CommentAudience{}},
		{"cheese asked, agent mentioned", "Cheese, please run `bash scripts/setup.sh <token>`. cc agent.", CommentAudience{MentionsAgent: true}},
		{"human action required", "Human action: open Workspace settings → Governed writes and toggle it on.", CommentAudience{ReplyToAgent: true}},
		{"steps for you", "Steps for you: run `./setup.sh` then paste the token.", CommentAudience{NoAsk: true}},
		{"imperative without an agent audience", "Run `bash scripts/setup.sh <token>` on the host.", CommentAudience{}},
		{"verdict that asks Cheese", "Verdict PASS\n\nCheese, please run `bash scripts/setup.sh <token>` to finish.", CommentAudience{}},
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
	if err := CheckCommentAsk("Cheese, open Workspace settings → Delegated governed writes and run bash scripts/setup.sh <token>."); err == nil {
		t.Error("allowed, want refused")
	}
	if err := CheckCommentAsk("Fixed docs/setup/runner.md and ran `go test ./...`."); err != nil {
		t.Errorf("refused a report: %v", err)
	}
}

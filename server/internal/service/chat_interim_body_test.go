package service

import (
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/redact"
)

// These tests need no database: they pin that the streamed-block text
// (chatInterimBody) is byte-identical to what the completion path derives from
// the same Output (CHE-12461). Any difference makes matchSingleChatBlock /
// matchConcatenatedChatBlocks miss, and the whole reply is then written twice.

const (
	mermaidReply = "Plan:\n```mermaid\nflowchart LR\n  IF[\"Line 1\\nLine 2\"] --> S0[\"Line 3\\nLine 4\"]\n```"
	latexReply   = `Result: $a \times b \neq 0$ at C:\tools\node_modules and \theta.`
)

// completionBody mirrors writeChatCompletionOutcome + reconcileChatInterimOnCompletion.
func completionBody(output string) string {
	body, _ := splitChatQuickActions(util.DecodeEscapedAgentOutput(output))
	return strings.TrimSpace(redact.Prose(body))
}

func TestChatInterimBodyMatchesCompletionBody(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1B2c3D4e5", 4)
	cases := map[string]string{
		"mermaid backslash-n labels": mermaidReply,
		"latex and windows paths":    latexReply,
		"escaped blob":               `first paragraph\n\nsecond paragraph`,
		"redacted token":             "token is " + secret + " done",
		"plain":                      "just text",
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			if got, want := chatInterimBody(out), completionBody(out); got != want {
				t.Fatalf("chatInterimBody = %q, completion body = %q", got, want)
			}
		})
	}
}

func TestChatInterimBodyPreservesBackslashes(t *testing.T) {
	if got := chatInterimBody(mermaidReply); !strings.Contains(got, `\nLine 2`) || strings.Contains(got, "Line 1\nLine 2") {
		t.Fatalf("mermaid label newline escape was decoded: %q", got)
	}
	if got := chatInterimBody(latexReply); got != latexReply {
		t.Fatalf("latex/path text mutated: %q", got)
	}
}

func TestMatchSingleChatBlockWithBackslashesAndRedaction(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1B2c3D4e5", 4)
	for name, reply := range map[string]string{
		"mermaid": mermaidReply, "latex": latexReply, "redacted": "key " + secret,
	} {
		t.Run(name, func(t *testing.T) {
			blocks := []chatInterimBlock{{seq: 1, text: "Working on it.", sealed: true}, {seq: 3, text: reply}}
			final := completionBody(reply)
			if got := matchSingleChatBlock(blocks, final); got != 1 {
				t.Fatalf("matchSingleChatBlock = %d, want 1", got)
			}
			msgs := selectChatInterimMessages(blocks, final, true)
			if len(msgs) != 1 || msgs[0].body != "Working on it." {
				t.Fatalf("interim msgs = %+v, want only the status block", msgs)
			}
		})
	}
}

func TestMatchConcatenatedChatBlocksWithBackslashesAndRedaction(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1B2c3D4e5", 4)
	first := latexReply + " " + secret
	second := mermaidReply
	blocks := []chatInterimBlock{{seq: 1, text: first, sealed: true}, {seq: 4, text: second}}
	final := completionBody(first + "\n\n" + second)
	if _, _, ok := matchConcatenatedChatBlocks(blocks, final); !ok {
		t.Fatalf("concatenated blocks did not match final %q", final)
	}
}

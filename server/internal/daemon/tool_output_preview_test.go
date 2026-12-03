package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/redact"
)

func fakePrivateKey() string {
	return fakePrivateKeyBegin() + "\n" +
		strings.Join([]string{"MII", strings.Repeat("A", 48)}, "") + "\n" +
		strings.Repeat("-", 5) + "END RSA PRIVATE KEY" + strings.Repeat("-", 5)
}

func fakePrivateKeyBegin() string {
	return strings.Repeat("-", 5) + strings.Join([]string{"BEGIN", "RSA", "PRIVATE", "KEY"}, " ") + strings.Repeat("-", 5)
}

func fakeGitHubToken() string {
	return strings.Join([]string{"gh", "p_", strings.Repeat("a", 36)}, "")
}

func TestToolOutputPreview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, input, want string
		wantTruncated     bool
	}{
		{"empty", "", "", false},
		{"short unicode", "执行完成 😀\n", "执行完成 😀\n", false},
		{"under budget", strings.Repeat("a", 8191), strings.Repeat("a", 8191), false},
		{"exact budget", strings.Repeat("a", 8192), strings.Repeat("a", 8192), false},
		{"over budget", strings.Repeat("a", 8193), strings.Repeat("a", 8192), true},
		{"chinese", strings.Repeat("中", 5000), strings.Repeat("中", 2730), true},
		{"emoji", strings.Repeat("😀", 3000), strings.Repeat("😀", 2048), true},
		// Server-side redaction may expand this input. That is not source truncation.
		{"redaction growth", strings.Repeat("TOKEN=x ", 1024), strings.Repeat("TOKEN=[REDACTED] ", 1024)[:toolOutputPreviewBudget], true},
		{"nul", "before\x00after", "beforeafter", false},
		{"invalid utf8", "a\xffb", "a\uFFFDb", false},
		// Sanitizing this input pushes it past the budget, so the record really
		// does lose bytes — the flag follows the stored preview, not the raw input.
		{"normalization growth", strings.Repeat("a", 8191) + "\xff", strings.Repeat("a", 8191), true},
		{"normalization shrink", strings.Repeat("a", 8191) + "\x00b", strings.Repeat("a", 8191) + "b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, truncated := toolOutputPreview(tt.input)
			if got != tt.want {
				t.Fatalf("preview differs from expected text: got %d bytes, want %d", len(got), len(tt.want))
			}
			if truncated != tt.wantTruncated {
				t.Fatalf("truncated=%v, want %v: the flag must describe whether the stored preview dropped bytes", truncated, tt.wantTruncated)
			}
		})
	}
}

func TestToolOutputPreviewRedactsSecretsBeforeCut(t *testing.T) {
	t.Parallel()
	key := fakePrivateKey()
	tests := []struct {
		name      string
		input     string
		contains  string
		truncated bool
	}{
		{
			name:     "private key inside budget",
			input:    "before\n" + key + "\nafter",
			contains: "[REDACTED PRIVATE KEY]",
		},
		{
			name:      "private key crosses budget",
			input:     strings.Repeat("x", toolOutputPreviewBudget-len(fakePrivateKeyBegin())+1) + key + strings.Repeat("y", 1024),
			contains:  "[REDACTED PRIVATE KEY]",
			truncated: true,
		},
		{
			name:     "unmatched private key begin",
			input:    "before\n" + strings.Join([]string{"-----BEGIN RSA ", "PRIVATE KEY-----", "MII", strings.Repeat("B", 48)}, ""),
			contains: "before\n[REDACTED PRIVATE KEY]",
		},
		{
			name:      "github token crosses budget",
			input:     strings.Repeat("x", toolOutputPreviewBudget-len(fakeGitHubToken())+2) + " " + fakeGitHubToken() + " " + strings.Repeat("y", 128),
			contains:  "[REDACTED GITHUB TOKEN]",
			truncated: true,
		},
		{
			name:     "escaped private key in docker inspect JSON",
			input:    `{"Config":{"Env":"` + strings.ReplaceAll(key, "\n", `\n`) + `"}}`,
			contains: "[REDACTED PRIVATE KEY]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, truncated := toolOutputPreview(tt.input)
			if strings.Contains(got, "MII") || strings.Contains(got, fakeGitHubToken()) {
				t.Fatal("preview retained fake secret material")
			}
			if !strings.Contains(got, tt.contains) {
				t.Fatalf("preview does not contain expected marker: got %d bytes, full output marker present=%v", len(got), strings.Contains(redact.Text(tt.input), tt.contains))
			}
			if truncated != tt.truncated {
				t.Fatalf("truncated=%v, want %v", truncated, tt.truncated)
			}
			if redacted := redact.Text(got); redacted != got {
				t.Fatal("preview redaction is not idempotent")
			}
		})
	}
}

func TestToolOutputPreviewRuneBoundaries(t *testing.T) {
	t.Parallel()
	// Include every cut inside 2-, 3-, and 4-byte runes, plus both exact
	// boundaries. A literal replacement character is valid text to preserve.
	for _, char := range []string{"é", "中", "😀", "\uFFFD"} {
		for kept := 0; kept <= len(char); kept++ {
			t.Run(fmt.Sprintf("%s/%d", char, kept), func(t *testing.T) {
				prefix := strings.Repeat("a", 8192-kept)
				want := prefix
				if kept == len(char) {
					want += char
				}
				got, truncated := toolOutputPreview(prefix + char + "tail")
				if got != want {
					t.Fatalf("cut must retain exactly the complete runes: got %d bytes, want %d", len(got), len(want))
				}
				if !truncated {
					t.Fatal("every cut in this loop drops the tail, so truncated must be true")
				}
			})
		}
	}
}

// Exercise the reporting path: JSON encoding must not repair a split rune by
// inserting replacement characters into an otherwise valid tool result.
func TestExecuteAndDrain_ToolOutputUTF8Boundary(t *testing.T) {
	t.Parallel()
	d, rec := newTranscriptRecorder(t)
	messages := make(chan agent.Message, 1)
	messages <- agent.Message{
		Type: agent.MessageToolResult, Tool: "bash", Output: strings.Repeat("中", 2731),
	}
	close(messages)
	results := make(chan agent.Result, 1)
	results <- agent.Result{Status: "completed"}
	close(results)
	backend := sessionBackend{session: &agent.Session{Messages: messages, Result: results}}

	if _, _, err := d.executeAndDrain(context.Background(), backend, "p", agent.ExecOptions{},
		slog.Default(), "task-utf8-preview", "", new(atomic.Int32)); err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	reported := rec.snapshot()
	if len(reported) != 1 || reported[0].Type != "tool_result" || reported[0].Tool != "bash" {
		t.Fatalf("expected one bash tool_result, got %+v", reported)
	}
	want := strings.Repeat("中", 2730)
	if got := reported[0].Output; got != want {
		t.Fatalf("reported output differs from the complete-rune prefix: got %d bytes, want %d", len(got), len(want))
	}
}

func BenchmarkToolOutputPreview(b *testing.B) {
	for _, tt := range []struct{ name, input string }{
		{"8KiB", strings.Repeat("ordinary log line\n", 512)[:8192]},
		{"300KiBChinese", strings.Repeat("中", 100*1024)},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.SetBytes(int64(len(tt.input)))
			b.ReportAllocs()
			for b.Loop() {
				toolOutputPreview(tt.input)
			}
		})
	}
}

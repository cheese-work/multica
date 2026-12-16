package agent

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// antigravityAutoCompactEnv carries the compaction limit in tokens from the
// server claim (service.AntigravityCompactEnv). Unset, zero or malformed means
// no automatic compaction.
const antigravityAutoCompactEnv = "MULTICA_ANTIGRAVITY_AUTO_COMPACT_TOKENS"

const antigravityCompactTimeout = 2 * time.Minute

func antigravityCompactLimit(env map[string]string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(env[antigravityAutoCompactEnv]), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// antigravityContextTokens is the largest prompt any step of the turn sent:
// input plus cached input. agy reports usage per step, and the last big step
// approximates the conversation's context size.
func antigravityContextTokens(steps map[int]TokenUsage) int64 {
	var largest int64
	for _, u := range steps {
		largest = max(largest, u.InputTokens+u.CacheReadTokens+u.CacheWriteTokens)
	}
	return largest
}

// compactAntigravityConversation shrinks an idle conversation with
// `agy conversations compact`. It only runs after the agy process of the turn
// has exited, so the conversation is idle; agy keeps the original as a backup,
// so a failure or a bad result loses nothing. It never fails the run: every
// outcome is logged with the prompt size that triggered it. It reports whether
// the conversation was actually compacted.
func compactAntigravityConversation(cfg Config, execPath, conversationID string, tokens, limit int64) bool {
	if conversationID == "" || limit <= 0 || tokens < limit {
		return false
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithTimeout(context.Background(), antigravityCompactTimeout)
	defer cancel()
	cmd := cfg.commandAt(execPath).exec(ctx, "conversations", "compact", "--yes", conversationID)
	hideAgentWindow(cmd)
	cmd.Env = buildEnvForConfig(cfg, cfg.Env)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	attrs := []any{"conversation", conversationID, "context_tokens", tokens, "limit_tokens", limit, "duration", time.Since(start).Round(time.Millisecond).String()}
	if err != nil {
		logger.Warn("agy auto-compact failed; conversation left as is", append(attrs, "err", err, "output", strings.TrimSpace(string(out)))...)
		return false
	}
	logger.Info("agy auto-compacted conversation", append(attrs, "output", strings.TrimSpace(string(out)))...)
	return true
}

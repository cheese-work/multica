//go:build !agentintegration

package agent

import (
	"os"
	"path/filepath"
	"strings"
)

// isolateUnitTestCodexHome prevents fake-Codex unit tests from falling back to
// the host user's ~/.codex/sessions directory when CODEX_HOME is unset.
func isolateUnitTestCodexHome() func() {
	if strings.TrimSpace(os.Getenv("CODEX_HOME")) != "" {
		return func() {}
	}
	dir, err := os.MkdirTemp("", "multica-agent-test-codex-home-*")
	if err != nil {
		return func() {}
	}
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return func() {}
	}
	_ = os.Setenv("CODEX_HOME", dir)
	return func() { _ = os.RemoveAll(dir) }
}

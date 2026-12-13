package daemon

import (
	"encoding/json"
	"testing"
)

// claudeStripAttribution decides whether a run's task-local Claude settings
// blank Claude Code's commit/PR attribution. It is off unless the workspace
// opts in, only applies to the claude provider, and never applies to a
// credential-isolated run, whose launch refuses a daemon --settings file.
func TestClaudeStripAttribution(t *testing.T) {
	cases := []struct {
		name      string
		register  bool
		settings  string
		provider  string
		isolation bool
		want      bool
	}{
		{"unknown workspace is off", false, "", "claude", false, false},
		{"absent setting is off", true, `{}`, "claude", false, false},
		{"malformed settings are off", true, `not json`, "claude", false, false},
		{"false is off", true, `{"claude_strip_attribution":false}`, "claude", false, false},
		{"non-bool is off", true, `{"claude_strip_attribution":"yes"}`, "claude", false, false},
		{"true on claude is on", true, `{"claude_strip_attribution":true}`, "claude", false, true},
		{"true on another provider is off", true, `{"claude_strip_attribution":true}`, "codex", false, false},
		{"credential isolation stays off", true, `{"claude_strip_attribution":true}`, "claude", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Daemon{workspaces: make(map[string]*workspaceState)}
			if tc.register {
				d.workspaces["ws"] = newWorkspaceState("ws", nil, "", nil, json.RawMessage(tc.settings))
			}
			task := Task{WorkspaceID: "ws", RequireCredentialIsolation: tc.isolation}
			if got := d.claudeStripAttribution(task, tc.provider); got != tc.want {
				t.Fatalf("claudeStripAttribution(%q, %s, isolation=%v) = %v, want %v",
					tc.settings, tc.provider, tc.isolation, got, tc.want)
			}
		})
	}
}

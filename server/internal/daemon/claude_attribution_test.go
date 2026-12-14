package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// Drives real runTask launches (fresh Prepare and Reuse) against a fake claude
// CLI and reads the task-local --settings file the CLI was handed. This is the
// seam the unit test above cannot see: removing either claudeStripAttribution
// call site in runTask must fail here.
func TestRunTaskClaudeAttributionSettingsHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script agent fixture is POSIX-only")
	}
	cases := []struct {
		name      string
		settings  string
		wantFile  bool // a --settings file is handed to the CLI
		wantBlank bool // ...and it blanks attribution
	}{
		{"setting on blanks attribution", `{"claude_strip_attribution":true}`, true, true},
		{"setting off leaves Claude Code default", `{"claude_strip_attribution":false}`, false, false},
		{"setting absent leaves Claude Code default", `{}`, false, false},
	}
	for _, tc := range cases {
		for _, reuse := range []bool{false, true} {
			name := tc.name + "/fresh"
			if reuse {
				name = tc.name + "/reuse"
			}
			t.Run(name, func(t *testing.T) {
				d, argsFile, cleanup := newLeaderReuseTestDaemon(t)
				defer cleanup()
				dump := filepath.Join(t.TempDir(), "settings.dump")
				// Replace the fake CLI with one that records the --settings
				// file content and the brief files it was launched with.
				fakeBin := d.cfg.Agents["claude"].Path
				script := `#!/bin/sh
printf '%s\n' "$@" >> "` + argsFile + `"
printf '%s\n' '--invocation-end--' >> "` + argsFile + `"
prev=""
for a in "$@"; do
  if [ "$prev" = "--settings" ]; then cat "$a" > "` + dump + `"; fi
  prev="$a"
done
IFS= read -r _
printf '%s\n' '{"type":"system","session_id":"session-leader-reuse"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"session-leader-reuse","result":"done"}'
`
				writeTestExecutable(t, fakeBin, []byte(script))
				d.workspaces["ws-leader"] = newWorkspaceState("ws-leader", nil, "", nil, json.RawMessage(tc.settings))

				task := leaderReuseTestTask("task-first")
				if reuse {
					first, err := d.runTask(context.Background(), task, "claude", 0, d.logger)
					if err != nil {
						t.Fatalf("first runTask: %v", err)
					}
					_ = os.Remove(dump)
					task = leaderReuseTestTask("task-second")
					task.PriorSessionID = first.SessionID
					task.PriorWorkDir = first.WorkDir
				}
				result, err := d.runTask(context.Background(), task, "claude", 0, d.logger)
				if err != nil {
					t.Fatalf("runTask: %v", err)
				}
				if reuse {
					prior := task.PriorWorkDir
					if !sameDir(t, result.WorkDir, prior) {
						t.Fatalf("second run did not reuse %q (got %q); the reuse call site is not exercised", prior, result.WorkDir)
					}
				}
				args, err := os.ReadFile(argsFile)
				if err != nil {
					t.Fatal(err)
				}
				hasSettings := strings.Contains(string(args), "--settings\n")
				if hasSettings != tc.wantFile {
					t.Fatalf("--settings handed to claude = %v, want %v; args:\n%s", hasSettings, tc.wantFile, args)
				}
				data, readErr := os.ReadFile(dump)
				if !tc.wantFile {
					if readErr == nil {
						t.Fatalf("unexpected settings file content: %s", data)
					}
					return
				}
				if readErr != nil {
					t.Fatalf("read settings dump: %v", readErr)
				}
				var got struct {
					Attribution *struct {
						Commit *string `json:"commit"`
						PR     *string `json:"pr"`
					} `json:"attribution"`
					IncludeCoAuthoredBy *bool `json:"includeCoAuthoredBy"`
				}
				if err := json.Unmarshal(data, &got); err != nil {
					t.Fatalf("decode settings: %v (%s)", err, data)
				}
				blank := got.Attribution != nil && got.Attribution.Commit != nil && got.Attribution.PR != nil &&
					*got.Attribution.Commit == "" && *got.Attribution.PR == "" &&
					got.IncludeCoAuthoredBy != nil && !*got.IncludeCoAuthoredBy
				if blank != tc.wantBlank {
					t.Fatalf("settings blank attribution = %v, want %v: %s", blank, tc.wantBlank, data)
				}
			})
		}
	}
}

// The daemon-generated brief and task files never carry Claude's attribution
// reminder, with the setting on or off: the footer is Claude Code's own
// default, which only the task-local settings file can blank.
func TestRunTaskBriefOmitsClaudeAttributionText(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script agent fixture is POSIX-only")
	}
	for _, settings := range []string{`{}`, `{"claude_strip_attribution":true}`} {
		d, _, cleanup := newLeaderReuseTestDaemon(t)
		d.workspaces["ws-leader"] = newWorkspaceState("ws-leader", nil, "", nil, json.RawMessage(settings))
		result, err := d.runTask(context.Background(), leaderReuseTestTask("task-brief"), "claude", 0, d.logger)
		cleanup()
		if err != nil {
			t.Fatalf("runTask(%s): %v", settings, err)
		}
		checked := 0
		_ = filepath.WalkDir(result.EnvRoot, func(path string, de os.DirEntry, werr error) error {
			if werr != nil || de.IsDir() {
				return nil
			}
			name := de.Name()
			if name != "CLAUDE.md" && name != "AGENTS.md" && !strings.HasSuffix(name, ".md") {
				return nil
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			checked++
			for _, banned := range []string{"Co-Authored-By: Claude", "Generated with [Claude Code]", "claude.com/claude-code"} {
				if strings.Contains(string(data), banned) {
					t.Errorf("settings %s: %s contains %q", settings, path, banned)
				}
			}
			return nil
		})
		if checked == 0 {
			t.Fatalf("settings %s: no brief files found under %s; the assertion checked nothing", settings, result.EnvRoot)
		}
	}
}

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/sandbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// scopedResumeHarness runs real runTask calls under a selected `on` profile
// with a fake claude. Each invocation appends its argv to argsFile and, like the
// real CLI, writes a transcript for session "s-resume" under
// ${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects/<encoded cwd>/.
type scopedResumeHarness struct {
	d        *Daemon
	argsFile string
}

const scopedResumeSession = "s-resume"

func newScopedResumeHarness(t *testing.T, opts ...func(*Config)) *scopedResumeHarness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script agent fixture is POSIX-only")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.log")
	fakeClaude := filepath.Join(dir, "claude")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in *--version*) echo 2.1.200; exit 0;; esac
{ echo "--run--"; for a in "$@"; do echo "$a"; done; } >> %q 2>/dev/null || true
IFS= read -r _
read -r p1 < /proc/1/comm
args=$(printf '%%s ' "$@" | tr -c 'A-Za-z0-9 ._:/=-' '_')
marker=none
if [ -n "$MARKER_PATH" ]; then if [ -e "$MARKER_PATH" ]; then marker=exposed; else marker=blocked; fi; fi
mstore=none
if [ -n "$MARKER_STORE" ]; then if ls "$MARKER_STORE" >/dev/null 2>&1; then mstore=exposed; else mstore=blocked; fi; fi
cwd=$(pwd -P)
enc=$(printf '%%s' "$cwd" | sed 's/[^A-Za-z0-9]/-/g')
store="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects/$enc"
mkdir -p "$store" && printf '{"type":"user"}\n' >> "$store/%s.jsonl"
printf '%%s\n' '{"type":"system","session_id":"%s"}'
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","result":"pid1=%%s marker=%%s store=%%s args=%%s"}\n' "$p1" "$marker" "$mstore" "$args"
`, argsFile, scopedResumeSession, scopedResumeSession, scopedResumeSession)
	writeTestExecutable(t, fakeClaude, []byte(script))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	meta, _ := json.Marshal(map[string]any{"daemon_sandbox": protocol.DaemonSandboxState{
		Mode: "on", Isolated: true, Broker: "unconfigured", UnsandboxedPaths: []string{},
	}})
	cfg := Config{
		DaemonID:                   "daemon-resume",
		WorkspacesRoot:             t.TempDir(),
		AgentTimeout:               15 * time.Second,
		ServerBaseURL:              srv.URL,
		HealthPort:                 unusedLocalPort(t),
		SandboxMode:                sandbox.ModeOff,
		Agents:                     map[string]AgentEntry{"claude": {Path: fakeClaude}},
		RuntimeProfileSandboxModes: map[string]string{"prof-on": "on"},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.launcher = &recordingLauncher{}
	d.executionEnvironmentCommand = nil
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID:      "ws-1",
		runtimeIDs:       []string{"rt-on", "rt-on-other"},
		scopedSandboxAck: true,
	}
	for _, id := range []string{"rt-on", "rt-on-other"} {
		d.runtimeIndex[id] = Runtime{
			ID: id, WorkspaceID: "ws-1", Provider: "claude", Status: "online",
			ProfileID: "prof-on", Metadata: meta,
		}
	}
	d.recordProfileLaunch("prof-on", fakeClaude, "2.1.200", nil)
	return &scopedResumeHarness{d: d, argsFile: argsFile}
}

func (h *scopedResumeHarness) task(id, runtimeID, issueID, agentID string, managed bool) Task {
	agent := &AgentData{ID: agentID, Name: "resume-agent"}
	if managed {
		agent.HarnessProfile = execenv.HarnessProfileManaged
	}
	return Task{
		ID: id, WorkspaceID: "ws-1", RuntimeID: runtimeID, IssueID: issueID,
		AgentID: agentID, AuthToken: "mat_" + id, Agent: agent,
	}
}

func (h *scopedResumeHarness) run(t *testing.T, task Task) TaskResult {
	t.Helper()
	res, err := h.d.runTask(context.Background(), task, "claude", 0, quietLog())
	if err != nil || res.Status != "completed" {
		t.Fatalf("runTask %s: res=%+v err=%v", task.ID, res, err)
	}
	return res
}

// lastRunResumed reports whether the most recent fake-claude invocation was
// started with `--resume <scopedResumeSession>`.
func (h *scopedResumeHarness) lastRunResumed(t *testing.T) bool {
	t.Helper()
	data, err := os.ReadFile(h.argsFile)
	if err != nil {
		t.Fatalf("read claude args: %v", err)
	}
	runs := strings.Split(string(data), "--run--\n")
	last := runs[len(runs)-1]
	return strings.Contains(last, "--resume\n"+scopedResumeSession+"\n")
}

func (h *scopedResumeHarness) followUp(first TaskResult, task Task) Task {
	task.PriorSessionID = first.SessionID
	if task.PriorWorkDir == "" {
		task.PriorWorkDir = first.WorkDir
	}
	return task
}

// Two real runTask steps of one issue under a selected `on` profile: the second
// resumes the first's session, in both Claude store layouts.
func TestRunTaskScopedResumesSameSessionAcrossTwoSteps(t *testing.T) {
	for _, managed := range []bool{false, true} {
		name := "personal HOME store"
		if managed {
			name = "managed claude-home store"
		}
		t.Run(name, func(t *testing.T) {
			h := newScopedResumeHarness(t)
			first := h.run(t, h.task("t-1", "rt-on", "issue-1", "ag-1", managed))
			if first.SessionID != scopedResumeSession || first.WorkDir == "" {
				t.Fatalf("first run missing resume state: %+v", first)
			}
			if h.lastRunResumed(t) {
				t.Fatal("the first step has no prior session and must not resume")
			}
			second := h.run(t, h.followUp(first, h.task("t-2", "rt-on", "issue-1", "ag-1", managed)))
			if !sameDir(t, second.WorkDir, first.WorkDir) {
				t.Fatalf("second WorkDir = %q, want the reused env %q", second.WorkDir, first.WorkDir)
			}
			if !h.lastRunResumed(t) {
				data, _ := os.ReadFile(h.argsFile)
				t.Fatalf("second step did not resume %q; args:\n%s", scopedResumeSession, data)
			}
		})
	}
}

// Anything that cannot be proven to belong to this run's scope starts a fresh
// session in a fresh env, never inheriting the prior one.
func TestRunTaskScopedResumeFailsClosedToFreshSession(t *testing.T) {
	cases := []struct {
		name string
		// arrange mutates the prior env (or picks the follow-up's identity)
		// and returns the follow-up task.
		arrange func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task
	}{
		{"corrupt provenance", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			if err := os.WriteFile(filepath.Join(first.EnvRoot, ".managed_env.json"), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
			return h.task("t-2", "rt-on", "issue-1", "ag-1", false)
		}},
		{"transcript removed", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			if err := os.RemoveAll(filepath.Join(first.EnvRoot, "home", ".claude", "projects")); err != nil {
				t.Fatal(err)
			}
			return h.task("t-2", "rt-on", "issue-1", "ag-1", false)
		}},
		{"env bound to another runtime", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			return h.task("t-2", "rt-on-other", "issue-1", "ag-1", false)
		}},
		{"different issue", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			return h.task("t-2", "rt-on", "issue-2", "ag-1", false)
		}},
		{"different agent", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			return h.task("t-2", "rt-on", "issue-1", "ag-2", false)
		}},
		// The server-sent path looks proven (its own env root carries a matching
		// binding) but resolves to a different env whose binding is another
		// runtime's. Only the recheck on the claimed canonical root catches it.
		{"supplied path resolves to a differently bound env", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			prov, err := execenv.ReadManagedEnvProvenance(first.EnvRoot)
			if err != nil {
				t.Fatal(err)
			}
			decoyRoot := t.TempDir()
			if err := os.MkdirAll(filepath.Join(decoyRoot, "home", ".claude", "projects"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := execenv.WriteManagedEnvProvenance(decoyRoot, *prov); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(first.WorkDir, filepath.Join(decoyRoot, "workdir")); err != nil {
				t.Fatal(err)
			}
			other := *prov
			rebound := *prov.ScopedResume
			rebound.RuntimeID = "rt-on-other"
			other.ScopedResume = &rebound
			if err := execenv.WriteManagedEnvProvenance(first.EnvRoot, other); err != nil {
				t.Fatal(err)
			}
			task := h.task("t-2", "rt-on", "issue-1", "ag-1", false)
			task.PriorWorkDir = filepath.Join(decoyRoot, "workdir")
			return task
		}},
		{"env built outside a scoped profile", func(t *testing.T, h *scopedResumeHarness, first TaskResult) Task {
			prov, err := execenv.ReadManagedEnvProvenance(first.EnvRoot)
			if err != nil {
				t.Fatal(err)
			}
			prov.ScopedResume = nil
			if err := execenv.WriteManagedEnvProvenance(first.EnvRoot, *prov); err != nil {
				t.Fatal(err)
			}
			return h.task("t-2", "rt-on", "issue-1", "ag-1", false)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newScopedResumeHarness(t)
			first := h.run(t, h.task("t-1", "rt-on", "issue-1", "ag-1", false))
			second := h.run(t, h.followUp(first, tc.arrange(t, h, first)))
			if h.lastRunResumed(t) {
				data, _ := os.ReadFile(h.argsFile)
				t.Fatalf("follow-up resumed a session it could not prove; args:\n%s", data)
			}
			if sameDir(t, second.WorkDir, first.WorkDir) {
				t.Fatalf("follow-up reused the prior env %q", first.WorkDir)
			}
		})
	}
}

// With a stable cwd Claude runs in a fixed per-agent directory, so its
// transcript is keyed by that path, not by the env workdir. The resume check
// must look where the launch writes.
func TestRunTaskScopedResumesUnderStableCwd(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("stable cwd needs bwrap")
	}
	probe := exec.Command("bwrap", "--dev-bind", "/", "/", "true")
	if err := probe.Run(); err != nil {
		t.Skipf("bwrap cannot create a mount namespace here: %v", err)
	}
	modes := map[string]func(*Config){
		"StableCwdAgents": func(c *Config) { c.StableCwdAgents = []string{"resume-agent"} },
		"CostTrialLever":  func(c *Config) { c.CostTrialLever = true },
	}
	for name, mode := range modes {
		for _, managed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s managed=%v", name, managed), func(t *testing.T) {
				h := newScopedResumeHarness(t, mode)
				first := h.run(t, h.task("t-1", "rt-on", "issue-1", "ag-1", managed))
				stable := filepath.Join(h.d.cfg.WorkspacesRoot, ".stable-cwd", "ag-1")
				store := claudeScopedSessionStore(first.EnvRoot, managed)
				if _, err := os.Stat(filepath.Join(store, encodeTranscriptCwd(stable), scopedResumeSession+".jsonl")); err != nil {
					t.Fatalf("the first run did not write its transcript under the stable cwd: %v", err)
				}
				h.run(t, h.followUp(first, h.task("t-2", "rt-on", "issue-1", "ag-1", managed)))
				if !h.lastRunResumed(t) {
					data, _ := os.ReadFile(h.argsFile)
					t.Fatalf("second step did not resume under the stable cwd; args:\n%s", data)
				}
			})
		}
	}
}

// The same behaviours under real bubblewrap, observed from inside the sandbox:
// the fake claude reports pid 1 of its namespace, its own argv, and whether it
// can see another issue's credential marker and session store. Skips where the
// host sandbox self-check fails.
func TestRunTaskScopedResumeRealBwrap(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real bwrap is Linux-only")
	}
	newHarness := func(t *testing.T) *scopedResumeHarness {
		l := hostSandbox(t)
		h := newScopedResumeHarness(t)
		h.d.launcher = l
		return h
	}
	resumeArg := "--resume " + scopedResumeSession
	run := func(t *testing.T, h *scopedResumeHarness, task Task) TaskResult {
		res := h.run(t, task)
		if !strings.Contains(res.Comment, "pid1=bwrap") {
			t.Fatalf("step %s did not run under bwrap: %q", task.ID, res.Comment)
		}
		return res
	}

	t.Run("same issue and agent resumes", func(t *testing.T) {
		h := newHarness(t)
		first := run(t, h, h.task("t-1", "rt-on", "issue-1", "ag-1", false))
		if strings.Contains(first.Comment, resumeArg) {
			t.Fatalf("first step must not resume: %q", first.Comment)
		}
		second := run(t, h, h.followUp(first, h.task("t-2", "rt-on", "issue-1", "ag-1", false)))
		if !sameDir(t, second.WorkDir, first.WorkDir) {
			t.Fatalf("second WorkDir = %q, want the reused env %q", second.WorkDir, first.WorkDir)
		}
		if !strings.Contains(second.Comment, resumeArg) {
			t.Fatalf("second step did not resume under bwrap: %q", second.Comment)
		}
	})

	for name, damage := range map[string]func(t *testing.T, first TaskResult){
		"corrupt provenance": func(t *testing.T, first TaskResult) {
			if err := os.WriteFile(filepath.Join(first.EnvRoot, ".managed_env.json"), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"transcript removed": func(t *testing.T, first TaskResult) {
			if err := os.RemoveAll(filepath.Join(first.EnvRoot, "home", ".claude", "projects")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name+" starts a fresh session in a fresh env", func(t *testing.T) {
			h := newHarness(t)
			first := run(t, h, h.task("t-1", "rt-on", "issue-1", "ag-1", false))
			damage(t, first)
			second := run(t, h, h.followUp(first, h.task("t-2", "rt-on", "issue-1", "ag-1", false)))
			if strings.Contains(second.Comment, resumeArg) {
				t.Fatalf("follow-up resumed a session it could not prove: %q", second.Comment)
			}
			if sameDir(t, second.WorkDir, first.WorkDir) {
				t.Fatalf("follow-up reused the prior env %q", first.WorkDir)
			}
		})
	}

	t.Run("another issue cannot read the first issue's marker or session store", func(t *testing.T) {
		h := newHarness(t)
		first := run(t, h, h.task("t-1", "rt-on", "issue-1", "ag-1", false))
		marker := filepath.Join(first.EnvRoot, "credential-marker")
		if err := os.WriteFile(marker, []byte("issue-1-credential\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := claudeScopedSessionStore(first.EnvRoot, false)
		if _, err := os.Stat(store); err != nil {
			t.Fatalf("the first issue's session store must exist on the host: %v", err)
		}
		task := h.followUp(first, h.task("t-2", "rt-on", "issue-2", "ag-1", false))
		task.Agent.CustomEnv = map[string]string{"MARKER_PATH": marker, "MARKER_STORE": store}
		second := run(t, h, task)
		if !strings.Contains(second.Comment, "marker=blocked") || !strings.Contains(second.Comment, "store=blocked") {
			t.Fatalf("the other issue's step saw the first issue's state: %q", second.Comment)
		}
		if strings.Contains(second.Comment, resumeArg) {
			t.Fatalf("a step for another issue resumed the first issue's session: %q", second.Comment)
		}
		if sameDir(t, second.WorkDir, first.WorkDir) {
			t.Fatalf("another issue reused the first issue's env %q", first.WorkDir)
		}
	})
}

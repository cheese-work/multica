package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// armRoots holds one root key per arm, found by search so the test does not
// depend on the hash of a fixed string.
func armRoots(t *testing.T) (arm0, arm1 string) {
	t.Helper()
	for _, k := range []string{"CHE-1", "CHE-2", "CHE-3", "CHE-4", "CHE-5", "CHE-6", "CHE-7", "CHE-8"} {
		if TrialArm(k) == 0 && arm0 == "" {
			arm0 = k
		}
		if TrialArm(k) == 1 && arm1 == "" {
			arm1 = k
		}
	}
	if arm0 == "" || arm1 == "" {
		t.Fatal("no key for one of the arms")
	}
	return
}

func TestBootPrefixForAllClaudeRuns(t *testing.T) {
	arm0, arm1 := armRoots(t)
	root := t.TempDir()
	on := Config{WorkspacesRoot: root, CostTrialLever: true}
	task := func(rootKey string) Task {
		return Task{AgentID: "id1", Agent: &AgentData{Name: "a"}, IssueIdentifier: "CHE-9", RootIssueIdentifier: rootKey}
	}
	stable := filepath.Join(root, ".stable-cwd", "id1")
	cases := []struct {
		name     string
		cfg      Config
		task     Task
		provider string
		bwrap    bool
		wantCwd  string
		wantOn   bool
	}{
		{"arm 1, lever on", on, task(arm1), "claude", true, stable, true},
		{"arm 0, lever on: active for 100% of Claude", on, task(arm0), "claude", true, stable, true},
		{"root unknown, lever on: active for non-issue Claude", on, task(""), "claude", true, stable, true},
		{"lever off: control", Config{WorkspacesRoot: root}, task(arm1), "claude", true, "", false},
		{"other provider", on, task(arm1), "codex", true, "", false},
		{"no bwrap: control", on, task(arm1), "claude", false, "", false},
		{"no workspaces root: control", Config{CostTrialLever: true}, task(arm1), "claude", true, "", false},
		{"empty agent id: control", on, Task{AgentID: "", IssueIdentifier: "CHE-9", RootIssueIdentifier: arm1}, "claude", true, "", false},
	}
	for _, c := range cases {
		cwd, lever := c.cfg.bootPrefixFor(c.task, c.provider, c.bwrap)
		if cwd != c.wantCwd || lever != c.wantOn {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, cwd, lever, c.wantCwd, c.wantOn)
		}
	}
}

// A listed agent keeps its stable cwd and the control brief layout when the
// lever is off or bwrap is unavailable: the existing list is about the cwd only.
func TestBootPrefixForKeepsListedAgentStableCwdInControl(t *testing.T) {
	arm0, _ := armRoots(t)
	root := t.TempDir()
	wantCwd := filepath.Join(root, ".stable-cwd", "id1")
	task := Task{AgentID: "id1", Agent: &AgentData{Name: "a"}, IssueIdentifier: "CHE-9", RootIssueIdentifier: arm0}

	offCfg := Config{WorkspacesRoot: root, CostTrialLever: false, StableCwdAgents: []string{"a"}}
	if cwd, lever := offCfg.bootPrefixFor(task, "claude", true); cwd != wantCwd || lever {
		t.Errorf("lever off: got (%q, %v), want (%q, false)", cwd, lever, wantCwd)
	}

	noBwrapCfg := Config{WorkspacesRoot: root, CostTrialLever: true, StableCwdAgents: []string{"a"}}
	if cwd, lever := noBwrapCfg.bootPrefixFor(task, "claude", false); cwd != wantCwd || lever {
		t.Errorf("no bwrap: got (%q, %v), want (%q, false)", cwd, lever, wantCwd)
	}
}

func armBriefCtx(issue string) execenv.TaskContextForEnv {
	return execenv.TaskContextForEnv{
		IssueID: issue, AgentID: "agent-1", AgentName: "a", AgentInstructions: "Do work.",
		RequestingUserName: "Ann", RequestingUserProfileDescription: "PM " + issue,
		ProjectID: "p-" + issue, ProjectTitle: "Title " + issue,
	}
}

// Arm 0 keeps the workdir CLAUDE.md and no brief file; arm 1 has the brief
// file, no CLAUDE.md, and the per-task part for the turn prompt.
func TestDeliverBriefLayoutByArm(t *testing.T) {
	ctx := armBriefCtx("issue-a")

	work0, root0 := t.TempDir(), t.TempDir()
	brief, path, perTask, err := deliverBrief("claude", ctx, work0, root0, false)
	if err != nil {
		t.Fatal(err)
	}
	if path != "" || perTask != "" || brief == "" {
		t.Errorf("arm 0: got path=%q perTask=%q", path, perTask)
	}
	if _, err := os.Stat(filepath.Join(work0, "CLAUDE.md")); err != nil {
		t.Errorf("arm 0 must write CLAUDE.md: %v", err)
	}

	work1, root1 := t.TempDir(), t.TempDir()
	_, path, perTask, err = deliverBrief("claude", ctx, work1, root1, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work1, "CLAUDE.md")); err == nil {
		t.Error("arm 1 must not write CLAUDE.md")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("arm 1 brief file: %v", err)
	}
	stable, wantPerTask := execenv.SplitRuntimeBrief("claude", ctx)
	if string(data) != stable || perTask != wantPerTask || perTask == "" {
		t.Errorf("arm 1 file/perTask do not match the split")
	}
	if strings.Contains(string(data), "Title issue-a") {
		t.Error("brief file holds per-task text")
	}
}

// A stale marker block from an earlier arm-0 run must not duplicate the brief.
func TestDeliverBriefArm1RemovesStaleClaudeMd(t *testing.T) {
	ctx := armBriefCtx("issue-a")
	work, root := t.TempDir(), t.TempDir()
	if _, err := execenv.InjectRuntimeConfig(work, "claude", ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := deliverBrief("claude", ctx, work, root, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work, "CLAUDE.md")); err == nil {
		t.Error("stale CLAUDE.md block survived")
	}
}

func TestBuildPromptAppendsTaskBriefOnlyWhenGiven(t *testing.T) {
	task := Task{IssueID: "i1"}
	if got := BuildPrompt(task, "claude"); strings.Contains(got, "PER-TASK-BRIEF") {
		t.Error("no option, no brief")
	}
	got := BuildPrompt(task, "claude", WithTaskBrief("## Project Context\n\nPER-TASK-BRIEF\n"))
	if !strings.Contains(got, "PER-TASK-BRIEF") {
		t.Errorf("prompt lost the per-task brief:\n%s", got)
	}
}

func TestCostTrialLeverConfigDefaultOff(t *testing.T) {
	t.Setenv("MULTICA_COST_TRIAL_LEVER", "")
	if got := costTrialLeverFromEnv(); got {
		t.Error("default must be off")
	}
	t.Setenv("MULTICA_COST_TRIAL_LEVER", "1")
	if !costTrialLeverFromEnv() {
		t.Error("1 must turn it on")
	}
}

// Launch path: the same steps runTask takes, for one task per arm and one
// lever-off control run. Both arms must run in the stable cwd with the brief
// file and the per-task part in the turn prompt; control must keep the real cwd,
// no brief file and no per-task part.
func TestBootLaunchPathByArm(t *testing.T) {
	arm0, arm1 := armRoots(t)
	for _, c := range []struct {
		name, rootKey string
		costLever     bool
		lever         bool
	}{
		{"arm 1", arm1, true, true},
		{"arm 0", arm0, true, true},
		{"lever off control", arm1, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			wsRoot, workDir, envRoot := t.TempDir(), t.TempDir(), t.TempDir()
			cfg := Config{WorkspacesRoot: wsRoot, CostTrialLever: c.costLever}
			task := Task{AgentID: "id1", Agent: &AgentData{Name: "a"}, IssueID: "issue-a", IssueIdentifier: "CHE-9", RootIssueIdentifier: c.rootKey}

			stableCwd, lever := cfg.bootPrefixFor(task, "claude", true)
			_, briefPath, perTask, err := deliverBrief("claude", armBriefCtx("issue-a"), workDir, envRoot, lever)
			if err != nil {
				t.Fatal(err)
			}
			opts := agent.ExecOptions{Cwd: workDir}
			applyBootLaunch(&opts, stableCwd, "", briefPath, lever)
			prompt := BuildPrompt(task, "claude", bootPromptOptions(perTask)...)

			if opts.Cwd != workDir {
				t.Errorf("real cwd changed to %q", opts.Cwd)
			}
			if c.lever {
				if want := filepath.Join(wsRoot, ".stable-cwd", "id1"); opts.StableCwd != want {
					t.Errorf("StableCwd = %q, want %q", opts.StableCwd, want)
				}
				if want := filepath.Join(envRoot, armBriefFile); opts.AppendSystemPromptFile != want {
					t.Errorf("AppendSystemPromptFile = %q, want %q", opts.AppendSystemPromptFile, want)
				}
				if !strings.Contains(prompt, "Title issue-a") {
					t.Errorf("turn prompt lost the per-task brief:\n%s", prompt)
				}
				if _, err := os.Stat(filepath.Join(workDir, "CLAUDE.md")); err == nil {
					t.Error("lever run left a workdir CLAUDE.md")
				}
				return
			}
			if opts.StableCwd != "" || opts.AppendSystemPromptFile != "" {
				t.Errorf("control got StableCwd=%q AppendSystemPromptFile=%q", opts.StableCwd, opts.AppendSystemPromptFile)
			}
			if strings.Contains(prompt, "Title issue-a") {
				t.Error("control prompt carries the per-task brief")
			}
			if _, err := os.Stat(filepath.Join(workDir, "CLAUDE.md")); err != nil {
				t.Errorf("control must keep the workdir CLAUDE.md: %v", err)
			}
		})
	}
}

// Two Claude tasks on different issues (even across arms) share the agent's
// stable cwd and byte-identical brief content while keeping isolated workdirs,
// brief file paths, and per-task turn prompts.
func TestBootPrefixCrossIssueIsolationAndSharedPrefix(t *testing.T) {
	arm0, arm1 := armRoots(t)
	wsRoot := t.TempDir()
	cfg := Config{WorkspacesRoot: wsRoot, CostTrialLever: true}

	type launch struct {
		opts      agent.ExecOptions
		briefData string
		prompt    string
		workDir   string
	}
	runForIssue := func(issueID, issueKey, rootKey string) launch {
		workDir, envRoot := t.TempDir(), t.TempDir()
		task := Task{
			AgentID:             "id1",
			Agent:               &AgentData{Name: "a"},
			IssueID:             issueID,
			IssueIdentifier:     issueKey,
			RootIssueIdentifier: rootKey,
		}
		stableCwd, lever := cfg.bootPrefixFor(task, "claude", true)
		if !lever {
			t.Fatalf("%s (%s): expected lever=true", issueKey, rootKey)
		}
		_, briefPath, perTask, err := deliverBrief("claude", armBriefCtx(issueID), workDir, envRoot, lever)
		if err != nil {
			t.Fatal(err)
		}
		opts := agent.ExecOptions{Cwd: workDir}
		applyBootLaunch(&opts, stableCwd, "", briefPath, lever)
		prompt := BuildPrompt(task, "claude", bootPromptOptions(perTask)...)
		data, err := os.ReadFile(opts.AppendSystemPromptFile)
		if err != nil {
			t.Fatal(err)
		}
		return launch{opts: opts, briefData: string(data), prompt: prompt, workDir: workDir}
	}

	a := runForIssue("issue-a", "CHE-101", arm0)
	b := runForIssue("issue-b", "CHE-102", arm1)

	if a.opts.StableCwd != b.opts.StableCwd || a.opts.StableCwd == "" {
		t.Fatalf("expected shared StableCwd, got %q vs %q", a.opts.StableCwd, b.opts.StableCwd)
	}
	if a.briefData != b.briefData || a.briefData == "" {
		t.Fatalf("expected byte-identical stable brief across issues")
	}
	if a.opts.Cwd == b.opts.Cwd || a.opts.Cwd != a.workDir || b.opts.Cwd != b.workDir {
		t.Fatalf("expected isolated workdirs, got %q and %q", a.opts.Cwd, b.opts.Cwd)
	}
	if a.opts.AppendSystemPromptFile == b.opts.AppendSystemPromptFile {
		t.Fatalf("expected separate per-task brief files, both used %q", a.opts.AppendSystemPromptFile)
	}
	if !strings.Contains(a.prompt, "Title issue-a") || strings.Contains(a.prompt, "Title issue-b") {
		t.Errorf("issue-a prompt contaminated or missing task brief:\n%s", a.prompt)
	}
	if !strings.Contains(b.prompt, "Title issue-b") || strings.Contains(b.prompt, "Title issue-a") {
		t.Errorf("issue-b prompt contaminated or missing task brief:\n%s", b.prompt)
	}
}

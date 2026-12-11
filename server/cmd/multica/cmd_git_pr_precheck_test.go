package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

// fakeGit answers the git calls and node scripts of the pre-flight from a table.
type fakeGit struct {
	root  string
	head  string
	files string
	rules string // "" = no rules file at the base
	node  map[string][3]any
	// pr is the JSON `gh pr view` prints; "" = the live PR cannot be read.
	pr string
	// noPolicy leaves the Changelog policy script out of the checkout.
	noPolicy bool
	// blockIdentity makes the identity scan wait for its context to end, as a slow scan does.
	blockIdentity bool

	mu    sync.Mutex // the scans run on their own goroutines
	calls []string
}

func (f *fakeGit) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

// called returns the recorded calls; read it after the code under test has returned.
func (f *fakeGit) called() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, ";")
}

func (f *fakeGit) exec(ctx context.Context, _ string, env []string, name string, args ...string) (string, string, int, error) {
	f.record(name + " " + strings.Join(args, " "))
	switch name {
	case "gh":
		if f.pr == "" {
			return "", "no network", 1, nil
		}
		return f.pr, "", 0, nil
	case "git":
		switch args[0] {
		case "rev-parse":
			return f.root + "\n", "", 0, nil
		case "branch":
			return f.head + "\n", "", 0, nil
		case "diff":
			return f.files, "", 0, nil
		case "show":
			if f.rules == "" {
				return "", "fatal: path does not exist", 128, nil
			}
			return f.rules, "", 0, nil
		}
	case "node":
		if f.blockIdentity && args[0] == identityScript {
			<-ctx.Done()
			return "", "", -1, nil
		}
		if r, ok := f.node[args[0]]; ok {
			return r[0].(string), r[1].(string), r[2].(int), nil
		}
	}
	return "", "", 0, nil
}

func precheckFixture(t *testing.T, f *fakeGit) *cobra.Command {
	t.Helper()
	f.root = t.TempDir()
	scripts := []string{publicForkScript, identityScript, changelogScript}
	if f.noPolicy {
		scripts = scripts[:2]
	}
	for _, s := range scripts {
		if err := os.MkdirAll(filepath.Join(f.root, filepath.Dir(s)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.root, s), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := precheckExec
	precheckExec = f.exec
	t.Cleanup(func() { precheckExec = old })
	t.Setenv(precheckSkipEnv, "")
	cmd := &cobra.Command{}
	cmd.Flags().Bool("no-precheck", false, "")
	cmd.SetContext(context.Background())
	return cmd
}

func sp(s string) *string { return &s }

func TestPrecheckPR(t *testing.T) {
	create := func(title, body string) broker.PRRequest {
		return broker.PRRequest{Op: "create", Title: sp(title), Body: sp(body), Base: "main"}
	}
	t.Run("a clean PR passes without a tag in the title", func(t *testing.T) {
		f := &fakeGit{head: "agent/x/che-1", files: "server/a.go\n"}
		cmd := precheckFixture(t, f)
		if err := precheckPR(cmd, create("feat(x): add y", "Changelog: Adds y for users.")); err != nil {
			t.Fatalf("want pass, got %v", err)
		}
	})
	t.Run("a missing Changelog line stops with one exact fix", func(t *testing.T) {
		f := &fakeGit{head: "agent/x/che-1"}
		cmd := precheckFixture(t, f)
		err := precheckPR(cmd, create("feat(x): add y", "just text"))
		if err == nil || !strings.Contains(err.Error(), "Changelog: <one sentence") || !strings.Contains(err.Error(), "1. ") {
			t.Fatalf("want the exact Changelog fix, got %v", err)
		}
	})
	t.Run("Changelog none on user-facing files is refused from the local diff", func(t *testing.T) {
		f := &fakeGit{files: "server/a.go\ndocs/b.md\n"}
		cmd := precheckFixture(t, f)
		err := precheckPR(cmd, create("fix: y", "Changelog: none"))
		if err == nil || !strings.Contains(err.Error(), "server/a.go") || !strings.Contains(f.called(), "origin/main...HEAD") {
			t.Fatalf("want a user-facing refusal from origin/main...HEAD, got %v (%v)", err, f.called())
		}
	})
	t.Run("the base's agent rules judge the title and body", func(t *testing.T) {
		f := &fakeGit{rules: "version: 1\ntrailer: \"Refs:\"\n"}
		cmd := precheckFixture(t, f)
		err := precheckPR(cmd, create("chore: y", "no trailer"))
		if err == nil || !strings.Contains(err.Error(), "needs a Refs: line") {
			t.Fatalf("want the trailer problem, got %v", err)
		}
		if err := precheckPR(cmd, create("chore: y", "Refs: CHE-1")); err != nil {
			t.Fatalf("want pass with the trailer, got %v", err)
		}
	})
	t.Run("a malformed rules file is left to CI", func(t *testing.T) {
		f := &fakeGit{rules: "version: 99\n"}
		cmd := precheckFixture(t, f)
		if err := precheckPR(cmd, create("chore: y", "x")); err != nil {
			t.Fatalf("want skip, got %v", err)
		}
	})
	t.Run("public-fork and identity-literal violations are reported, matched text is not echoed by us", func(t *testing.T) {
		f := &fakeGit{files: "server/a.go\n", node: map[string][3]any{
			publicForkScript: {"::error file=PR body,line=1::public-fork-guard agent-name: remove the wording\npublic-fork-guard: 1 violation(s)\n", "", 1},
			identityScript:   {"", "Identity literals FAILED:\nserver/a.go:3  uuid  (baseline allows 0, found 1)  fix it\n", 1},
		}}
		cmd := precheckFixture(t, f)
		err := precheckPR(cmd, create("chore: y", "body"))
		if err == nil || !strings.Contains(err.Error(), "public-fork-guard agent-name") || !strings.Contains(err.Error(), "1 problem(s)") {
			t.Fatalf("want the text problem first, got %v", err)
		}
		g := &fakeGit{files: "server/a.go\n", node: map[string][3]any{identityScript: f.node[identityScript]}}
		cmd = precheckFixture(t, g)
		err = precheckPR(cmd, create("chore: y", "body"))
		if err == nil || !strings.Contains(err.Error(), "server/a.go:3") || !strings.Contains(err.Error(), "1 problem(s)") {
			t.Fatalf("want the identity problem once the text is clean, got %v", err)
		}
	})
	t.Run("a script that cannot run or could not judge (exit 2) is skipped", func(t *testing.T) {
		f := &fakeGit{node: map[string][3]any{publicForkScript: {"", "boom", 2}, identityScript: {"", "could not run", 2}}}
		cmd := precheckFixture(t, f)
		if err := precheckPR(cmd, create("chore: y", "body")); err != nil {
			t.Fatalf("want skip, got %v", err)
		}
	})
	t.Run("edit judges only what it sets; identity literals do not run", func(t *testing.T) {
		f := &fakeGit{node: map[string][3]any{identityScript: {"", "Identity literals FAILED:\n", 1}}}
		cmd := precheckFixture(t, f)
		if err := precheckPR(cmd, broker.PRRequest{Op: "edit", Number: 3, Title: sp("feat: y")}); err != nil {
			t.Fatalf("a title-only edit must not judge the unseen body, got %v", err)
		}
		err := precheckPR(cmd, broker.PRRequest{Op: "edit", Number: 3, Body: sp("Changelog: " + strings.Repeat("a", 141))})
		if err == nil || !strings.Contains(err.Error(), "141 characters") {
			t.Fatalf("a body edit with an over-long line must stop, got %v", err)
		}
	})
	t.Run("a repository without a Changelog policy is not asked for a line", func(t *testing.T) {
		f := &fakeGit{noPolicy: true}
		cmd := precheckFixture(t, f)
		if err := precheckPR(cmd, create("feat(x): add y", "no line")); err != nil {
			t.Fatalf("want pass with no policy, got %v", err)
		}
	})
	t.Run("an upstream candidate is exempt from the Changelog line", func(t *testing.T) {
		f := &fakeGit{}
		cmd := precheckFixture(t, f)
		req := create("feat(x): add y", "no line")
		req.Base = "upstream-main"
		if err := precheckPR(cmd, req); err != nil {
			t.Fatalf("want pass on upstream-main, got %v", err)
		}
	})
	t.Run("a title-only edit is judged against the live body and base rules", func(t *testing.T) {
		f := &fakeGit{
			rules: "version: 1\ntrailer: \"Refs:\"\n",
			pr:    `{"baseRefName":"main","title":"chore: old","body":"Changelog: Adds y for users.\nRefs: CHE-1"}`,
		}
		cmd := precheckFixture(t, f)
		edit := broker.PRRequest{Op: "edit", Number: 3, Title: sp("feat(x): add y")}
		if err := precheckPR(cmd, edit); err != nil {
			t.Fatalf("live body has the line and the trailer, want pass, got %v", err)
		}
		f.pr = `{"baseRefName":"main","title":"chore: old","body":"Changelog: Adds y for users."}`
		err := precheckPR(cmd, edit)
		if err == nil || !strings.Contains(err.Error(), "needs a Refs: line") {
			t.Fatalf("want the repo-rule trailer problem from the live body, got %v", err)
		}
		f.pr = `{"baseRefName":"main","title":"chore: old","body":"no line"}`
		f.rules = ""
		err = precheckPR(cmd, edit)
		if err == nil || !strings.Contains(err.Error(), "needs a Changelog line") {
			t.Fatalf("want the Changelog problem from the live body, got %v", err)
		}
		if !strings.Contains(f.called(), "gh pr view 3") || strings.Contains(f.called(), identityScript) {
			t.Fatalf("an edit reads the live PR and runs no identity scan: %v", f.called())
		}
	})
	t.Run("a body edit keeps the live title when it judges the text", func(t *testing.T) {
		f := &fakeGit{pr: `{"baseRefName":"main","title":"feat(x): add y","body":"old"}`}
		cmd := precheckFixture(t, f)
		err := precheckPR(cmd, broker.PRRequest{Op: "edit", Number: 3, Body: sp("no line")})
		if err == nil || !strings.Contains(err.Error(), "a `feat` PR needs a Changelog line") {
			t.Fatalf("want the feat rule from the live title, got %v", err)
		}
	})
	t.Run("a cheap failure is reported without waiting for the identity scan", func(t *testing.T) {
		f := &fakeGit{head: "agent/x/che-1", files: "server/a.go\n", blockIdentity: true}
		cmd := precheckFixture(t, f)
		done := make(chan error, 1)
		go func() { done <- precheckPR(cmd, create("feat(x): add y", "no line")) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "needs a Changelog line") || !strings.Contains(err.Error(), "Identity literals is checked once") || strings.Contains(err.Error(), "2. ") {
				t.Fatalf("want the Changelog fix and the scan note, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the check waited for the identity scan")
		}
	})
	t.Run("the identity scan names the changed files, and is skipped when none changed", func(t *testing.T) {
		f := &fakeGit{files: "server/a.go\nweb/b.ts\n"}
		cmd := precheckFixture(t, f)
		if err := precheckPR(cmd, create("chore: y", "x")); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(f.called(), identityScript+" --tree HEAD --only server/a.go --only web/b.ts") {
			t.Fatalf("want --only per changed file, got %v", f.called())
		}
		g := &fakeGit{files: ""}
		cmd = precheckFixture(t, g)
		if err := precheckPR(cmd, create("chore: y", "x")); err != nil || strings.Contains(g.called(), identityScript) {
			t.Fatalf("no changed file, no scan: %v %v", err, g.called())
		}
	})
	t.Run("other ops, --no-precheck and MULTICA_PR_PRECHECK=off skip everything", func(t *testing.T) {
		f := &fakeGit{}
		cmd := precheckFixture(t, f)
		bad := create("feat: y", "")
		if precheckPR(cmd, broker.PRRequest{Op: "ready", Number: 1}) != nil || f.called() != "" {
			t.Fatal("ready must not be judged")
		}
		_ = cmd.Flags().Set("no-precheck", "true")
		if precheckPR(cmd, bad) != nil {
			t.Fatal("--no-precheck must skip")
		}
		_ = cmd.Flags().Set("no-precheck", "false")
		t.Setenv(precheckSkipEnv, "off")
		if precheckPR(cmd, bad) != nil {
			t.Fatal("env off must skip")
		}
	})
	t.Run("outside a git repository the check is skipped", func(t *testing.T) {
		f := &fakeGit{}
		cmd := precheckFixture(t, f)
		precheckExec = func(context.Context, string, []string, string, ...string) (string, string, int, error) {
			return "", "not a git repository", 128, nil
		}
		if err := precheckPR(cmd, create("feat: y", "")); err != nil {
			t.Fatalf("want skip, got %v", err)
		}
	})
}

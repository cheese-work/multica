package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
	"github.com/multica-ai/multica/server/internal/guard"
)

// CHE-12319: `multica git pr create|edit` judges the PR text on this machine before the broker asks GitHub for anything.
// A PR that the `Changelog line`, `PR guard rules` (repo rules and public-fork text) or `Identity literals` check would
// refuse stops here with one exact fix per problem, instead of costing a CI run and a duplicate draft PR. Every step is
// best effort: a missing git, node, script or base ref skips that step and leaves the judgment to CI. The merge-method tag
// is not checked: the broker already appends [merge] or [squash] to a title that has none.

const (
	precheckSkipEnv  = "MULTICA_PR_PRECHECK" // "off" skips the local check
	precheckTimeout  = 20 * time.Second
	publicForkScript = "scripts/public-fork-guard.mjs"
	identityScript   = "scripts/identity-literals.mjs"
)

// precheckExec runs one command in dir and returns its stdout and stderr, exit code, and a start error. Tests replace it.
var precheckExec = func(ctx context.Context, dir string, env []string, name string, args ...string) (string, string, int, error) {
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errb.String(), ee.ExitCode(), nil
	}
	return out.String(), errb.String(), 0, err
}

// precheckPR returns an error listing every problem the CI checks would raise, or nil when the PR text is fine or
// could not be judged here.
func precheckPR(cmd *cobra.Command, req broker.PRRequest) error {
	if (req.Op != "create" && req.Op != "edit") || strings.EqualFold(os.Getenv(precheckSkipEnv), "off") {
		return nil
	}
	if off, _ := cmd.Flags().GetBool("no-precheck"); off {
		return nil
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), precheckTimeout)
	defer cancel()
	problems := localPRProblems(ctx, req)
	if len(problems) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "multica git pr %s stopped before reaching GitHub: %d problem(s) CI would raise. Fix and run it again:\n", req.Op, len(problems))
	for i, p := range problems {
		fmt.Fprintf(&b, "  %d. %s\n", i+1, p)
	}
	b.WriteString("(Skip this local check with --no-precheck or MULTICA_PR_PRECHECK=off; CI still judges the PR.)")
	return errors.New(b.String())
}

func localPRProblems(ctx context.Context, req broker.PRRequest) []string {
	title, body := deref(req.Title), deref(req.Body)
	if req.Op == "create" && req.Body == nil {
		body = ""
	}
	git := func(args ...string) (string, bool) {
		out, _, code, err := precheckExec(ctx, "", nil, "git", args...)
		return strings.TrimSpace(out), err == nil && code == 0
	}
	root, ok := git("rev-parse", "--show-toplevel")
	if !ok {
		return nil
	}
	var mu sync.Mutex
	var problems []string
	add := func(p ...string) {
		mu.Lock()
		problems = append(problems, p...)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	runNode := func(script string, env []string, args []string, onFail func(stdout, stderr string)) {
		if _, err := os.Stat(root + "/" + script); err != nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, errOut, code, err := precheckExec(ctx, root, env, "node", append([]string{script}, args...)...)
			if err == nil && code == 1 { // 1 is a violation; 2 and a start error mean "could not judge"
				onFail(out, errOut)
			}
		}()
	}

	// Public-fork text rule (title and body only): same script and rules as CI.
	if title != "" || body != "" {
		runNode(publicForkScript, []string{"PR_TITLE=" + title, "PR_BODY=" + body}, []string{"--text-only"}, func(out, _ string) {
			for _, l := range strings.Split(out, "\n") {
				if l = strings.TrimSpace(l); strings.HasPrefix(l, "::error") {
					if i := strings.Index(l, "::public-fork-guard "); i >= 0 {
						add("PR text: " + l[i+2:])
					}
				}
			}
		})
	}
	// Identity literals: the committed tree, as CI scans it. A create only; an edit changes no code.
	if req.Op == "create" {
		runNode(identityScript, nil, []string{"--tree", "HEAD"}, func(_, stderr string) {
			lines := strings.Split(strings.TrimSpace(stderr), "\n")
			add("Identity literals: " + strings.Join(lines, "\n     "))
		})
	}

	head, _ := git("branch", "--show-current")
	var files []string
	ref := ""
	if req.Op == "create" && req.Base != "" {
		ref = "origin/" + req.Base
		if out, ok := git("diff", "--name-only", ref+"...HEAD"); ok {
			files = strings.Fields(out)
			if files == nil {
				files = []string{}
			}
		}
	}
	// Changelog line. An edit that sets no body leaves the live body alone, so it is not judged.
	if req.Op == "create" || req.Body != nil {
		add(guard.ChangelogProblems(title, body, head, files)...)
	}
	// Repo rules from the base tip, as `guard check-pr` reads them. Needs the whole PR text, so a create or a full edit.
	if ref != "" && req.Title != nil {
		if raw, ok := git("show", ref+":"+guard.RepoRulesFile); ok {
			if ps, err := guard.RepoRulesProblems([]byte(raw), title, body); err == nil {
				add(ps...)
			}
		}
	}
	wg.Wait()
	return problems
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

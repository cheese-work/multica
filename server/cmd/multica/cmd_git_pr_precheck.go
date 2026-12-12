package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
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
	c.WaitDelay = 200 * time.Millisecond // a killed script's child must not hold the pipes open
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
	problems, identityPending := localPRProblems(ctx, req)
	if len(problems) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "multica git pr %s stopped before reaching GitHub: %d problem(s) CI would raise. Fix and run it again:\n", req.Op, len(problems))
	for i, p := range problems {
		fmt.Fprintf(&b, "  %d. %s\n", i+1, p)
	}
	if identityPending {
		b.WriteString(identityLaterNote + "\n")
	}
	b.WriteString("(Skip this local check with --no-precheck or MULTICA_PR_PRECHECK=off; CI still judges the PR.)")
	return errors.New(b.String())
}

// changelogScript marks a repository that keeps a Changelog policy: its own CI checker. A repository without it, and an
// upstream candidate (base upstream-main, which CI exempts), is not asked for a Changelog line.
const (
	changelogScript   = "scripts/fork-changelog.mjs"
	upstreamBase      = "upstream-main"
	identityOnlyLimit = 400 // more changed files than this: scan the whole tree instead of naming each file
	identityLaterNote = "(Identity literals is checked once these are fixed.)"
)

type prState struct{ base, title, body string }

// editedPR returns the PR as it will read after an edit: the live base, title and body, with the edit applied. ok is false
// when the live PR cannot be read here, and the caller judges only what the edit sets.
func editedPR(ctx context.Context, req broker.PRRequest) (prState, bool) {
	out, _, code, err := precheckExec(ctx, "", nil, "gh", "pr", "view", strconv.Itoa(req.Number), "--json", "baseRefName,title,body")
	if err != nil || code != 0 {
		return prState{}, false
	}
	var live struct {
		BaseRefName string `json:"baseRefName"`
		Title       string `json:"title"`
		Body        string `json:"body"`
	}
	if json.Unmarshal([]byte(out), &live) != nil || live.BaseRefName == "" {
		return prState{}, false
	}
	st := prState{base: live.BaseRefName, title: live.Title, body: live.Body}
	if req.Title != nil {
		st.title = *req.Title
	}
	if req.Body != nil {
		st.body = *req.Body
	}
	return st, true
}

// The second result is true when the identity scan was left unfinished because cheaper problems were already known.
func localPRProblems(ctx context.Context, req broker.PRRequest) ([]string, bool) {
	st := prState{base: req.Base, title: deref(req.Title), body: deref(req.Body)}
	known := true // the whole PR text is known (a create, or an edit whose live PR was read)
	if req.Op == "edit" {
		if st, known = editedPR(ctx, req); !known {
			// Live PR unreadable: judge only what the edit sets, as far as it can be judged alone.
			st = prState{title: deref(req.Title), body: deref(req.Body)}
		}
	}
	run := precheckExec // read once: a scan left running after we return must not see a later replacement
	git := func(args ...string) (string, bool) {
		out, _, code, err := run(ctx, "", nil, "git", args...)
		return strings.TrimSpace(out), err == nil && code == 0
	}
	root, ok := git("rev-parse", "--show-toplevel")
	if !ok {
		return nil, false
	}
	exists := func(script string) bool {
		_, err := os.Stat(root + "/" + script)
		return err == nil
	}
	head, _ := git("branch", "--show-current")
	ref := ""
	var files []string
	if st.base != "" {
		ref = "origin/" + st.base
		if out, ok := git("diff", "--name-only", ref+"...HEAD"); ok {
			files = strings.Fields(out)
			if files == nil {
				files = []string{}
			}
		}
	}

	// Cheap judgments first, in this goroutine: no process waits on them.
	var problems []string
	if exists(changelogScript) && st.base != upstreamBase && (known || req.Body != nil) {
		problems = append(problems, guard.ChangelogProblems(st.title, st.body, head, files)...)
	}
	if known && ref != "" {
		if raw, ok := git("show", ref+":"+guard.RepoRulesFile); ok {
			if ps, err := guard.RepoRulesProblems([]byte(raw), st.title, st.body); err == nil {
				problems = append(problems, ps...)
			}
		}
	}

	// Node scripts: the public-fork text rule (about a second) and, on a create, the identity scan. The scan runs under its
	// own context so cheap failures can end it early.
	runNode := func(ctx context.Context, script string, env, args []string, onFail func(stdout, stderr string) []string) <-chan []string {
		ch := make(chan []string, 1)
		if !exists(script) {
			ch <- nil
			return ch
		}
		go func() {
			out, errOut, code, err := run(ctx, root, env, "node", append([]string{script}, args...)...)
			if err == nil && code == 1 { // 1 is a violation; 2, a kill and a start error mean "could not judge"
				ch <- onFail(out, errOut)
				return
			}
			ch <- nil
		}()
		return ch
	}
	scanCtx, stopScan := context.WithCancel(ctx)
	defer stopScan()
	var identity <-chan []string
	if req.Op == "create" && (files == nil || len(files) > 0) {
		args := []string{"--tree", "HEAD"}
		if files != nil && len(files) <= identityOnlyLimit {
			for _, f := range files {
				args = append(args, "--only", f)
			}
		}
		identity = runNode(scanCtx, identityScript, nil, args, func(_, stderr string) []string {
			return []string{"Identity literals: " + strings.Join(strings.Split(strings.TrimSpace(stderr), "\n"), "\n     ")}
		})
	}
	if st.title != "" || st.body != "" {
		forkOut := runNode(ctx, publicForkScript, []string{"PR_TITLE=" + st.title, "PR_BODY=" + st.body}, []string{"--text-only"}, func(out, _ string) []string {
			var ps []string
			for _, l := range strings.Split(out, "\n") {
				if l = strings.TrimSpace(l); strings.HasPrefix(l, "::error") {
					if i := strings.Index(l, "::public-fork-guard "); i >= 0 {
						ps = append(ps, "PR text: "+l[i+2:])
					}
				}
			}
			return ps
		})
		problems = append(problems, <-forkOut...)
	}
	if identity == nil {
		return problems, false
	}
	if len(problems) > 0 {
		// Report what is already known; do not wait for the scan.
		stopScan()
		return problems, true
	}
	return <-identity, false
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

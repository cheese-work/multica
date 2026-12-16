package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

var gitPRCmd = &cobra.Command{
	Use:   "pr create|edit|ready|draft|comment|close|merge",
	Short: "Operate on this run's own pull request through the daemon's broker",
	Long: "Creates a PR from the task branch, edits its title or body, marks it ready, converts it back to a draft, comments on it, or closes it unmerged.\n" +
		"Only a PR whose head is this run's task branch, or a task branch of the same issue left by an earlier run\n" +
		"(any agent), is accepted: edit and comment take an open PR, ready and close an open draft, draft an open PR that is ready for review\n" +
		"(what `gh pr ready --undo` does, for a run that resolves a merge conflict). A PR of another\n" +
		"issue or on a non-agent branch is refused. There is no review approval.\n" +
		"`merge <number> --match-head-commit <sha> [--squash|--merge] [--repo owner/repo]` is the one operation on another agent's PR:\n" +
		"the broker merges it (or queues it when the base enforces a merge queue) only while its head is exactly <sha>, it is open and\n" +
		"ready for review, the server's record shows this run's agent did not write or continue it, and the repository passes the workspace\n" +
		"repository allowlist. It needs an owned checkout. Without --squash or --merge the PR title's tag decides.\n" +
		"The body comes from --body or --body-file (\"-\" reads stdin). The `gh` wrapper in a restricted run maps\n" +
		"`gh pr create|edit|ready [--undo]|comment|close` to this command (--gh-args), because its own token is read-only.\n" +
		"Before create or edit it checks the PR text on this machine (Changelog line, the base's .github/agent-rules.yml, the\n" +
		"public-fork name rule, identity literals) and stops with one fix per problem. The [merge] or [squash] tag is added for you.",
	Args: cobra.ArbitraryArgs,
	RunE: runGitPR,
}

func init() {
	gitCmd.AddCommand(gitPRCmd)
	f := gitPRCmd.Flags()
	f.Int("number", 0, "PR number (edit, ready, draft, comment, close)")
	f.String("title", "", "PR title (create, edit)")
	f.String("body", "", "PR body (create, edit) or comment text (comment)")
	f.String("base", "", "Base branch (create)")
	f.String("body-file", "", "Read the PR body or comment text from a file (\"-\" for stdin)")
	f.Bool("draft", false, "Create as a draft")
	f.Bool("no-precheck", false, "Skip the local Changelog, repo-rule, public-fork and identity-literal check before create or edit")
	f.String("match-head-commit", "", "Full head SHA the PR must still have (merge, required)")
	f.String("repo", "", "owner/repo of the PR (merge); defaults to this run's repository")
	f.Bool("squash", false, "Merge with a squash commit (merge)")
	f.Bool("merge", false, "Merge with a merge commit (merge)")
	f.Bool("gh-args", false, "Parse the arguments literally as `gh pr ...` arguments")
}

func runGitPR(cmd *cobra.Command, args []string) error {
	sock := os.Getenv(broker.SocketEnv)
	if sock == "" {
		return fmt.Errorf("%s is not set: this run has no push broker", broker.SocketEnv)
	}
	f := cmd.Flags()
	var req broker.PRRequest
	if ghArgs, _ := f.GetBool("gh-args"); ghArgs {
		var err error
		if broker.IsGHPRMerge(args) {
			mreq, err := broker.ParseGHMergeArgs(args, nil)
			if err != nil {
				return err
			}
			return runMergeRequest(cmd, sock, mreq)
		}
		if req, err = broker.ParseGHPRArgs(args, func(p string) (string, error) { return readBodyFile(cmd, p) }); err != nil {
			return err
		}
		return runPRRequest(cmd, sock, req)
	}
	if len(args) >= 1 && args[0] == "merge" {
		return runGitPRMerge(cmd, sock, args[1:])
	}
	if len(args) != 1 {
		return errors.New("usage: multica git pr create|edit|ready|draft|comment|close [flags] | merge <number> --match-head-commit <sha> [--squash|--merge]")
	}
	req.Op = args[0]
	req.Number, _ = f.GetInt("number")
	req.Base, _ = f.GetString("base")
	req.Draft, _ = f.GetBool("draft")
	for name, dst := range map[string]**string{"title": &req.Title, "body": &req.Body} {
		if f.Changed(name) {
			v, _ := f.GetString(name)
			*dst = &v
		}
	}
	if f.Changed("body-file") {
		if f.Changed("body") {
			return errors.New("--body and --body-file are mutually exclusive")
		}
		p, _ := f.GetString("body-file")
		text, err := readBodyFile(cmd, p)
		if err != nil {
			return err
		}
		req.Body = &text
	}
	return runPRRequest(cmd, sock, req)
}

// runGitPRMerge builds a merge request from `merge <number>` and its flags.
func runGitPRMerge(cmd *cobra.Command, sock string, args []string) error {
	f := cmd.Flags()
	req := broker.MergeRequest{}
	req.Repo, _ = f.GetString("repo")
	req.MatchHead, _ = f.GetString("match-head-commit")
	squash, _ := f.GetBool("squash")
	merge, _ := f.GetBool("merge")
	switch {
	case squash && merge:
		return errors.New("--squash and --merge are mutually exclusive")
	case squash:
		req.Method = "squash"
	case merge:
		req.Method = "merge"
	}
	if n, _ := f.GetInt("number"); n > 0 && len(args) == 0 {
		req.Number = n
	} else if len(args) == 1 {
		n, err := strconv.Atoi(strings.TrimPrefix(args[0], "#"))
		if err != nil || n <= 0 {
			return fmt.Errorf("%q is not a PR number", args[0])
		}
		req.Number = n
	} else {
		return errors.New("usage: multica git pr merge <number> --match-head-commit <sha> [--squash|--merge] [--repo owner/repo]")
	}
	return runMergeRequest(cmd, sock, req)
}

func runMergeRequest(cmd *cobra.Command, sock string, req broker.MergeRequest) error {
	res, err := broker.Merge(cmd.Context(), sock, req)
	if err != nil {
		return err
	}
	verb := "merged"
	if res.Queued {
		verb = "queued for merge"
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "#%d %s (%s, %s)\n", res.Number, verb, res.Method, res.URL)
	return err
}

// readBodyFile reads a PR body from a file, or from stdin for "-".
func readBodyFile(cmd *cobra.Command, path string) (string, error) {
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(cmd.InOrStdin())
	} else {
		b, err = os.ReadFile(path)
	}
	return string(b), err
}

func runPRRequest(cmd *cobra.Command, sock string, req broker.PRRequest) error {
	if err := precheckPR(cmd, req); err != nil {
		return err
	}
	if req.Repo == "" {
		// A run that works in several repositories needs the broker told which
		// one this checkout is; without an origin it acts on the first pin.
		req.Repo = broker.OriginSlug(".")
	}
	res, err := broker.PR(cmd.Context(), sock, req)
	if err != nil {
		return err
	}
	if res.Note != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "note: %s\n", res.Note)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "#%d %s\n", res.Number, res.URL)
	return err
}

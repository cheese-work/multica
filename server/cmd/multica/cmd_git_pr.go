package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

var gitPRCmd = &cobra.Command{
	Use:   "pr create|edit|ready|draft|comment|close",
	Short: "Operate on this run's own pull request through the daemon's broker",
	Long: "Creates a PR from the task branch, edits its title or body, marks it ready, converts it back to a draft, comments on it, or closes it unmerged.\n" +
		"Only a PR whose head is this run's task branch, or a task branch of the same issue left by an earlier run\n" +
		"(any agent), is accepted: edit and comment take an open PR, ready and close an open draft, draft an open PR that is ready for review\n" +
		"(what `gh pr ready --undo` does, for a run that resolves a merge conflict). A PR of another\n" +
		"issue or on a non-agent branch is refused. There is no merge and no review approval.\n" +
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
		if req, err = broker.ParseGHPRArgs(args, func(p string) (string, error) { return readBodyFile(cmd, p) }); err != nil {
			return err
		}
		return runPRRequest(cmd, sock, req)
	}
	if len(args) != 1 {
		return errors.New("usage: multica git pr create|edit|ready|draft|comment|close [flags]")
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
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "#%d %s\n", res.Number, res.URL)
	return err
}

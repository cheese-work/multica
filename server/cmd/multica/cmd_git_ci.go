package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/daemon/broker"
)

var gitCICmd = &cobra.Command{
	Use:   "ci",
	Short: "CI operations on this run's own pull request through the daemon's broker",
}

var gitCIRerunCmd = &cobra.Command{
	Use:   "rerun [--pr N]",
	Short: "Rerun the failed jobs of the failed CI run on this task's pull request",
	Long: "Reruns the failed jobs of the workflow run that failed on the head of a PR of this task, once.\n" +
		"Without --pr the PR is the open PR of the task branch. The broker holds the only credential that may\n" +
		"rerun a workflow, mints it for this one call and revokes it. It refuses unless the PR is this run's own\n" +
		"(or an open PR of the same issue), the failed run belongs to the PR's current head, and the run is on\n" +
		"attempt 1. A refusal names its reason (ci_*): there is nothing to hand to a person, so do not ask for a rerun.\n" +
		"The reply is the receipt: the PR, the head and each run that was rerun.",
	Args: cobra.NoArgs,
	RunE: runGitCIRerun,
}

func init() {
	gitCmd.AddCommand(gitCICmd)
	gitCICmd.AddCommand(gitCIRerunCmd)
	gitCIRerunCmd.Flags().Int("pr", 0, "PR number (default: the open PR of the task branch)")
}

func runGitCIRerun(cmd *cobra.Command, _ []string) error {
	sock := os.Getenv(broker.SocketEnv)
	if sock == "" {
		return fmt.Errorf("%s is not set: this run has no push broker", broker.SocketEnv)
	}
	n, _ := cmd.Flags().GetInt("pr")
	if n < 0 {
		return errors.New("--pr must be a PR number")
	}
	res, err := broker.CIRerun(cmd.Context(), sock, broker.CIRerunRequest{PR: n})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	sha := res.HeadSHA
	if len(sha) > 12 {
		sha = sha[:12]
	}
	fmt.Fprintf(out, "#%d %s head %s\n", res.PR, res.URL, sha)
	for _, r := range res.Runs {
		fmt.Fprintf(out, "reran failed jobs of run %d %s(attempt %d)\n", r.RunID, nameSpace(r.Name), r.Attempt)
	}
	if res.ReceiptError != "" {
		fmt.Fprintf(out, "warning: closing receipt not stored: %s\n", res.ReceiptError)
	}
	return nil
}

func nameSpace(name string) string {
	if name == "" {
		return ""
	}
	return name + " "
}

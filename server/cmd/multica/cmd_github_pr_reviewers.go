package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// CHE-12340 (part 2 of CHE-12334): read the reviewer agents capability routing
// picks for one PR, so a script only posts the request.

var githubPRReviewersCmd = &cobra.Command{
	Use:   "pr-reviewers",
	Short: "Show the reviewer agents to request for a pull request (a lab other than the author's)",
	Long: "Prints the reviewer agents the workspace capability_routing table picks for --pr, linked to --issue, in routing order.\n" +
		"Each reviewer is reachable and of a lab other than the PR author's (RGS-1). The PR author never counts.\n" +
		"The server returns facts only; the caller posts the request. Exit is non-zero when the server answers 400 (bad repo, pr or issue),\n" +
		"404 (PR not stored, or no such issue) or 409 (the issue is not linked to the PR, or \"review-gate: provider diversity not satisfiable\":\n" +
		"no reachable reviewer of another lab is routed, or the PR author is unknown).",
	Example: "  multica github pr-reviewers --repo OWNER/NAME --pr 206 --issue CHE-10198 --output json",
	Args:    exactArgs(0),
	RunE:    runGitHubPRReviewers,
}

func init() {
	githubCmd.AddCommand(githubPRReviewersCmd)
	githubPRReviewersCmd.Flags().String("repo", "", "Repository as OWNER/NAME (required)")
	githubPRReviewersCmd.Flags().Int("pr", 0, "Pull request number (required)")
	githubPRReviewersCmd.Flags().String("issue", "", "Issue identifier or UUID linked to the PR (required)")
	githubPRReviewersCmd.Flags().String("output", "table", "Output format: table or json")
}

type githubPRReviewers struct {
	Repo     string `json:"repo"`
	PR       int    `json:"pr"`
	PRAuthor *struct {
		AgentName string `json:"agent_name"`
		Lab       string `json:"lab"`
	} `json:"pr_author"`
	Reviewers []struct {
		AgentID   string `json:"agent_id"`
		AgentName string `json:"agent_name"`
		Lab       string `json:"lab"`
	} `json:"reviewers"`
}

func runGitHubPRReviewers(cmd *cobra.Command, _ []string) error {
	repo, _ := cmd.Flags().GetString("repo")
	pr, _ := cmd.Flags().GetInt("pr")
	issue, _ := cmd.Flags().GetString("issue")
	switch {
	case repo == "":
		return fmt.Errorf("--repo is required (OWNER/NAME)")
	case pr < 1:
		return fmt.Errorf("--pr is required (a positive number)")
	case issue == "":
		return fmt.Errorf("--issue is required")
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var raw json.RawMessage
	query := url.Values{"repo": {repo}, "pr": {strconv.Itoa(pr)}, "issue": {issue}}
	if err := client.GetJSON(ctx, "/api/github/pull-requests/reviewers?"+query.Encode(), &raw); err != nil {
		return fmt.Errorf("read pr reviewers: %w", err)
	}
	if output, _ := cmd.Flags().GetString("output"); output == "json" {
		return cli.PrintJSON(os.Stdout, raw)
	}
	var resp githubPRReviewers
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("read pr reviewers: %w", err)
	}
	fmt.Printf("%s#%d\n", resp.Repo, resp.PR)
	if resp.PRAuthor != nil {
		fmt.Printf("author: %s (%s)\n", resp.PRAuthor.AgentName, labOrUnknown(resp.PRAuthor.Lab))
	} else {
		fmt.Println("author: unknown")
	}
	rows := make([][]string, 0, len(resp.Reviewers))
	for _, r := range resp.Reviewers {
		rows = append(rows, []string{r.AgentName, labOrUnknown(r.Lab), r.AgentID})
	}
	cli.PrintTable(os.Stdout, []string{"REVIEWER", "LAB", "AGENT_ID"}, rows)
	return nil
}

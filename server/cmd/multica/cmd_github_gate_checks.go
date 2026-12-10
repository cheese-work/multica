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

// CHE-12341 (CHE-12334 part 3): read the in_review gate check results of one PR head.

var githubGateChecksCmd = &cobra.Command{
	Use:   "gate-checks",
	Short: "Show whether the checks and the security-gate pass on the exact head of a pull request",
	Long: "Prints the stored check results the in_review gate needs for --head: whether every check on the newest run is green (a red newest run fails even when an older run was green), whether the security-gate status succeeded, and `pass` when both hold.\n" +
		"CI is never reported green when --head is no longer the PR's newest head, when the stored checks belong to another head, or when no check succeeded. The server returns facts only; any merge rule lives in the caller.\n" +
		"Exit is non-zero when the server answers 400 (bad repo, pr, head or issue), 404 (PR not stored, or no such issue) or 409 (the issue is not linked to the PR).",
	Example: "  multica github gate-checks --repo OWNER/NAME --pr 206 --head <40-char-sha> --issue CHE-12341 --output json",
	Args:    exactArgs(0),
	RunE:    runGitHubGateChecks,
}

func init() {
	githubCmd.AddCommand(githubGateChecksCmd)
	githubGateChecksCmd.Flags().String("repo", "", "Repository as OWNER/NAME (required)")
	githubGateChecksCmd.Flags().Int("pr", 0, "Pull request number (required)")
	githubGateChecksCmd.Flags().String("head", "", "Exact 40-character head commit SHA (required)")
	githubGateChecksCmd.Flags().String("issue", "", "Issue identifier or UUID linked to the PR (required)")
	githubGateChecksCmd.Flags().String("output", "table", "Output format: table or json")
}

type githubGateChecks struct {
	Repo         string `json:"repo"`
	PR           int    `json:"pr"`
	HeadSHA      string `json:"head_sha"`
	ChecksRollup string `json:"checks_rollup"`
	CIGreen      bool   `json:"ci_green"`
	CIReason     string `json:"ci_reason"`
	Checks       []struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		State      string `json:"state"`
	} `json:"checks"`
	SecurityGate struct {
		State   string `json:"state"`
		Success bool   `json:"success"`
	} `json:"security_gate"`
	Pass bool `json:"pass"`
}

func runGitHubGateChecks(cmd *cobra.Command, _ []string) error {
	repo, _ := cmd.Flags().GetString("repo")
	pr, _ := cmd.Flags().GetInt("pr")
	head, _ := cmd.Flags().GetString("head")
	issue, _ := cmd.Flags().GetString("issue")
	switch {
	case repo == "":
		return fmt.Errorf("--repo is required (OWNER/NAME)")
	case pr < 1:
		return fmt.Errorf("--pr is required (a positive number)")
	case head == "":
		return fmt.Errorf("--head is required (the exact 40-character SHA)")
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
	query := url.Values{"repo": {repo}, "pr": {strconv.Itoa(pr)}, "head": {head}, "issue": {issue}}
	if err := client.GetJSON(ctx, "/api/github/pull-requests/gate-checks?"+query.Encode(), &raw); err != nil {
		return fmt.Errorf("read gate checks: %w", err)
	}
	if output, _ := cmd.Flags().GetString("output"); output == "json" {
		return cli.PrintJSON(os.Stdout, raw)
	}
	var resp githubGateChecks
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("read gate checks: %w", err)
	}
	fmt.Printf("%s#%d head %s\n", resp.Repo, resp.PR, resp.HeadSHA)
	if resp.CIGreen {
		fmt.Println("ci green: yes")
	} else {
		fmt.Printf("ci green: no (%s)\n", resp.CIReason)
	}
	fmt.Printf("security-gate: %s\n", resp.SecurityGate.State)
	if resp.Pass {
		fmt.Println("gate: PASS")
	} else {
		fmt.Println("gate: FAIL")
	}
	rows := make([][]string, 0, len(resp.Checks))
	for _, c := range resp.Checks {
		rows = append(rows, []string{c.Name, c.Status, c.Conclusion, c.State})
	}
	cli.PrintTable(os.Stdout, []string{"CHECK", "STATUS", "CONCLUSION", "STATE"}, rows)
	return nil
}

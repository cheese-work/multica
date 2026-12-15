package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// `multica recovery-claim list|reconcile` reads and settles the claims that
// hold the workspace's paced recovery slots. Owner/admin only; the server
// enforces it and refuses machine credentials.

var recoveryClaimCmd = &cobra.Command{
	Use:   "recovery-claim",
	Short: "Inspect and reconcile recovery claims that hold paced retry slots",
}

var recoveryClaimListCmd = &cobra.Command{
	Use:   "list",
	Short: "List open recovery claims, oldest first (owner/admin only)",
	Args:  cobra.NoArgs,
	RunE:  runRecoveryClaimList,
}

var recoveryClaimReconcileCmd = &cobra.Command{
	Use:   "reconcile",
	Short: "Free stale recovery claims that have no live task behind them (owner/admin only)",
	Long: "Runs the reaper, then settles stale open claims whose task is not live as reconciled, one bounded batch (200) per run.\n" +
		"When more may remain the command says so; run it again.\n" +
		"A claim whose task is queued, dispatched or running, or whose autopilot run has not finished, is never touched.",
	Args: cobra.NoArgs,
	RunE: runRecoveryClaimReconcile,
}

func init() {
	rootCmd.AddCommand(recoveryClaimCmd)
	recoveryClaimCmd.AddCommand(recoveryClaimListCmd, recoveryClaimReconcileCmd)

	recoveryClaimListCmd.Flags().Int("limit", 200, "Most claims to list per page (server max 500)")
	recoveryClaimListCmd.Flags().String("cursor", "", "Continue after this page token (the next_cursor of a previous page)")
	recoveryClaimListCmd.Flags().Bool("all", false, "Follow every page and list all open claims")
	recoveryClaimListCmd.Flags().String("output", "table", "Output format: table or json")
	recoveryClaimReconcileCmd.Flags().String("claim-id", "", "Reconcile only this claim")
	recoveryClaimReconcileCmd.Flags().String("output", "table", "Output format: table or json")
}

type recoveryClaimRow struct {
	ID              string  `json:"id"`
	State           string  `json:"state"`
	Mode            string  `json:"mode"`
	IssueID         *string `json:"issue_id"`
	FailedTaskID    string  `json:"failed_task_id"`
	SuccessorTaskID *string `json:"successor_task_id"`
	ClaimedAt       string  `json:"claimed_at"`
	AgeSeconds      int64   `json:"age_seconds"`
	Stale           bool    `json:"stale"`
	Live            bool    `json:"live"`
	Paced           bool    `json:"paced"`
}

// recoveryClaimPage is one page of the list, or every page with --all.
type recoveryClaimPage struct {
	Claims     []recoveryClaimRow `json:"claims"`
	NextCursor *string            `json:"next_cursor"`
}

func runRecoveryClaimList(cmd *cobra.Command, _ []string) error {
	wsID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	query := url.Values{}
	if cmd.Flags().Changed("limit") {
		n, _ := cmd.Flags().GetInt("limit")
		if n < 1 {
			return fmt.Errorf("invalid --limit %d: must be at least 1", n)
		}
		query.Set("limit", strconv.Itoa(n))
	}
	cursor, _ := cmd.Flags().GetString("cursor")
	all, _ := cmd.Flags().GetBool("all")
	if all && cursor != "" {
		return fmt.Errorf("--all and --cursor cannot be used together")
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	page := recoveryClaimPage{Claims: []recoveryClaimRow{}}
	for {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		path := "/api/workspaces/" + wsID + "/recovery-claims"
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		var got recoveryClaimPage
		if err := client.GetJSON(ctx, path, &got); err != nil {
			return err
		}
		page.Claims = append(page.Claims, got.Claims...)
		page.NextCursor = got.NextCursor
		if !all || got.NextCursor == nil {
			break
		}
		cursor = *got.NextCursor
	}
	if out, _ := cmd.Flags().GetString("output"); out == "json" {
		return cli.PrintJSON(os.Stdout, page)
	}
	rows := make([][]string, 0, len(page.Claims))
	for _, c := range page.Claims {
		rows = append(rows, []string{
			c.ID, c.State, optionalCell(c.IssueID), c.FailedTaskID, optionalCell(c.SuccessorTaskID),
			formatAge(c.AgeSeconds), recoveryClaimSlot(c), recoveryClaimFlag(c),
		})
	}
	cli.PrintTable(os.Stdout, []string{"CLAIM", "STATE", "ISSUE", "FAILED TASK", "SUCCESSOR TASK", "AGE", "SLOT", "STATUS"}, rows)
	if page.NextCursor != nil {
		fmt.Fprintf(os.Stdout, "\nMore claims follow. Continue with --cursor %s, or list everything with --all.\n", *page.NextCursor)
	}
	return nil
}

func optionalCell(v *string) string {
	if v == nil {
		return "-"
	}
	return *v
}

// recoveryClaimSlot says whether the claim counts toward wait_cap. A
// native_resume claim is listed but exempt: reconciling it frees no slot.
func recoveryClaimSlot(c recoveryClaimRow) string {
	if c.Paced {
		return "paced"
	}
	return "exempt"
}

// recoveryClaimFlag says whether reconcile would take the claim.
func recoveryClaimFlag(c recoveryClaimRow) string {
	switch {
	case c.Live:
		return "live"
	case c.Stale:
		return "stale"
	default:
		return "fresh"
	}
}

func runRecoveryClaimReconcile(cmd *cobra.Command, _ []string) error {
	wsID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	body := map[string]string{}
	if id, _ := cmd.Flags().GetString("claim-id"); id != "" {
		body["claim_id"] = id
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result struct {
		Reconciled int  `json:"reconciled"`
		More       bool `json:"more"`
	}
	if err := client.PostJSON(ctx, "/api/workspaces/"+wsID+"/recovery-claims/reconcile", body, &result); err != nil {
		return err
	}
	if out, _ := cmd.Flags().GetString("output"); out == "json" {
		return cli.PrintJSON(os.Stdout, result)
	}
	fmt.Fprintf(os.Stdout, "reconciled %d recovery claim(s)\n", result.Reconciled)
	if result.More {
		fmt.Fprintln(os.Stdout, "More stale claims may remain: this run is bounded to one batch. Run reconcile again.")
	}
	return nil
}

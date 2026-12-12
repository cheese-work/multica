package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// Scoped graceful stop (CHE-12569). Both commands ask running agent turns to
// wind down (checkpoint, save partial work, arm a continuation) through one
// system notice. Neither cancels a task; `multica agent cancel-tasks` style
// hard cancels stay separate.

var issueDrainCmd = &cobra.Command{
	Use:   "drain <issue>...",
	Short: "Ask the agents running on issues to stop gracefully",
	Long: "Sends one system notice to every running agent turn on the given issues, asking it to " +
		"post a checkpoint, save partial work and stop. Nothing is cancelled; a turn that ignores " +
		"the notice keeps running. A repeat call does not notify a turn twice.",
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return fmt.Errorf("requires at least one issue")
		}
		return nil
	},
	RunE: runIssueDrain,
}

var agentDrainCmd = &cobra.Command{
	Use:   "drain [<agent>]",
	Short: "Ask running agent turns to stop gracefully",
	Long: "Sends one system notice to every running turn of the agent (or, with --all, of every agent " +
		"in the workspace; owner or admin only), asking it to post a checkpoint, save partial work and " +
		"stop. Nothing is cancelled. A repeat call does not notify a turn twice.",
	Args: cobra.MaximumNArgs(1),
	RunE: runAgentDrain,
}

func init() {
	issueCmd.AddCommand(issueDrainCmd)
	agentCmd.AddCommand(agentDrainCmd)
	issueDrainCmd.Flags().String("output", "table", "Output format: table or json")
	agentDrainCmd.Flags().String("output", "table", "Output format: table or json")
	agentDrainCmd.Flags().Bool("all", false, "Drain every agent in the workspace (owner or admin only)")
}

func runIssueDrain(cmd *cobra.Command, args []string) error {
	return postDrain(cmd, map[string]any{"issue_ids": args})
}

func runAgentDrain(cmd *cobra.Command, args []string) error {
	all, _ := cmd.Flags().GetBool("all")
	switch {
	case all && len(args) > 0:
		return fmt.Errorf("pass either an agent or --all, not both")
	case !all && len(args) == 0:
		return fmt.Errorf("pass an agent or --all")
	case all:
		return postDrain(cmd, map[string]any{"all": true})
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	agentID, err := resolveAgent(ctx, client, args[0])
	if err != nil {
		return err
	}
	return postDrain(cmd, map[string]any{"agent_id": agentID})
}

func postDrain(cmd *cobra.Command, body map[string]any) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var result map[string]any
	if err := client.PostJSON(ctx, "/api/tasks/graceful-stop", body, &result); err != nil {
		return fmt.Errorf("drain tasks: %w", err)
	}
	if output, _ := cmd.Flags().GetString("output"); output == "json" {
		return cli.PrintJSON(os.Stdout, result)
	}
	steered, _ := result["steered"].(float64)
	if steered == 0 {
		fmt.Println("No running turn to stop (none running, already notified, or the runtime cannot take a notice).")
		return nil
	}
	fmt.Printf("Asked %d running turn(s) to stop gracefully.\n", int(steered))
	return nil
}

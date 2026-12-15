package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// Gate evaluation evidence (CHE-10255, CHE-9779 step 5): what each entry gate of
// a step with a plugin gate decided on each write, read from
// /api/issue-workflows/{id}/gate-evaluations. With --compare, the core gate and
// the plugin gate that replaces it are paired per attempt and each attempt
// prints match, mismatch, gap, error or stale.

var workflowGateEvaluationsCmd = &cobra.Command{
	Use:   "gate-evaluations <workflow-id> [--compare <core-gate> <plugin-gate>]",
	Short: "Read the gate evaluations of a workflow, or compare a core gate with its plugin gate",
	Long: `Read the evidence rows of the entry gates of a workflow's steps that name a
plugin gate. --since and --until take an RFC 3339 time or a duration back from
now (24h); the default is the last 24 hours.

With --compare the two gates that follow it are paired per attempt:

  multica workflow gate-evaluations <id> --since 72h --compare qa_proof 'plugin(com.example.qa, qa-proof)' --output json

Each attempt prints match (equal verdicts), mismatch, error (a gate or its
plugin failed, or an attempt lacks a row), stale (the write was refused with 409)
or gap (a committed move into the step with no row, from issue activity).`,
	Args: func(cmd *cobra.Command, args []string) error {
		compare, _ := cmd.Flags().GetBool("compare")
		want := 1
		if compare {
			want = 3
		}
		if len(args) != want {
			if compare {
				return fmt.Errorf("--compare takes the workflow id, then the core gate and the plugin gate; got %d args", len(args))
			}
			return fmt.Errorf("accepts the workflow id; got %d args (the two gates go with --compare)", len(args))
		}
		return nil
	},
	RunE: runWorkflowGateEvaluations,
}

func init() {
	workflowCmd.AddCommand(workflowGateEvaluationsCmd)
	f := workflowGateEvaluationsCmd.Flags()
	f.String("since", "", "Start of the window: an RFC 3339 time or a duration back from now (default 24h)")
	f.String("until", "", "End of the window: an RFC 3339 time or a duration back from now (default now)")
	f.Int("limit", 0, "Most rows to read, 1-5000 (0 keeps the server default of 1000)")
	f.Bool("compare", false, "Compare a core gate with a plugin gate: pass both after the workflow id")
	f.String("output", "json", "Output format: table or json")
}

// gateTime turns a --since/--until value into an RFC 3339 time. A duration
// counts back from now.
func gateTime(value string, now time.Time) (string, error) {
	if value == "" {
		return "", nil
	}
	if d, err := time.ParseDuration(value); err == nil {
		return now.Add(-d).UTC().Format(time.RFC3339), nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return "", fmt.Errorf("%q is neither an RFC 3339 time nor a duration like 24h", value)
	}
	return t.UTC().Format(time.RFC3339), nil
}

func runWorkflowGateEvaluations(cmd *cobra.Command, args []string) error {
	now := time.Now()
	query := url.Values{}
	for _, name := range []string{"since", "until"} {
		raw, _ := cmd.Flags().GetString(name)
		value, err := gateTime(raw, now)
		if err != nil {
			return fmt.Errorf("--%s: %w", name, err)
		}
		if value != "" {
			query.Set(name, value)
		}
	}
	if limit, _ := cmd.Flags().GetInt("limit"); limit != 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	compare, _ := cmd.Flags().GetBool("compare")
	if compare {
		query.Set("compare_core", args[1])
		query.Set("compare_plugin", args[2])
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	path := "/api/issue-workflows/" + url.PathEscape(args[0]) + "/gate-evaluations"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var result map[string]any
	if err := client.GetJSON(ctx, path, &result); err != nil {
		return fmt.Errorf("gate evaluations: %w", err)
	}
	if output, _ := cmd.Flags().GetString("output"); output == "json" {
		return cli.PrintJSON(os.Stdout, result)
	}
	if truncated, _ := result["truncated"].(bool); truncated {
		fmt.Fprintln(os.Stderr, "warning: more rows matched than --limit allows; narrow the window")
	}
	if compare {
		attempts, _ := result["attempts"].([]any)
		rows := make([][]string, 0, len(attempts))
		for _, raw := range attempts {
			a, _ := raw.(map[string]any)
			rows = append(rows, []string{
				strVal(a, "result"), strVal(a, "at"), strVal(a, "issue_id"), strVal(a, "to_status"),
				sideVerdict(a, "core"), sideVerdict(a, "plugin"), strVal(a, "write_outcome"),
			})
		}
		cli.PrintTable(os.Stdout, []string{"RESULT", "AT", "ISSUE", "TO", "CORE", "PLUGIN", "OUTCOME"}, rows)
		return nil
	}
	evaluations, _ := result["evaluations"].([]any)
	rows := make([][]string, 0, len(evaluations))
	for _, raw := range evaluations {
		e, _ := raw.(map[string]any)
		rows = append(rows, []string{
			strVal(e, "created_at"), strVal(e, "attempt_id"), strVal(e, "issue_id"), strVal(e, "to_status"),
			strVal(e, "gate"), strVal(e, "verdict"), strVal(e, "write_outcome"),
		})
	}
	cli.PrintTable(os.Stdout, []string{"AT", "ATTEMPT", "ISSUE", "TO", "GATE", "VERDICT", "OUTCOME"}, rows)
	return nil
}

func sideVerdict(attempt map[string]any, side string) string {
	s, _ := attempt[side].(map[string]any)
	return strVal(s, "verdict")
}

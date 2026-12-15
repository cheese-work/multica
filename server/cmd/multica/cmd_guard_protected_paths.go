package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// The push broker refuses a change to any path matching the workspace
// protected-path policy (CHE-2216 3.2). These commands manage the stored
// policy rows; the broker reads the policy on every push, so a change applies
// to the next push. Only a person with the owner or admin role may write: the
// server answers 403 to an agent credential or a plain member.

var protectedPathsCmd = &cobra.Command{
	Use:   "protected-paths",
	Short: "List and edit the workspace protected-path policy the push broker enforces",
	Long: `List and edit the workspace protected-path policy. The push broker refuses a
change to any path that matches a pattern in the policy named "default".

Until a policy is written, a workspace uses the built-in one (source "initial").
Every write is audited and takes effect on the next push. Writes need the owner
or admin role and a person's login: an agent credential gets 403.`,
}

var protectedPathsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the policies and their patterns",
	Args:  cobra.NoArgs,
	RunE:  runProtectedPathsList,
}

var protectedPathsSetCmd = &cobra.Command{
	Use:   "set <pattern>...",
	Short: "Replace the policy with exactly these patterns (1 to 64)",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runProtectedPathsSet,
}

var protectedPathsAddCmd = &cobra.Command{
	Use:   "add <pattern>...",
	Short: "Add patterns to the policy (starts from the built-in policy when none is stored)",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runProtectedPathsAdd,
}

var protectedPathsRemoveCmd = &cobra.Command{
	Use:   "remove <pattern>...",
	Short: "Remove patterns from the policy",
	Long: `Remove patterns from the policy. A pattern that is not in the policy is an
error. The policy cannot be left empty: to drop the last pattern, use "reset"
to fall back to the built-in policy.`,
	Args: cobra.MinimumNArgs(1),
	RunE: runProtectedPathsRemove,
}

var protectedPathsResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Delete the stored policy so the built-in policy applies again",
	Args:  cobra.NoArgs,
	RunE:  runProtectedPathsReset,
}

// protectedPathPolicyName mirrors the server's name rule.
var protectedPathPolicyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const maxProtectedPathPatterns = 64

func init() {
	protectedPathsCmd.PersistentFlags().String("name", "default", `Policy name; the push broker enforces "default"`)
	for _, c := range []*cobra.Command{protectedPathsListCmd, protectedPathsSetCmd, protectedPathsAddCmd, protectedPathsRemoveCmd} {
		c.Flags().String("output", "table", "Output format: table or json")
	}
	protectedPathsCmd.AddCommand(protectedPathsListCmd, protectedPathsSetCmd, protectedPathsAddCmd, protectedPathsRemoveCmd, protectedPathsResetCmd)
	guardCmd.AddCommand(protectedPathsCmd)
}

type protectedPathPolicyRow struct {
	Name      string   `json:"name"`
	Patterns  []string `json:"patterns"`
	Source    string   `json:"source"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

func protectedPathsPath(client *cli.APIClient, name string) string {
	p := "/api/workspaces/" + url.PathEscape(client.WorkspaceID) + "/protected-path-policies"
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

func protectedPathsName(cmd *cobra.Command) (string, error) {
	name, _ := cmd.Flags().GetString("name")
	if !protectedPathPolicyName.MatchString(name) {
		return "", fmt.Errorf("invalid policy name %q", name)
	}
	return name, nil
}

func printProtectedPathRows(cmd *cobra.Command, rows []protectedPathPolicyRow) error {
	if out, _ := cmd.Flags().GetString("output"); out == "table" {
		table := make([][]string, 0, len(rows))
		for _, r := range rows {
			table = append(table, []string{r.Name, r.Source, strings.Join(r.Patterns, ", ")})
		}
		cli.PrintTable(os.Stdout, []string{"NAME", "SOURCE", "PATTERNS"}, table)
		return nil
	}
	return cli.PrintJSON(os.Stdout, rows)
}

func runProtectedPathsList(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var resp struct {
		Policies []protectedPathPolicyRow `json:"policies"`
	}
	if err := client.GetJSON(ctx, protectedPathsPath(client, ""), &resp); err != nil {
		return fmt.Errorf("list protected-path policies: %w", err)
	}
	if resp.Policies == nil {
		resp.Policies = []protectedPathPolicyRow{}
	}
	return printProtectedPathRows(cmd, resp.Policies)
}

// putProtectedPaths replaces the named policy and prints the stored result.
func putProtectedPaths(cmd *cobra.Command, client *cli.APIClient, name string, patterns []string) error {
	if len(patterns) == 0 || len(patterns) > maxProtectedPathPatterns {
		return fmt.Errorf("a policy holds 1 to %d patterns, got %d", maxProtectedPathPatterns, len(patterns))
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var row protectedPathPolicyRow
	if err := client.PutJSON(ctx, protectedPathsPath(client, name), map[string]any{"patterns": patterns}, &row); err != nil {
		return fmt.Errorf("write protected-path policy %q: %w", name, err)
	}
	row.Source = "workspace"
	return printProtectedPathRows(cmd, []protectedPathPolicyRow{row})
}

func getProtectedPaths(client *cli.APIClient, name string) (protectedPathPolicyRow, error) {
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var row protectedPathPolicyRow
	if err := client.GetJSON(ctx, protectedPathsPath(client, name), &row); err != nil {
		return row, fmt.Errorf("read protected-path policy %q: %w", name, err)
	}
	return row, nil
}

func runProtectedPathsSet(cmd *cobra.Command, args []string) error {
	name, err := protectedPathsName(cmd)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	return putProtectedPaths(cmd, client, name, dedupePatterns(args))
}

func runProtectedPathsAdd(cmd *cobra.Command, args []string) error {
	name, err := protectedPathsName(cmd)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	cur, err := getProtectedPaths(client, name)
	if err != nil {
		return err
	}
	return putProtectedPaths(cmd, client, name, dedupePatterns(append(slices.Clone(cur.Patterns), args...)))
}

func runProtectedPathsRemove(cmd *cobra.Command, args []string) error {
	name, err := protectedPathsName(cmd)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	cur, err := getProtectedPaths(client, name)
	if err != nil {
		return err
	}
	for _, p := range args {
		if !slices.Contains(cur.Patterns, p) {
			return fmt.Errorf("pattern %q is not in policy %q", p, name)
		}
	}
	left := slices.DeleteFunc(slices.Clone(cur.Patterns), func(p string) bool { return slices.Contains(args, p) })
	if len(left) == 0 {
		return fmt.Errorf("policy %q cannot be empty: use \"multica guard protected-paths reset --name %s\" to fall back to the built-in policy", name, name)
	}
	return putProtectedPaths(cmd, client, name, left)
}

func runProtectedPathsReset(cmd *cobra.Command, _ []string) error {
	name, err := protectedPathsName(cmd)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	if err := client.DeleteJSON(ctx, protectedPathsPath(client, name)); err != nil {
		return fmt.Errorf("reset protected-path policy %q: %w", name, err)
	}
	fmt.Fprintf(os.Stdout, "Policy %q deleted; the built-in policy applies.\n", name)
	return nil
}

// dedupePatterns keeps the first occurrence of each pattern, in order.
func dedupePatterns(in []string) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

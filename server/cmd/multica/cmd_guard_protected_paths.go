package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// The push broker refuses a change to any path matching the workspace
// protected-path policy (CHE-2216 3.2). These commands manage the stored
// policy rows; the broker reads the policy on every push, so a change applies
// to the next push. Every write needs a person's passkey (CHE-13171), and a
// command line cannot sign one. So a write opens a pending change, prints a
// link to Settings > Guards and waits: the workspace owner signs it in the
// browser (CHE-13172). A cancel, a rejection, a stale base or a timeout leaves
// the policy as it was and exits non-zero. The server answers 403 to an agent
// credential or a non-owner, so an agent cannot complete a change.

var protectedPathsCmd = &cobra.Command{
	Use:   "protected-paths",
	Short: "List and edit the workspace protected-path policy the push broker enforces",
	Long: `List and edit the workspace protected-path policy. The push broker refuses a
change to any path that matches a pattern in the policy named "default".

Until a policy is written, a workspace uses the built-in one (source "initial").
Every write is audited and takes effect on the next push.

A write (set, add, remove, reset) needs the workspace owner's passkey. The command
opens a pending change, prints a link to Settings > Guards and waits until the
owner signs it there. It exits non-zero, and leaves the policy as it was, when
the owner rejects the change, the policy changed in the meantime, or --timeout
passes. An agent credential gets 403.`,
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
	for _, c := range []*cobra.Command{protectedPathsSetCmd, protectedPathsAddCmd, protectedPathsRemoveCmd, protectedPathsResetCmd} {
		c.Flags().Duration("timeout", defaultProtectedPathsWait, "How long to wait for the owner to sign (at most 15m, the server's own limit)")
	}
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
	SHA256    string   `json:"sha256,omitempty"`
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

// protectedPathChange is the server's view of one pending change.
type protectedPathChange struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	SignPath string `json:"sign_path"`
}

const (
	defaultProtectedPathsWait = 10 * time.Minute
	maxProtectedPathsWait     = 15 * time.Minute
	maxPollFailures           = 5
)

// protectedPathsPollEvery is how often the command asks where the change stands.
var protectedPathsPollEvery = 2 * time.Second

func protectedPathsWait(cmd *cobra.Command) (time.Duration, error) {
	wait, err := cmd.Flags().GetDuration("timeout")
	if err != nil {
		return defaultProtectedPathsWait, nil
	}
	if wait <= 0 || wait > maxProtectedPathsWait {
		return 0, fmt.Errorf("--timeout must be more than 0 and at most %s", maxProtectedPathsWait)
	}
	return wait, nil
}

// protectedPathsSignLink is where the owner signs: the web app's Settings >
// Guards. Without a configured app URL it is the path inside the web app.
func protectedPathsSignLink(ctx context.Context, cmd *cobra.Command, client *cli.APIClient, signPath string) string {
	var ws struct {
		Slug string `json:"slug"`
	}
	path := signPath
	if client.WorkspaceID != "" && client.GetJSON(ctx, "/api/workspaces/"+url.PathEscape(client.WorkspaceID), &ws) == nil && ws.Slug != "" {
		path = ws.Slug + "/" + signPath
	}
	app := strings.TrimSpace(os.Getenv("MULTICA_APP_URL"))
	if app == "" {
		if cfg, err := cli.LoadCLIConfigForProfile(resolveProfile(cmd)); err == nil {
			app = cfg.AppURL
		}
	}
	return strings.TrimRight(app, "/") + "/" + path
}

// requestProtectedPathChange opens one pending change, tells the person where to
// sign it and waits for the result. It returns nil only when the change was
// applied. Any other end, including an interrupt or the timeout, leaves the
// policy as it was: the pending change is cancelled and the error says why.
func requestProtectedPathChange(cmd *cobra.Command, client *cli.APIClient, name string, patterns []string, remove bool, base string) error {
	wait, err := protectedPathsWait(cmd)
	if err != nil {
		return err
	}
	// The server ends the change at this deadline too, so a cancel that never
	// arrives cannot leave it signable after the wait is over.
	body := map[string]any{"base_sha256": base, "ttl_seconds": int((wait + time.Second - 1) / time.Second)}
	if remove {
		body["delete"] = true
	} else {
		body["patterns"] = patterns
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	openCtx, cancelOpen := cli.APIContext(ctx)
	var change protectedPathChange
	err = client.PostJSON(openCtx, protectedPathsPath(client, name)+"/changes", body, &change)
	if err != nil {
		cancelOpen()
		return protectedPathsRefusal("open a change to protected-path policy", name, err)
	}
	link := protectedPathsSignLink(openCtx, cmd, client, change.SignPath)
	cancelOpen()
	fmt.Fprintf(os.Stderr, "Waiting for the workspace owner to sign this change with a passkey (up to %s):\n%s\n", wait, link)

	waitCtx, endWait := context.WithTimeout(ctx, wait)
	status, err := waitForProtectedPathChange(waitCtx, client, change.ID)
	endWait()
	if status == "pending" {
		// Interrupted, timed out or the server went away: do not leave a signable change behind.
		status = settleProtectedPathChange(context.WithoutCancel(ctx), client, change.ID)
	}
	switch {
	case status == "applied":
		return nil // the owner signed just before the wait ended
	case status == "pending" || status == "":
		cause := "the change could not be confirmed ended; it expires on its own within the wait"
		if err != nil {
			cause = err.Error() + "; " + cause
		}
		return fmt.Errorf("protected-path policy %q may still be pending: %s", name, cause)
	case err != nil && (status == "cancelled" || status == "expired"):
		return fmt.Errorf("protected-path policy %q is unchanged: %w", name, err)
	}
	return fmt.Errorf("protected-path policy %q is unchanged: the change ended as %s", name, protectedPathEnding(status))
}

// settleProtectedPathChange cancels a change that is still pending and returns
// the status the server then reports. A cancel that races a signature loses with
// a 409, and the read-back shows the change as applied. A dropped cancel is
// retried; "pending" is returned only when the status cannot be read.
func settleProtectedPathChange(ctx context.Context, client *cli.APIClient, id string) string {
	status := "pending"
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(protectedPathsPollEvery)
		}
		endCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		var ended protectedPathChange
		if err := client.PostJSON(endCtx, protectedPathChangePath(client, id)+"/cancel", map[string]any{}, &ended); err == nil && ended.Status != "" {
			cancel()
			return ended.Status
		}
		var read protectedPathChange
		if err := client.GetJSON(endCtx, protectedPathChangePath(client, id), &read); err == nil && read.Status != "" {
			status = read.Status
		}
		cancel()
		if status != "pending" {
			return status
		}
	}
	return status
}

func protectedPathChangePath(client *cli.APIClient, id string) string {
	return "/api/workspaces/" + url.PathEscape(client.WorkspaceID) + "/protected-path-policy-changes/" + url.PathEscape(id)
}

func protectedPathEnding(status string) string {
	switch status {
	case "rejected":
		return "rejected: the owner said no"
	case "cancelled":
		return "cancelled"
	case "expired":
		return "expired: nobody signed it in time"
	case "stale":
		return "stale: the policy changed after it was opened; read it again and retry"
	}
	return status
}

// waitForProtectedPathChange polls until the change leaves "pending" or ctx ends
// (its deadline is the wait). It returns the last status it saw, and an error
// when it gave up.
func waitForProtectedPathChange(ctx context.Context, client *cli.APIClient, id string) (string, error) {
	tick := time.NewTicker(protectedPathsPollEvery)
	defer tick.Stop()
	status, failures := "pending", 0
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return status, errors.New("timed out waiting for a signature")
			}
			return status, errors.New("interrupted while waiting for a signature")
		case <-tick.C:
		}
		// A poll is bounded by the wait too, so one slow request cannot outlast it.
		pollCtx, cancel := cli.APIContext(ctx)
		var change protectedPathChange
		err := client.GetJSON(pollCtx, protectedPathChangePath(client, id), &change)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				continue // the deadline or an interrupt; the next pass reports it
			}
			var httpErr *cli.HTTPError
			if failures++; failures >= maxPollFailures || (errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500) {
				return status, fmt.Errorf("read the change: %w", err)
			}
			continue
		}
		failures = 0
		if status = change.Status; status != "pending" {
			return status, nil
		}
	}
}

func protectedPathsRefusal(what, name string, err error) error {
	var httpErr *cli.HTTPError
	if errors.As(err, &httpErr) {
		return fmt.Errorf("%s %q: server refused (%d): %s", what, name, httpErr.StatusCode, serverErrorText(httpErr.Body))
	}
	return fmt.Errorf("%s %q: %w", what, name, err)
}

// putProtectedPaths replaces the named policy once the owner signs it, then
// prints the stored result. base is the digest of the version the patterns were built on.
func putProtectedPaths(cmd *cobra.Command, client *cli.APIClient, name string, patterns []string, base string) error {
	if len(patterns) == 0 || len(patterns) > maxProtectedPathPatterns {
		return fmt.Errorf("a policy holds 1 to %d patterns, got %d", maxProtectedPathPatterns, len(patterns))
	}
	if err := requestProtectedPathChange(cmd, client, name, patterns, false, base); err != nil {
		return err
	}
	row, err := getProtectedPaths(client, name)
	if err != nil {
		return err
	}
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
	cur, err := getProtectedPaths(client, name)
	if err != nil {
		return err
	}
	return putProtectedPaths(cmd, client, name, dedupePatterns(args), cur.SHA256)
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
	return putProtectedPaths(cmd, client, name, dedupePatterns(append(slices.Clone(cur.Patterns), args...)), cur.SHA256)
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
	return putProtectedPaths(cmd, client, name, left, cur.SHA256)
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
	cur, err := getProtectedPaths(client, name)
	if err != nil {
		return err
	}
	if cur.Source != "workspace" {
		return fmt.Errorf("protected-path policy %q has no stored policy to reset: the built-in policy already applies", name)
	}
	if err := requestProtectedPathChange(cmd, client, name, nil, true, cur.SHA256); err != nil {
		return err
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

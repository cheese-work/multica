package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// digestHexLen is the length of a lowercase-or-uppercase-hex-encoded sha256
// digest (32 bytes -> 64 hex characters). Mirrors
// server/internal/handler/governed_instruction_hermes_exception.go's
// digestHexLen — duplicated here, not imported, because the CLI binary must
// not depend on the server's internal/handler package (it pulls in the DB
// layer and other server-only dependencies that have no place in a client
// binary). This is a small, stable format constant, not shared business
// logic.
const digestHexLen = 64

// isWellFormedDigestHex reports whether s could plausibly be a sha256 hex
// digest: exactly 64 lowercase-or-uppercase hex characters. This is a
// client-side pre-check only — the server performs the authoritative check
// and still 400s on a malformed digest — but failing fast here saves the
// round trip for the common case (spec requirement: CHE-789).
func isWellFormedDigestHex(s string) bool {
	if len(s) != digestHexLen {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

var workspaceCmd = &cobra.Command{
	Use:   "workspace",
	Short: "Work with workspaces",
}

var workspaceListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all workspaces you belong to",
	Long:  "List all workspaces you belong to. In an agent run, only the workspace the run belongs to is listed; the owner's other workspaces are left out.",
	RunE:  runWorkspaceList,
}

var workspaceCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a workspace",
	Long: "Creates a new workspace and adds you as its owner. Both --name and " +
		"--slug are required; the slug is permanent (lowercase letters, digits, " +
		"and hyphens) and cannot be changed after creation.\n\n" +
		"Creating a workspace does NOT change the current default workspace for " +
		"this profile — run 'multica workspace switch <slug>' afterward if you " +
		"want subsequent commands to target the new workspace.",
	Example: "  multica workspace create --name \"Support Team\" --slug support-team --issue-prefix SUP",
	Args:    cobra.NoArgs,
	RunE:    runWorkspaceCreate,
}

var workspaceGetCmd = &cobra.Command{
	Use:   "get [workspace-id|slug|prefix]",
	Short: "Get workspace details",
	Long: "Prints the full details of a workspace. The argument accepts a full " +
		"UUID, a slug, or a short UUID prefix (≥4 hex chars) as shown in " +
		"'workspace list'. If omitted, the current default workspace is used.",
	Args: cobra.MaximumNArgs(1),
	RunE: runWorkspaceGet,
}

var workspaceCapabilityRoutingCmd = &cobra.Command{
	Use:   "capability-routing [workspace-id|slug|prefix]",
	Short: "Show the capability_routing setting (issue type to author and reviewers)",
	Long: "Prints the workspace setting capability_routing: per issue type, the author " +
		"agent and the ordered reviewer agents. Prints {} when it is unset. Read-only; " +
		"change it with 'multica config propose workspace.settings --set capability_routing:=<json>'.",
	Args: cobra.MaximumNArgs(1),
	RunE: runWorkspaceCapabilityRouting,
}

var workspaceAgentRoleScopeCmd = &cobra.Command{
	Use:   "agent-role-scope [workspace-id|slug|prefix]",
	Short: "Show the agent_role_scope setting (agent to the work classes it may be given)",
	Long: "Prints the workspace setting agent_role_scope: per agent, the work classes another " +
		"agent may assign it (plan, plan_review, decision, debate, security_cosign, spike, report, " +
		"code_review, execution). Only a " +
		"'security gate: <parent identifier>' child issue is a co-sign; security-typed work, review(security) and a path in a title are not. An agent with no entry is unrestricted. Prints {} when it is unset. Read-only; change it with " +
		"'multica config propose workspace.settings --set agent_role_scope:=<json>'. " +
		"'multica agent get <agent>' shows one agent's scope.",
	Args: cobra.MaximumNArgs(1),
	RunE: runWorkspaceAgentRoleScope,
}

var workspaceMemberCmd = &cobra.Command{
	Use:   "member",
	Short: "Manage workspace members",
}

var workspaceMemberListCmd = &cobra.Command{
	Use:   "list [workspace-id|slug|prefix]",
	Short: "List workspace members",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runWorkspaceMembers,
}

var workspaceMemberInviteCmd = &cobra.Command{
	Use:   "invite <email> [workspace-id|slug|prefix]",
	Short: "Invite a member to a workspace by email",
	Long: "Sends a workspace invitation to an email address. The invitee gets a " +
		"pending invitation they must accept before they join — this does not " +
		"add them instantly. The optional workspace argument accepts a full " +
		"UUID, a slug, or a short UUID prefix (≥4 hex chars) as shown in " +
		"'workspace list'; if omitted the current default workspace is used " +
		"(--workspace-id / MULTICA_WORKSPACE_ID / profile default).\n\n" +
		"Role defaults to 'member'; pass '--role admin' to invite an admin. " +
		"Owners cannot be invited.",
	Args: cobra.RangeArgs(1, 2),
	RunE: runWorkspaceMemberInvite,
}

var workspaceUpdateCmd = &cobra.Command{
	Use:   "update [workspace-id|slug|prefix]",
	Short: "Update workspace metadata (admin/owner only)",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runWorkspaceUpdate,
}

var workspaceSwitchCmd = &cobra.Command{
	Use:   "switch <workspace-id|slug|prefix>",
	Short: "Set the default workspace for this profile",
	Long: "Sets the default workspace for the current profile after verifying you " +
		"have access to it. Accepts a full UUID, a slug, or a short UUID " +
		"prefix (≥4 hex chars) as shown in 'workspace list'. Subsequent " +
		"commands without --workspace-id or MULTICA_WORKSPACE_ID will target " +
		"this workspace.\n\n" +
		"Resolution priority (highest to lowest): --workspace-id flag, " +
		"MULTICA_WORKSPACE_ID env, profile default (set by this command).\n\n" +
		"For low-level use, 'multica config set workspace_id <id>' writes the " +
		"same setting without verification.",
	Args: exactArgs(1),
	RunE: runWorkspaceSwitch,
}

var workspaceMcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Manage the workspace's MCP server library",
	Long: "Manages the workspace's library of MCP servers. A server added here " +
		"is given to NO agent: it reaches an agent only when someone assigns it " +
		"to that agent ('multica agent mcp add'), which also carries a per-agent " +
		"on/off toggle. Same shape as workspace skills.\n\n" +
		"The stored configuration is write-only: reads return the server names " +
		"and transports, never the urls, commands, headers, or env.",
}

var workspaceMcpListCmd = &cobra.Command{
	Use:   "list [workspace-id|slug|prefix]",
	Short: "List the workspace's MCP servers",
	Long: "Lists the workspace MCP library by name and transport. The stored " +
		"configuration itself is write-only and is never returned — to anyone, " +
		"including owners — because MCP entries routinely embed API tokens and a " +
		"session URL is a credential on its own.",
	Args: cobra.MaximumNArgs(1),
	RunE: runWorkspaceMcpList,
}

var workspaceMcpAddCmd = &cobra.Command{
	Use:   "add <server-name> [workspace-id|slug|prefix]",
	Short: "Add an MCP server to the workspace library (admin/owner only)",
	Long: "Adds an MCP server to the workspace library. It is assigned to no " +
		"agent — use 'multica agent mcp add <agent-id> <server-id>' to give it to " +
		"one.\n\n" +
		"The payload is a single server entry, the same object shape that sits " +
		"under a name in \"mcpServers\". Prefer --server-config-file or " +
		"--server-config-stdin: MCP entries routinely carry API tokens, and an " +
		"inline value ends up in shell history and 'ps'.",
	Example: "  multica workspace mcp add linear --server-config-file ./linear.json\n" +
		"  echo '{\"url\":\"https://mcp.example\"}' | multica workspace mcp add example --server-config-stdin",
	Args: cobra.RangeArgs(1, 2),
	RunE: runWorkspaceMcpAdd,
}

var workspaceMcpUpdateCmd = &cobra.Command{
	Use:   "update <server-id> [workspace-id|slug|prefix]",
	Short: "Rename or replace a workspace MCP server (admin/owner only)",
	Long: "Renames a server, replaces its configuration, or both. Agents keep " +
		"their assignment across a rename because assignments key off the server " +
		"id, not its name.",
	Args: cobra.RangeArgs(1, 2),
	RunE: runWorkspaceMcpUpdate,
}

var workspaceMcpRemoveCmd = &cobra.Command{
	Use:   "remove <server-id> [workspace-id|slug|prefix]",
	Short: "Remove an MCP server from the workspace library (admin/owner only)",
	Long: "Removes the server from the library and from every agent it was " +
		"assigned to.",
	Args: cobra.RangeArgs(1, 2),
	RunE: runWorkspaceMcpRemove,
}

func init() {
	workspaceCmd.AddCommand(workspaceListCmd)
	workspaceCmd.AddCommand(workspaceCreateCmd)
	workspaceCmd.AddCommand(workspaceGetCmd)
	workspaceCmd.AddCommand(workspaceCapabilityRoutingCmd)
	workspaceCmd.AddCommand(workspaceAgentRoleScopeCmd)
	workspaceCmd.AddCommand(workspaceMemberCmd)
	workspaceMemberCmd.AddCommand(workspaceMemberListCmd)
	workspaceMemberCmd.AddCommand(workspaceMemberInviteCmd)
	workspaceCmd.AddCommand(workspaceUpdateCmd)
	workspaceCmd.AddCommand(workspaceSwitchCmd)
	workspaceCmd.AddCommand(workspaceMcpCmd)
	workspaceMcpCmd.AddCommand(workspaceMcpListCmd)
	workspaceMcpCmd.AddCommand(workspaceMcpAddCmd)
	workspaceMcpCmd.AddCommand(workspaceMcpUpdateCmd)
	workspaceMcpCmd.AddCommand(workspaceMcpRemoveCmd)

	workspaceListCmd.Flags().String("output", "table", "Output format: table or json")
	workspaceListCmd.Flags().Bool("full-id", false, "Show full UUIDs in table output")
	workspaceCreateCmd.Flags().String("name", "", "Workspace name")
	workspaceCreateCmd.Flags().String("slug", "", "Workspace slug")
	workspaceCreateCmd.Flags().String("description", "", "Workspace description (preserves literal text. Use --description-stdin for multi-line input)")
	workspaceCreateCmd.Flags().Bool("description-stdin", false, "Read description from stdin (preserves multi-line content verbatim)")
	workspaceCreateCmd.Flags().String("context", "", "Workspace context (preserves literal text. Use --context-stdin for multi-line input)")
	workspaceCreateCmd.Flags().Bool("context-stdin", false, "Read context from stdin (preserves multi-line content verbatim)")
	workspaceCreateCmd.Flags().String("issue-prefix", "", "Issue prefix (uppercased server-side)")
	workspaceCreateCmd.Flags().String("output", "json", "Output format: table or json")
	workspaceGetCmd.Flags().String("output", "json", "Output format: table or json")
	workspaceMemberListCmd.Flags().String("output", "table", "Output format: table or json")
	workspaceMemberInviteCmd.Flags().String("role", "member", "Member role to grant: member or admin (owner is not allowed)")
	workspaceMemberInviteCmd.Flags().String("output", "table", "Output format: table or json")

	workspaceUpdateCmd.Flags().String("name", "", "New workspace name")
	workspaceUpdateCmd.Flags().String("description", "", "New description (preserves literal text. Use --description-stdin for multi-line input)")
	workspaceUpdateCmd.Flags().Bool("description-stdin", false, "Read description from stdin (preserves multi-line content verbatim)")
	workspaceUpdateCmd.Flags().String("context", "", "New workspace context (preserves literal text. Use --context-stdin for multi-line input)")
	workspaceUpdateCmd.Flags().Bool("context-stdin", false, "Read context from stdin (preserves multi-line content verbatim)")
	workspaceUpdateCmd.Flags().String("context-file", "", "Read context from a file, byte-for-byte (no escape decoding)")
	workspaceUpdateCmd.Flags().String("issue-prefix", "", "New issue prefix (uppercased server-side)")
	workspaceUpdateCmd.Flags().String("compact-prompt-file", "", "Set the /compact summary prompt from a file, byte-for-byte; pass null to reset to the built-in default. Changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("idle-guard-mode", "", "Set the idle-issue guard mode: off, shadow (log only) or act (move idle started issues). Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("auto-close-mode", "", "Set the auto-close mode (settings.auto_close.mode): off, warn or block. A clean child issue entering agent_accepted closes through the step's done edge in block mode. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("blocked-run-skip-mode", "", "Set the blocked-run skip mode (settings.blocked_run_skip.mode): off, warn or block. In block mode an issue entering blocked with a matching blocked_on and a live condition wakeup from the step's owner starts no run. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("time-wakeup-skip-mode", "", "Set the time-wakeup skip mode (settings.time_wakeup_skip.mode): off, warn or block. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("run-guard-mode", "", "Set the weekly run guard mode (settings.run_guard.mode): off, warn or block. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("wakeup-live-join-mode", "", "Set the wakeup live-join mode (settings.wakeup_live_join.mode): off, warn or block. In block mode a condition firing of an agent's own wakeup is delivered into the agent's running run instead of queuing a repeat run; warn runs as today and logs would_join_live; unset means warn. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("run-budget-mode", "", "Set the per-issue run budget mode (settings.run_budget.mode): off, warn or block. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("ask-guard-mode", "", "Set the ask guard mode (settings.ask_guard_mode): off, warn or block. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("commit-author-app", "", "Set whether commits use the GitHub App bot identity when server tokens are active (settings.commit_author_app): true or false. Owner or admin only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("load-smoothing-ceiling-enabled", "", "Set whether per-lab load-smoothing ceiling deferral is enforced (settings.load_smoothing_ceiling_enabled): true or false. Owner or admin only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("merge-queue-routing", "", "Set the dequeue routing (settings.merge_queue_dequeue_routing): off or warn. block is refused until the rollout gate ships. Owner only; may combine only with the other --merge-queue-* flags")
	workspaceUpdateCmd.Flags().String("merge-queue-bindings", "", "Set the actor bindings (settings.merge_queue_actor_bindings) as JSON, {\"agents\": [github logins], \"people\": [github logins]}; a login may not be in both lists. Owner only; may combine only with the other --merge-queue-* flags")
	workspaceUpdateCmd.Flags().String("merge-queue-watch-issue", "", "Set the issue that receives merge_queue.changed events (settings.merge_queue_watch_issue); pass none to clear. Owner only; may combine only with the other --merge-queue-* flags")
	workspaceUpdateCmd.Flags().Int("idle-guard-after-hours", 0, "Set the idle-issue guard threshold in whole hours, 1 to 72. Owner only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("routing-agent", "", "Set the routing agent (agent id) that handles routing-only workflow steps; pass none to turn routing off. Human owner/admin only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("compact-agent", "", "Set the /compact agent (agent id or name in this workspace); pass null to reset. An alias over `workspace background-agents set compact`. Human owner/admin only; changes no other workspace setting")
	workspaceUpdateCmd.Flags().String("routing-fallback-agent", "", "Set the agent used when the routing agent is archived (agent id); pass none to clear")
	workspaceUpdateCmd.Flags().String("routing-statuses", "", "Comma-separated status keys that count as routing steps (default todo,blocked,merged,need_decision)")
	workspaceUpdateCmd.Flags().String("routing-overrides", "", "Comma-separated status=agent-id pairs sending one routing status to another agent; a key <workflow-id>:<status> limits it to one workflow; pass none to clear")
	workspaceUpdateCmd.Flags().String("expected-before-digest", "", "sha256 hex digest of the context value the caller believes is currently live; enables a conditional compare-and-swap write instead of an unconditional update. Requires the context to be set via --context-stdin or --context-file (inline --context is refused so the candidate never appears in arguments), and forbids combining with any other update flag. The digest is over the RAW UTF-8 bytes of the live value (no newline stripping; a card-manifest digest that strips one terminal LF does not match a value ending in LF). A 5xx or dropped connection is reported as AMBIGUOUS and is never retried.")
	workspaceUpdateCmd.Flags().String("vote-issue", "", "CHE-1862 vote path: issue UUID that holds the Proposal line and the two PASS votes for this exact change. Requires --expected-before-digest; sends before_sha256/after_sha256 instead of the owner-only digest. Agent callers only.")
	workspaceUpdateCmd.Flags().String("decision-id", "", "Refused: this field needs a passkey-approved action, not a decision card. The command stops and names the \"multica config propose\" command to run.")
	workspaceUpdateCmd.Flags().Bool("print-hash", false, "Print before_sha256 and after_sha256 for this change and exit without writing. Requires --expected-before-digest.")
	workspaceUpdateCmd.Flags().String("output", "json", "Output format: table or json")

	workspaceMcpListCmd.Flags().String("output", "json", "Output format: table or json")
	// Same three mutually-exclusive secret-safe channels as `agent update`,
	// resolved by the shared resolveMcpJSONObject so every surface agrees on
	// what a valid payload is.
	workspaceMcpAddCmd.Flags().String("server-config", "", "Server entry as JSON (avoid: lands in shell history)")
	workspaceMcpAddCmd.Flags().Bool("server-config-stdin", false, "Read the server entry JSON from stdin")
	workspaceMcpAddCmd.Flags().String("server-config-file", "", "Read the server entry JSON from a file")
	workspaceMcpAddCmd.Flags().String("output", "json", "Output format: table or json")
	workspaceMcpUpdateCmd.Flags().String("name", "", "New server name")
	workspaceMcpUpdateCmd.Flags().String("server-config", "", "Replacement server entry as JSON (avoid: lands in shell history)")
	workspaceMcpUpdateCmd.Flags().Bool("server-config-stdin", false, "Read the replacement server entry JSON from stdin")
	workspaceMcpUpdateCmd.Flags().String("server-config-file", "", "Read the replacement server entry JSON from a file")
	workspaceMcpUpdateCmd.Flags().String("output", "json", "Output format: table or json")
	workspaceMcpRemoveCmd.Flags().String("output", "json", "Output format: table or json")
}

// workspaceSummary is the subset of fields the CLI needs from /api/workspaces
// to drive list and switch. Keeping it here (instead of using the full
// WorkspaceResponse) avoids a dependency on the handler package.
type workspaceSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

// fetchWorkspaces lists all workspaces the authenticated user belongs to. It
// is shared by `list` and `switch` so both see the same access-controlled view
// of workspaces.
func fetchWorkspaces(ctx context.Context, cmd *cobra.Command) ([]workspaceSummary, error) {
	serverURL := resolveServerURL(cmd)
	token := resolveToken(cmd)
	if token == "" {
		return nil, fmt.Errorf("not authenticated: run 'multica login' first%s", daemonPortOnlyContextHint())
	}

	client := cli.NewAPIClient(serverURL, "", token)
	var workspaces []workspaceSummary
	if err := client.GetJSON(ctx, "/api/workspaces", &workspaces); err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	return workspaces, nil
}

func runWorkspaceList(cmd *cobra.Command, _ []string) error {
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	workspaces, err := fetchWorkspaces(ctx, cmd)
	if err != nil {
		return err
	}

	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, workspaces)
	}

	if len(workspaces) == 0 {
		fmt.Fprintln(os.Stderr, "No workspaces found.")
		return nil
	}

	currentID := resolveWorkspaceID(cmd)
	fullID, _ := cmd.Flags().GetBool("full-id")
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "\tID\tNAME\tSLUG")
	for _, ws := range workspaces {
		marker := " "
		if ws.ID == currentID {
			marker = "*"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", marker, displayID(ws.ID, fullID), ws.Name, ws.Slug)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if currentID != "" {
		fmt.Fprintln(os.Stderr, "\n* = current default workspace (use 'multica workspace switch <id|slug|prefix>' to change)")
	} else {
		fmt.Fprintln(os.Stderr, "\nNo default workspace set. Use 'multica workspace switch <id|slug|prefix>' to pick one.")
	}
	fmt.Fprintln(os.Stderr, "Tip: pass the ID column, SLUG, or full UUID (--full-id) to 'workspace get/update/switch'.")
	return nil
}

func buildWorkspaceCreateBody(cmd *cobra.Command) (map[string]any, error) {
	name, _ := cmd.Flags().GetString("name")
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("--name is required")
	}

	// The server requires both name and slug (POST /api/workspaces returns 400
	// without them) and the slug is immutable after creation, so it must be
	// chosen explicitly here rather than silently omitted.
	slug, _ := cmd.Flags().GetString("slug")
	if strings.TrimSpace(slug) == "" {
		return nil, fmt.Errorf("--slug is required")
	}

	// A single stdin stream cannot feed two fields: whichever field reads first
	// drains it and the other gets EOF. Reject the ambiguous combination up
	// front instead of surfacing a misleading "content is empty" error.
	descStdin, _ := cmd.Flags().GetBool("description-stdin")
	ctxStdin, _ := cmd.Flags().GetBool("context-stdin")
	if descStdin && ctxStdin {
		return nil, fmt.Errorf("--description-stdin and --context-stdin cannot be combined; a single stdin cannot feed both fields — pass one of them inline")
	}

	body := map[string]any{"name": name, "slug": slug}
	if cmd.Flags().Changed("description") || cmd.Flags().Changed("description-stdin") {
		desc, _, err := resolveTextFlag(cmd, "description")
		if err != nil {
			return nil, err
		}
		body["description"] = desc
	}
	if cmd.Flags().Changed("context") || cmd.Flags().Changed("context-stdin") {
		ctxText, _, err := resolveTextFlag(cmd, "context")
		if err != nil {
			return nil, err
		}
		body["context"] = ctxText
	}
	if cmd.Flags().Changed("issue-prefix") {
		v, _ := cmd.Flags().GetString("issue-prefix")
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("--issue-prefix cannot be empty; omit it to use the server-generated prefix")
		}
		body["issue_prefix"] = v
	}
	return body, nil
}

func runWorkspaceCreate(cmd *cobra.Command, _ []string) error {
	body, err := buildWorkspaceCreateBody(cmd)
	if err != nil {
		return err
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	client.WorkspaceID = ""

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var ws map[string]any
	if err := client.PostJSON(ctx, "/api/workspaces", body, &ws); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	return printWorkspace(cmd, ws)
}

// resolveWorkspaceByIDOrSlug looks up a workspace in the caller's accessible
// list by full UUID, slug (case-insensitive), or short UUID prefix (≥4 hex
// chars). The matching order is exact UUID → exact slug → prefix, so a slug
// that happens to be a hex string can never be shadowed by a colliding UUID
// prefix. Returns an error if no workspace matches, which doubles as the
// "access denied / does not exist" check — the server only returns workspaces
// the user is a member of, so a match implies access.
func resolveWorkspaceByIDOrSlug(workspaces []workspaceSummary, target string) (workspaceSummary, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return workspaceSummary{}, fmt.Errorf("workspace id, slug, or id prefix is required")
	}
	// Slug comparison is case-insensitive (slugs are stored lowercase on the
	// server, but tolerate user-typed uppercase). UUIDs are also case-
	// insensitive in canonical form, so the lowering is safe for both.
	lowered := strings.ToLower(target)
	for _, ws := range workspaces {
		if strings.ToLower(ws.ID) == lowered {
			return ws, nil
		}
	}
	for _, ws := range workspaces {
		if ws.Slug != "" && strings.ToLower(ws.Slug) == lowered {
			return ws, nil
		}
	}

	// Fall back to short UUID prefix matching, so values copied from
	// `workspace list`'s default (truncated) ID column round-trip back into
	// get/update/switch. normalizeUUIDPrefix enforces ≥4 hex chars to avoid
	// surprises from arbitrary substrings.
	if prefix, err := normalizeUUIDPrefix(target); err == nil {
		matches := make([]workspaceSummary, 0, 1)
		for _, ws := range workspaces {
			if strings.HasPrefix(compactUUID(ws.ID), prefix) {
				matches = append(matches, ws)
			}
		}
		switch len(matches) {
		case 0:
			// fall through to the not-found error below
		case 1:
			return matches[0], nil
		default:
			return workspaceSummary{}, ambiguousWorkspacePrefixError(target, matches)
		}
	}

	return workspaceSummary{}, fmt.Errorf("workspace %q not found or you do not have access; run 'multica workspace list' to see options", target)
}

func ambiguousWorkspacePrefixError(input string, matches []workspaceSummary) error {
	parts := make([]string, 0, len(matches))
	for _, m := range matches {
		label := m.Name
		if m.Slug != "" {
			label = fmt.Sprintf("%s (%s)", m.Name, m.Slug)
		}
		parts = append(parts, fmt.Sprintf("  %s  %s", m.ID, label))
	}
	return fmt.Errorf("ambiguous workspace id prefix %q; matches:\n%s\nUse more characters, the slug, or the full UUID", input, strings.Join(parts, "\n"))
}

// resolveWorkspaceRef fetches the caller's workspaces and resolves the input
// (UUID, slug, or short UUID prefix) to a workspaceSummary. Shared by
// `workspace get`, `workspace update`, `workspace member list`, and
// `workspace switch` so all four accept the same identifiers users see in
// `workspace list`.
func resolveWorkspaceRef(ctx context.Context, cmd *cobra.Command, input string) (workspaceSummary, error) {
	target := strings.TrimSpace(input)
	if target == "" {
		return workspaceSummary{}, fmt.Errorf("workspace id, slug, or id prefix is required")
	}
	workspaces, err := fetchWorkspaces(ctx, cmd)
	if err != nil {
		return workspaceSummary{}, err
	}
	return resolveWorkspaceByIDOrSlug(workspaces, target)
}

func runWorkspaceSwitch(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("workspace switch"); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	ws, err := resolveWorkspaceRef(ctx, cmd, args[0])
	if err != nil {
		return err
	}

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return err
	}
	cfg.WorkspaceID = ws.ID
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return err
	}

	fmt.Fprintf(os.Stdout, "Switched to workspace: %s (%s)\n", ws.Name, ws.ID)
	return nil
}

// resolveWorkspaceArg returns the canonical UUID for a workspace command that
// takes an optional `[workspace-id]` arg. When the arg is supplied it is
// resolved against the caller's workspace list (UUID, slug, or short prefix);
// when omitted it falls back to the standard --workspace-id / env / profile
// resolution chain — the caller is responsible for guarding against the empty
// case. A full UUID is forwarded as-is to avoid an extra /api/workspaces
// round trip; access control is enforced by the downstream endpoint.
func resolveWorkspaceArg(cmd *cobra.Command, args []string) (string, error) {
	if len(args) > 0 {
		trimmed := strings.TrimSpace(args[0])
		if uuidRegexp.MatchString(trimmed) {
			return trimmed, nil
		}
		ctx, cancel := cli.APIContext(context.Background())
		defer cancel()
		ws, err := resolveWorkspaceRef(ctx, cmd, trimmed)
		if err != nil {
			return "", err
		}
		return ws.ID, nil
	}
	return resolveWorkspaceID(cmd), nil
}

func runWorkspaceGet(cmd *cobra.Command, args []string) error {
	wsID, err := resolveWorkspaceArg(cmd, args)
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var ws map[string]any
	if err := client.GetJSON(ctx, "/api/workspaces/"+wsID, &ws); err != nil {
		return fmt.Errorf("get workspace: %w", err)
	}

	return printWorkspace(cmd, ws)
}

func runWorkspaceCapabilityRouting(cmd *cobra.Command, args []string) error {
	return printWorkspaceSetting(cmd, args, "capability_routing")
}

func runWorkspaceAgentRoleScope(cmd *cobra.Command, args []string) error {
	return printWorkspaceSetting(cmd, args, "agent_role_scope")
}

func printWorkspaceSetting(cmd *cobra.Command, args []string, key string) error {
	wsID, err := resolveWorkspaceArg(cmd, args)
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var ws struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := client.GetJSON(ctx, "/api/workspaces/"+wsID, &ws); err != nil {
		return fmt.Errorf("get workspace: %w", err)
	}
	table := ws.Settings[key]
	if len(table) == 0 || string(table) == "null" {
		table = json.RawMessage("{}")
	}
	var out any
	if err := json.Unmarshal(table, &out); err != nil {
		return fmt.Errorf("%s is not JSON: %w", key, err)
	}
	return cli.PrintJSON(os.Stdout, out)
}

func printWorkspace(cmd *cobra.Command, ws map[string]any) error {
	output, _ := cmd.Flags().GetString("output")
	if output == "table" {
		desc := strVal(ws, "description")
		if utf8.RuneCountInString(desc) > 60 {
			runes := []rune(desc)
			desc = string(runes[:57]) + "..."
		}
		wsContext := strVal(ws, "context")
		if utf8.RuneCountInString(wsContext) > 60 {
			runes := []rune(wsContext)
			wsContext = string(runes[:57]) + "..."
		}
		headers := []string{"ID", "NAME", "SLUG", "DESCRIPTION", "CONTEXT", "PAUSED", "RUN GUARDS (EFFECTIVE)"}
		rows := [][]string{{
			strVal(ws, "id"),
			strVal(ws, "name"),
			strVal(ws, "slug"),
			desc,
			wsContext,
			strVal(ws, "scheduling_paused_at"),
			effectiveRunGuardsSummary(ws),
		}}
		cli.PrintTable(os.Stdout, headers, rows)
		return nil
	}

	return cli.PrintJSON(os.Stdout, ws)
}

// effectiveRunGuardsSummary renders the modes and thresholds the server
// enforces (CHE-12636), so the table never shows a guard as off while the
// server refuses runs. Empty when the server predates the field.
func effectiveRunGuardsSummary(ws map[string]any) string {
	g, ok := ws["effective_run_guards"].(map[string]any)
	if !ok {
		return ""
	}
	num := func(key string) string {
		if v, ok := g[key].(float64); ok {
			return strconv.Itoa(int(v))
		}
		return "?"
	}
	return fmt.Sprintf("runaway=%s run_budget=%s weekly=%s(max %s runs) stop_loss=%s(%s runs, %s tokens)",
		strVal(g, "runaway_mode"), strVal(g, "run_budget_mode"),
		strVal(g, "weekly_run_guard_mode"), num("weekly_max_runs"),
		strVal(g, "stop_loss_mode"), num("stop_loss_runs"), num("stop_loss_tokens"))
}

// resolveWorkspaceContextLossless reads workspace context byte-for-byte from
// --context-file or --context-stdin, modeled directly on
// resolveSquadInstructions in cmd_squad.go (including that function's choice
// not to apply ensureFileFlagWithinWorkdir's cwd guard — the same tradeoff
// applies identically to both governed fields). It deliberately does NOT
// reuse resolveTextFlag: that helper's inline path runs
// util.UnescapeBackslashEscapes (fine for the existing lossy --context
// behavior, wrong here) and its stdin/file paths additionally call
// strings.TrimSuffix(data, "\n"), silently dropping one trailing newline —
// a mismatch with resolveSquadInstructions's byte-for-byte stdin/file
// reads. CHE-789's digest mode computes a sha256 over exactly what the
// caller sends, so a single dropped byte would make every digest the
// caller computes locally disagree with the server's, permanently — this
// path must never share code with a lossy reader.
//
// Inline --context still reads verbatim here, but digest mode refuses it
// before calling this function (CHE-1300: candidate text stays out of the
// process arguments), so the digest path only ever sees stdin or a file.
func resolveWorkspaceContextLossless(cmd *cobra.Command) (string, bool, error) {
	inline, _ := cmd.Flags().GetString("context")
	fromStdin, _ := cmd.Flags().GetBool("context-stdin")
	filePath, _ := cmd.Flags().GetString("context-file")
	inlineSet := cmd.Flags().Changed("context")
	fileSet := cmd.Flags().Changed("context-file")

	sources := 0
	if inlineSet {
		sources++
	}
	if fromStdin {
		sources++
	}
	if fileSet {
		sources++
	}
	if sources > 1 {
		return "", false, fmt.Errorf("--context, --context-stdin, and --context-file are mutually exclusive")
	}
	if inlineSet {
		if !utf8.Valid([]byte(inline)) {
			return "", false, fmt.Errorf("workspace context must be valid UTF-8")
		}
		return inline, true, nil
	}

	var data []byte
	var err error
	switch {
	case fromStdin:
		data, err = io.ReadAll(cmd.InOrStdin())
	case fileSet:
		if filePath == "" {
			return "", false, fmt.Errorf("--context-file: path must not be empty")
		}
		data, err = os.ReadFile(filePath)
	}
	if err != nil {
		return "", false, fmt.Errorf("read workspace context: %w", err)
	}
	if sources == 0 {
		return "", false, nil
	}
	if !utf8.Valid(data) {
		return "", false, fmt.Errorf("workspace context must be valid UTF-8")
	}
	return string(data), true, nil
}

// buildWorkspaceUpdateDigestBody assembles the digest-mode PATCH payload:
// exactly {"context": ..., "expected_before_digest": ...} and nothing else.
// The server's hermesExceptionOnlyAllowedKeys 400s on any other key in the
// body (even ones the CLI didn't intend to send), so this must not reuse
// buildWorkspaceUpdateBody, which can accumulate name/description/etc.
func buildWorkspaceUpdateDigestBody(cmd *cobra.Command) (map[string]any, error) {
	digest, _ := cmd.Flags().GetString("expected-before-digest")
	if !isWellFormedDigestHex(digest) {
		return nil, fmt.Errorf("--expected-before-digest must be exactly 64 hex characters (sha256), got %d", len(digest))
	}

	// The exception is single-field-only server-side: reject any other
	// update flag client-side, naming the conflicting one, rather than
	// silently dropping it or sending a body the server would 400 on.
	conflicting := []string{"name", "description", "description-stdin", "issue-prefix", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "commit-author-app", "load-smoothing-ceiling-enabled", "compact-agent", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"}
	conflicting = append(conflicting, mergeQueueFlags...)
	for _, name := range conflicting {
		if cmd.Flags().Changed(name) {
			return nil, fmt.Errorf("--expected-before-digest cannot be combined with --%s; digest-mode updates exactly one field (context)", name)
		}
	}

	if cmd.Flags().Changed("context") {
		return nil, errInlineCandidate("context")
	}
	ctxText, hasCtx, err := resolveWorkspaceContextLossless(cmd)
	if err != nil {
		return nil, err
	}
	if !hasCtx {
		return nil, fmt.Errorf("--expected-before-digest requires the new context to be set via --context-stdin or --context-file")
	}

	return map[string]any{
		"context":                ctxText,
		"expected_before_digest": digest,
	}, nil
}

// buildWorkspaceUpdateBody assembles the PATCH payload from the flags the
// caller actually set, mirroring server/internal/handler/workspace.go's
// UpdateWorkspaceRequest. Only fields whose flag is Changed() are emitted, so
// the caller cannot accidentally clobber a field they did not pass.
func buildWorkspaceUpdateBody(cmd *cobra.Command) (map[string]any, error) {
	body := map[string]any{}
	if cmd.Flags().Changed("name") {
		v, _ := cmd.Flags().GetString("name")
		body["name"] = v
	}
	if cmd.Flags().Changed("description") || cmd.Flags().Changed("description-stdin") {
		desc, _, err := resolveTextFlag(cmd, "description")
		if err != nil {
			return nil, err
		}
		body["description"] = desc
	}
	if cmd.Flags().Changed("context") || cmd.Flags().Changed("context-stdin") {
		ctxText, _, err := resolveTextFlag(cmd, "context")
		if err != nil {
			return nil, err
		}
		body["context"] = ctxText
	}
	if cmd.Flags().Changed("issue-prefix") {
		v, _ := cmd.Flags().GetString("issue-prefix")
		// The handler silently skips an empty prefix (workspace.go:274), so
		// `--issue-prefix ""` would otherwise return 200 without changing
		// anything. Reject it here so the failure is visible.
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("--issue-prefix cannot be empty; clearing the prefix is not supported")
		}
		body["issue_prefix"] = v
	}
	if cmd.Flags().Changed("compact-prompt-file") {
		path, _ := cmd.Flags().GetString("compact-prompt-file")
		if path == "null" {
			body["compact_prompt"] = nil
		} else {
			prompt, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read --compact-prompt-file: %w", err)
			}
			body["compact_prompt"] = string(prompt)
		}
	}
	guard := map[string]any{}
	if cmd.Flags().Changed("idle-guard-mode") {
		mode, _ := cmd.Flags().GetString("idle-guard-mode")
		if mode != "off" && mode != "shadow" && mode != "act" {
			return nil, fmt.Errorf("--idle-guard-mode must be off, shadow or act")
		}
		guard["mode"] = mode
	}
	if cmd.Flags().Changed("idle-guard-after-hours") {
		hours, _ := cmd.Flags().GetInt("idle-guard-after-hours")
		if hours < 1 || hours > 72 {
			return nil, fmt.Errorf("--idle-guard-after-hours must be from 1 to 72")
		}
		guard["after_hours"] = hours
	}
	if len(guard) > 0 {
		body["idle_started_guard"] = guard
	}
	// Each single-key mode flag patches one settings key alone; refuse any
	// other update flag rather than send a mixed patch. The two run-limit flags
	// may be given together: each still writes only its own key (CHE-9026).
	runModePair := map[string]string{"run-guard-mode": "run-budget-mode", "run-budget-mode": "run-guard-mode"}
	for _, single := range []struct{ flag, field, what string }{
		{"time-wakeup-skip-mode", "time_wakeup_skip", "time-wakeup skip mode"},
		{"auto-close-mode", "auto_close", "auto-close mode"},
		{"blocked-run-skip-mode", "blocked_run_skip", "blocked-run skip mode"},
		{"run-guard-mode", "run_guard", "weekly run guard mode"},
		{"run-budget-mode", "run_budget", "run budget mode"},
		{"wakeup-live-join-mode", "wakeup_live_join", "wakeup live-join mode"},
		{"ask-guard-mode", "ask_guard_mode", "ask guard mode"},
	} {
		if !cmd.Flags().Changed(single.flag) {
			continue
		}
		for _, name := range append([]string{"name", "description", "description-stdin", "context", "context-stdin", "context-file", "issue-prefix", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "commit-author-app", "load-smoothing-ceiling-enabled", "compact-agent", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"}, mergeQueueFlags...) {
			if name != single.flag && name != runModePair[single.flag] && cmd.Flags().Changed(name) {
				return nil, fmt.Errorf("--%s cannot be combined with --%s; it changes only the %s", single.flag, name, single.what)
			}
		}
		mode, _ := cmd.Flags().GetString(single.flag)
		if mode != "off" && mode != "warn" && mode != "block" {
			return nil, fmt.Errorf("--%s must be off, warn or block", single.flag)
		}
		if single.field == "ask_guard_mode" {
			body[single.field] = mode
		} else {
			body[single.field] = map[string]any{"mode": mode}
		}
	}
	if cmd.Flags().Changed("commit-author-app") {
		for _, name := range append([]string{"name", "description", "description-stdin", "context", "context-stdin", "context-file", "issue-prefix", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "load-smoothing-ceiling-enabled", "compact-agent", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"}, mergeQueueFlags...) {
			if cmd.Flags().Changed(name) {
				return nil, fmt.Errorf("--commit-author-app cannot be combined with --%s; it changes only commit_author_app", name)
			}
		}
		raw, _ := cmd.Flags().GetString("commit-author-app")
		switch raw {
		case "true", "on":
			body["commit_author_app"] = true
		case "false", "off":
			body["commit_author_app"] = false
		default:
			return nil, fmt.Errorf("--commit-author-app must be true or false (or on/off)")
		}
	}
	if cmd.Flags().Changed("load-smoothing-ceiling-enabled") {
		for _, name := range append([]string{"name", "description", "description-stdin", "context", "context-stdin", "context-file", "issue-prefix", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "commit-author-app", "compact-agent", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"}, mergeQueueFlags...) {
			if cmd.Flags().Changed(name) {
				return nil, fmt.Errorf("--load-smoothing-ceiling-enabled cannot be combined with --%s; it changes only load_smoothing_ceiling_enabled", name)
			}
		}
		raw, _ := cmd.Flags().GetString("load-smoothing-ceiling-enabled")
		switch raw {
		case "true", "on":
			body["load_smoothing_ceiling_enabled"] = true
		case "false", "off":
			body["load_smoothing_ceiling_enabled"] = false
		default:
			return nil, fmt.Errorf("--load-smoothing-ceiling-enabled must be true or false (or on/off)")
		}
	}
	if err := addMergeQueueFlags(cmd, body); err != nil {
		return nil, err
	}
	return body, nil
}

// mergeQueueFlags are the CHE-7408 flags. Each sets one settings key; they may
// be combined with each other and with no other update flag.
var mergeQueueFlags = []string{"merge-queue-routing", "merge-queue-bindings", "merge-queue-watch-issue"}

// addMergeQueueFlags adds the --merge-queue-* values to body. The server's one
// validator checks them, routing block included, so the CLI sends them on.
func addMergeQueueFlags(cmd *cobra.Command, body map[string]any) error {
	var first string
	for _, name := range mergeQueueFlags {
		if cmd.Flags().Changed(name) {
			first = name
			break
		}
	}
	if first == "" {
		return nil
	}
	for _, name := range []string{"name", "description", "description-stdin", "context", "context-stdin", "context-file", "issue-prefix", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "commit-author-app", "load-smoothing-ceiling-enabled", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s cannot be combined with --%s; the --merge-queue-* flags change only their own settings", first, name)
		}
	}
	if cmd.Flags().Changed("merge-queue-routing") {
		body["merge_queue_dequeue_routing"], _ = cmd.Flags().GetString("merge-queue-routing")
	}
	if cmd.Flags().Changed("merge-queue-bindings") {
		raw, _ := cmd.Flags().GetString("merge-queue-bindings")
		var bindings any
		if err := json.Unmarshal([]byte(raw), &bindings); err != nil {
			return fmt.Errorf("--merge-queue-bindings must be JSON like {\"agents\": [...], \"people\": [...]}: %w", err)
		}
		body["merge_queue_actor_bindings"] = bindings
	}
	if cmd.Flags().Changed("merge-queue-watch-issue") {
		issue, _ := cmd.Flags().GetString("merge-queue-watch-issue")
		if issue == "none" {
			issue = ""
		}
		body["merge_queue_watch_issue"] = issue
	}
	return nil
}

func runWorkspaceUpdate(cmd *cobra.Command, args []string) error {
	// Digest mode's client-side validation (digest format, flag exclusivity,
	// input presence) must run before wsID resolution: resolveWorkspaceArg
	// issues a real GET /api/workspaces lookup when args[0] is a slug/prefix
	// rather than a raw UUID, and CHE-789 requires malformed digest-mode
	// requests to be rejected before any request goes out.
	if err := checkBindingFlags(cmd, "workspace.context", ""); err != nil {
		return err
	}
	if cmd.Flags().Changed("expected-before-digest") {
		body, err := buildWorkspaceUpdateDigestBody(cmd)
		if err != nil {
			return err
		}
		body = withBinding(cmd, body, "context")
		if done, err := printHashOnly(cmd, body, "context"); done {
			return err
		}

		wsID, err := resolveWorkspaceArg(cmd, args)
		if err != nil {
			return err
		}
		if wsID == "" {
			return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
		}

		client, err := newAPIClient(cmd)
		if err != nil {
			return err
		}

		ctx, cancel := cli.APIContext(context.Background())
		defer cancel()

		var result map[string]any
		if err := client.PatchJSON(ctx, "/api/workspaces/"+wsID, body, &result); err != nil {
			return digestWriteError("update workspace", err, bodyText(body, "context"), bodyBefore(body))
		}
		return printDigestSwapResult(cmd, "workspace", result)
	}
	if cmd.Flags().Changed("compact-agent") {
		for _, name := range compactAgentExclusive {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--compact-agent cannot be combined with --%s; it changes only the compact agent", name)
			}
		}
	}

	wsID, err := resolveWorkspaceArg(cmd, args)
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	if cmd.Flags().Changed("compact-agent") {
		return runCompactAgentUpdate(ctx, cmd, client, wsID)
	}
	body, err := buildWorkspaceUpdateBody(cmd)
	if err != nil {
		return err
	}
	routing := routingFlagsChanged(cmd)
	if len(body) == 0 && !routing {
		return fmt.Errorf("no fields to update; use --name, --description, --context, --issue-prefix, --compact-prompt-file, --idle-guard-mode, --idle-guard-after-hours, --time-wakeup-skip-mode, --auto-close-mode, --run-guard-mode, --run-budget-mode, --wakeup-live-join-mode, --ask-guard-mode, a --merge-queue-* flag, or a --routing-* flag")
	}

	if routing {
		// CHE-4116: the --routing-* flags are an alias over `background-agents set routing`:
		// the same route, the same stored job.
		current, err := bgRead(ctx, client, wsID, bgWorkspaceScope)
		if err != nil {
			return err
		}
		next, err := routingAliasBody(cmd, current)
		if err != nil {
			return err
		}
		if err := client.PutJSON(ctx, "/api/workspaces/"+wsID+bgWorkspaceScope.path, next, nil); err != nil {
			return bgWriteError("update routing agent", err)
		}
	}
	var ws map[string]any
	if len(body) == 0 {
		if err := client.GetJSON(ctx, "/api/workspaces/"+wsID, &ws); err != nil {
			return fmt.Errorf("read workspace: %w", err)
		}
		return printWorkspace(cmd, ws)
	}
	if err := client.PatchJSON(ctx, "/api/workspaces/"+wsID, body, &ws); err != nil {
		return fmt.Errorf("update workspace: %w", err)
	}

	return printWorkspace(cmd, ws)
}

// printDigestSwapResult renders a CHE-764 digest-mode compare-and-swap
// response: {"workspace"|"squad": {...}, "before_digest": ..., "after_digest":
// ...}. entityKey is "workspace" or "squad" — whichever the caller's endpoint
// nests the updated entity under.
func printDigestSwapResult(cmd *cobra.Command, entityKey string, result map[string]any) error {
	output, _ := cmd.Flags().GetString("output")
	if output != "table" {
		return cli.PrintJSON(os.Stdout, result)
	}

	headers := []string{strings.ToUpper(entityKey) + " ID", "BEFORE_DIGEST", "AFTER_DIGEST"}
	entityID := ""
	if entity, ok := result[entityKey].(map[string]any); ok {
		entityID = strVal(entity, "id")
	}
	rows := [][]string{{
		entityID,
		strVal(result, "before_digest"),
		strVal(result, "after_digest"),
	}}
	cli.PrintTable(os.Stdout, headers, rows)
	return nil
}

func runWorkspaceMcpList(cmd *cobra.Command, args []string) error {
	wsID, err := resolveWorkspaceArg(cmd, args)
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var servers []workspaceMcpServer
	if err := client.GetJSON(ctx, "/api/workspaces/"+wsID+"/mcp-servers", &servers); err != nil {
		return fmt.Errorf("list workspace mcp servers: %w", err)
	}

	return printWorkspaceMcpServers(cmd, servers)
}

func runWorkspaceMcpAdd(cmd *cobra.Command, args []string) error {
	serverName := strings.TrimSpace(args[0])
	if serverName == "" {
		return fmt.Errorf("server name must not be empty")
	}
	wsID, err := resolveWorkspaceArg(cmd, args[1:])
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	entry, ok, err := resolveMcpJSONObject(cmd, "server-config", false)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("one of --server-config, --server-config-stdin, or --server-config-file is required")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var server workspaceMcpServer
	body := map[string]any{"name": serverName, "config": entry}
	if err := client.PostJSON(ctx, "/api/workspaces/"+wsID+"/mcp-servers", body, &server); err != nil {
		return fmt.Errorf("add workspace mcp server: %w", err)
	}

	return printWorkspaceMcpServers(cmd, []workspaceMcpServer{server})
}

func runWorkspaceMcpUpdate(cmd *cobra.Command, args []string) error {
	serverID := strings.TrimSpace(args[0])
	if serverID == "" {
		return fmt.Errorf("server ID must not be empty")
	}
	wsID, err := resolveWorkspaceArg(cmd, args[1:])
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	body := map[string]any{}
	if cmd.Flags().Changed("name") {
		name, _ := cmd.Flags().GetString("name")
		body["name"] = strings.TrimSpace(name)
	}
	entry, ok, err := resolveMcpJSONObject(cmd, "server-config", false)
	if err != nil {
		return err
	}
	if ok {
		body["config"] = entry
	}
	if len(body) == 0 {
		return fmt.Errorf("nothing to update; pass --name and/or one of --server-config, --server-config-stdin, --server-config-file")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var server workspaceMcpServer
	path := "/api/workspaces/" + wsID + "/mcp-servers/" + url.PathEscape(serverID)
	if err := client.PutJSON(ctx, path, body, &server); err != nil {
		return fmt.Errorf("update workspace mcp server: %w", err)
	}

	return printWorkspaceMcpServers(cmd, []workspaceMcpServer{server})
}

func runWorkspaceMcpRemove(cmd *cobra.Command, args []string) error {
	serverID := strings.TrimSpace(args[0])
	if serverID == "" {
		return fmt.Errorf("server ID must not be empty")
	}
	wsID, err := resolveWorkspaceArg(cmd, args[1:])
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	path := "/api/workspaces/" + wsID + "/mcp-servers/" + url.PathEscape(serverID)
	if err := client.DeleteJSON(ctx, path); err != nil {
		return fmt.Errorf("remove workspace mcp server: %w", err)
	}

	fmt.Fprintf(os.Stdout, "removed MCP server %s\n", serverID)
	return nil
}

// workspaceMcpServer is the CLI's half of the write-only boundary. Decoding
// into named fields — rather than a map[string]any that gets re-encoded —
// means a server that regressed to returning a stored entry, or a `url` /
// `headers` inside one, cannot reach stdout through ANY output format. Fields
// not declared here are dropped by encoding/json.
type workspaceMcpServer struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Transport string `json:"transport"`
	// Only set on an agent's assignment list; nil in the workspace library.
	Enabled *bool `json:"enabled,omitempty"`
}

// printWorkspaceMcpServers renders an MCP server list. There is no entry to
// print in either format: the API never returns a stored configuration, and
// the type above is what guarantees this command cannot print one even if the
// API changed its mind.
func printWorkspaceMcpServers(cmd *cobra.Command, servers []workspaceMcpServer) error {
	output, _ := cmd.Flags().GetString("output")
	if output != "table" {
		return cli.PrintJSON(os.Stdout, servers)
	}

	if len(servers) == 0 {
		fmt.Fprintln(os.Stdout, "no MCP servers")
		return nil
	}
	rows := make([][]string, 0, len(servers))
	for _, server := range servers {
		status := ""
		if server.Enabled != nil {
			status = "enabled"
			if !*server.Enabled {
				status = "disabled"
			}
		}
		rows = append(rows, []string{server.ID, server.Name, server.Transport, status})
	}
	cli.PrintTable(os.Stdout, []string{"ID", "NAME", "TRANSPORT", "STATUS"}, rows)
	return nil
}

func runWorkspaceMembers(cmd *cobra.Command, args []string) error {
	wsID, err := resolveWorkspaceArg(cmd, args)
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var members []map[string]any
	if err := client.GetJSON(ctx, "/api/workspaces/"+wsID+"/members", &members); err != nil {
		return fmt.Errorf("list members: %w", err)
	}

	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, members)
	}

	headers := []string{"USER ID", "NAME", "EMAIL", "ROLE"}
	rows := make([][]string, 0, len(members))
	for _, m := range members {
		rows = append(rows, []string{
			strVal(m, "user_id"),
			strVal(m, "name"),
			strVal(m, "email"),
			strVal(m, "role"),
		})
	}
	cli.PrintTable(os.Stdout, headers, rows)
	return nil
}

func runWorkspaceMemberInvite(cmd *cobra.Command, args []string) error {
	email := strings.ToLower(strings.TrimSpace(args[0]))
	if email == "" {
		return fmt.Errorf("email is required")
	}

	// Validate the role client-side to fail fast with a clear message; the
	// server enforces the same rule (normalizeMemberRole rejects unknown roles
	// and CreateInvitation refuses owner). Keep the accepted set in sync.
	role, _ := cmd.Flags().GetString("role")
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		role = "member"
	}
	switch role {
	case "member", "admin":
	case "owner":
		return fmt.Errorf("cannot invite as owner; use --role member or --role admin")
	default:
		return fmt.Errorf("invalid --role %q; expected member or admin", role)
	}

	wsID, err := resolveWorkspaceArg(cmd, args[1:])
	if err != nil {
		return err
	}
	if wsID == "" {
		return fmt.Errorf("workspace ID is required: pass an id/slug/prefix as argument or set MULTICA_WORKSPACE_ID")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	body := map[string]any{"email": email, "role": role}
	var inv map[string]any
	if err := client.PostJSON(ctx, "/api/workspaces/"+wsID+"/members", body, &inv); err != nil {
		return fmt.Errorf("invite member: %w", err)
	}

	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, inv)
	}

	fmt.Fprintf(os.Stdout, "Invitation sent to %s (role: %s, status: %s)\n",
		strVal(inv, "invitee_email"), strVal(inv, "role"), strVal(inv, "status"))
	return nil
}

var routingFlagKeys = map[string]string{
	"routing-agent": "agent_id", "routing-fallback-agent": "fallback_agent_id",
	"routing-statuses": "statuses", "routing-overrides": "overrides",
}

func routingFlagsChanged(cmd *cobra.Command) bool {
	for name := range routingFlagKeys {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

// routingAliasBody is the background-agents PUT body for the --routing-* flags:
// every other job as it is, the routing job with the changed flags laid over it.
// A cleared agent turns routing off, which drops the job.
func routingAliasBody(cmd *cobra.Command, current map[string]bgChain) (map[string]any, error) {
	routing, err := mergeRoutingFlags(cmd, current["routing"])
	if err != nil {
		return nil, err
	}
	next := map[string]any{}
	for job, chain := range current {
		next[job] = chain
	}
	if strVal(routing, "agent_id") == "" {
		delete(next, "routing")
	} else {
		next["routing"] = routing
	}
	return next, nil
}

// mergeRoutingFlags lays the changed --routing-* flags over the current
// routing agent setting; the endpoint replaces the whole setting, so unnamed
// fields must be sent back as they are.
func mergeRoutingFlags(cmd *cobra.Command, current map[string]any) (map[string]any, error) {
	next := map[string]any{}
	for _, key := range routingFlagKeys {
		if v, ok := current[key]; ok {
			next[key] = v
		}
	}
	for _, name := range []string{"routing-agent", "routing-fallback-agent"} {
		if !cmd.Flags().Changed(name) {
			continue
		}
		v, _ := cmd.Flags().GetString(name)
		if v == "none" {
			v = ""
		}
		next[routingFlagKeys[name]] = v
	}
	if cmd.Flags().Changed("routing-statuses") {
		v, _ := cmd.Flags().GetString("routing-statuses")
		next["statuses"] = strings.Split(v, ",")
	}
	if cmd.Flags().Changed("routing-overrides") {
		v, _ := cmd.Flags().GetString("routing-overrides")
		overrides := map[string]string{}
		if v != "none" {
			for _, pair := range strings.Split(v, ",") {
				status, agent, ok := strings.Cut(pair, "=")
				if !ok || strings.TrimSpace(status) == "" || strings.TrimSpace(agent) == "" {
					return nil, fmt.Errorf("--routing-overrides entries must be status=agent-id, got %q", pair)
				}
				overrides[strings.TrimSpace(status)] = strings.TrimSpace(agent)
			}
		}
		next["overrides"] = overrides
	}
	return next, nil
}

// compactAgentExclusive lists every other update flag; --compact-agent changes
// only the compact setting, so any of them next to it is refused before a request.
var compactAgentExclusive = append([]string{"name", "description", "description-stdin", "context", "context-stdin", "context-file", "issue-prefix", "compact-prompt-file", "idle-guard-mode", "idle-guard-after-hours", "time-wakeup-skip-mode", "auto-close-mode", "blocked-run-skip-mode", "run-guard-mode", "run-budget-mode", "wakeup-live-join-mode", "ask-guard-mode", "routing-agent", "routing-fallback-agent", "routing-statuses", "routing-overrides"}, mergeQueueFlags...)

// runCompactAgentUpdate is `--compact-agent <id-or-name|null>` (CHE-2915, DX-6):
// an alias over `background-agents set compact`. The name is resolved in the
// target workspace, not the ambient one, and the saved value is read back.
func runCompactAgentUpdate(ctx context.Context, cmd *cobra.Command, client *cli.APIClient, wsID string) error {
	var id *string // nil resets
	if v, _ := cmd.Flags().GetString("compact-agent"); strings.TrimSpace(v) != "null" {
		client.WorkspaceID = wsID
		resolved, err := resolveAgent(ctx, client, strings.TrimSpace(v))
		if err != nil {
			return err
		}
		id = &resolved
	}
	body, err := bgWriteBody(ctx, client, wsID, bgWorkspaceScope, "compact", map[string]*string{"agent_id": id})
	if err != nil {
		return err
	}
	if err := client.PutJSON(ctx, "/api/workspaces/"+wsID+bgWorkspaceScope.path, body, nil); err != nil {
		return bgWriteError("set compact agent", err)
	}
	saved, err := bgRead(ctx, client, wsID, bgWorkspaceScope)
	if err != nil {
		return err
	}
	want, got := "", strVal(saved["compact"], "agent_id")
	if id != nil {
		want = *id
	}
	if got != want {
		return fmt.Errorf("compact agent was not saved: sent %q, the server now has %q; check that the agent is active in this workspace and you are an owner or admin, then run `multica workspace background-agents list`", want, got)
	}
	return bgPrint(cmd, wsID, bgWorkspaceScope, bgView(bgWorkspaceScope, saved, nil))
}

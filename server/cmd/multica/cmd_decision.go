package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/proseguard"
	"github.com/spf13/cobra"
)

var decisionCmd = &cobra.Command{Use: "decision", Short: "Request and read issue decisions"}

var decisionRequestCmd = &cobra.Command{
	Use: "request", Short: "Ask a named person with one issue comment and one DM message", Args: cobra.NoArgs, RunE: runDecisionRequest,
}

var decisionGetCmd = &cobra.Command{
	Use: "get <id>", Short: "Read a decision request", Args: cobra.ExactArgs(1), RunE: runDecisionGet,
}

var decisionListCmd = &cobra.Command{
	Use: "list", Short: "List decision requests on an issue, or a member's open asks", Args: cobra.NoArgs, RunE: runDecisionList,
}

var decisionWithdrawCmd = &cobra.Command{
	Use: "withdraw <id>", Short: "Withdraw an unanswered decision request", Args: cobra.ExactArgs(1), RunE: runDecisionWithdraw,
}

var decisionSupersedeCmd = &cobra.Command{
	Use: "supersede <open-id>", Short: "Supersede an open duplicate decision request from an already-answered decision", Args: cobra.ExactArgs(1), RunE: runDecisionSupersede,
}

var decisionRevokeCmd = &cobra.Command{
	Use: "revoke <id>", Short: "Revoke an applied action while it is revocable", Args: cobra.ExactArgs(1), RunE: runDecisionRevoke,
	Long: "Undo the action a decision approved, while its type has an inverse and it is not yet revoked. Only the person the ask is for can revoke. The server records who, when and why, and wakes the proposing agent with outcome revoked. An action that needs a passkey must be revoked in the app.",
}

// waitFlagHelp is the --wait help of decision request and decision ask (CHE-6460).
const waitFlagHelp = "Park this issue while the request is open, only when nothing else can proceed. The issue parks only when the workspace sets decision_ask_park=on_wait; with always, every request parks and --wait changes nothing. A blocked issue parks either way"

func init() {
	decisionRequestCmd.Flags().String("issue", "", "Issue UUID or identifier")
	_ = decisionRequestCmd.MarkFlagRequired("issue")
	decisionListCmd.Flags().String("issue", "", "Issue UUID or identifier (or use --for with --state open)")
	decisionListCmd.Flags().String("for", "", "Member's user ID: list that member's open asks workspace-wide (needs --state open)")
	decisionListCmd.Flags().String("state", "", "With --for: open")
	decisionListCmd.Flags().Bool("section", false, "With --for: print the evening brief section (Markdown) instead of JSON")
	decisionListCmd.Flags().Int("older-than-hours", 24, "With --section: only asks open at least this long (24 is PROPOSED, not agreed)")
	decisionListCmd.Flags().Int("max-lines", 5, "With --section: line budget for the section, header and omitted count included")
	decisionListCmd.Flags().Int("brief-lines-used", 0, "With --section: brief lines used outside this section, including lines still to come; the section stays within the 30-line brief maximum")
	decisionListCmd.Flags().StringSlice("exclude-issue", nil, "With --section: skip asks on these issue IDs (already listed in the 08:00 digest)")
	decisionRequestCmd.Flags().String("session", "", "DM lane UUID from chat sessions --issue; must be eligible (it discussed this issue)")
	decisionRequestCmd.Flags().Bool("new-dm", false, "Create a DM for this issue only, when no listed lane discussed it")
	decisionRequestCmd.Flags().String("for", "", "Named person's user or workspace member ID (required unless an open intent names the person)")
	decisionRequestCmd.Flags().String("parent", "", "Comment UUID to reply under (default: top-level; not allowed with an open intent; with workspace setting decision_card_thread on, the card opens a new thread and this comment's thread is its source)")
	decisionRequestCmd.Flags().String("class", "", "reversible, spend, deploy, publish, irreversible, or product_direction")
	decisionRequestCmd.Flags().String("ask-file", "", "UTF-8 JSON ask: context_eli10, agent_did, decision, stakes_if_wrong, options[{label, what_happens, pros[], cons[], cost_or_time, after_choice (agent_run, human_steps, record_only or server_action), agent_commands (argv arrays, for agent_run), agent_surface, action {type issue.status.set with params {status}, or issue.assign with params {assignee_type member or agent, assignee_id UUID}} (required with server_action; refused with the code server_actions_off unless the workspace setting decision_server_actions is on; refused, naming the field path, on a topic ask, --action-file, --kind action, --covers and CI cards), after_wait (with human_steps: exactly one of until_pr {url, state checks, merged, conflicts or dequeued}, until_status {status}, until_issue {issue, state done, ended, in_review or blocked}), design {frame_url, attestation_id} (optional; cites a doop design frame and its attestation run for the design guard; never set frame_updated_at, the server stamps it and a non-zero value is refused with 400 design_version_server_owned)}], recommendation, recommended_option (the exact label of the recommended option; required with two or more options), confidence (optional number 0-1, your own confidence in the recommendation), default_if_no_reply, source_issue_id, covers_issue_ids (optional UUIDs, at most 25, of other issues whose wait this open card covers; an ordinary issue link covers nothing, so a card on a group issue names each covered issue here), source_comment_id, state_claims[{claim, readback_command, observed_at (RFC 3339 with offset, at most 2 hours old)}] (required: each live-state fact the ask relies on, the command that reads it back, and when you ran it). The server moves the recommended option first. The recommendation text is never used to pick it. Refused: two or more options without a matching recommended_option; an inline numbered list (1. a 2. b on one line; use a Markdown list); a bare ID (full UUID outside a Markdown link destination, link it as [what it is](link)); an agent_did with fewer than 10 letters once links and IDs are removed. Advisory hints, never refusals: a decision that looks like several questions (send one request per question), and human_steps that leave values implicit. A workspace in agent_cannot_do_mode warn adds a hint, and in block refuses with 400, an option whose agent_commands or agent_surface name something an agent run cannot do. In warn and block it also refuses an option whose agent_commands only run issue status or issue assign (use after_choice server_action with options[].action issue.status.set or issue.assign) and one that runs decision propose or issue budget raise|top-up (attach the action with --action-file; the passkey goes on this card). A catalog entry with allowed_agents refuses a matching command from any other asking agent. A workspace in decision_card_lint_mode warn adds a hint, and in block refuses with 400 (reason code and field path), a card with: weak_cons (every con of an option is only your time or one more check), option_markdown (a table, heading, image, HTML or fenced code in label, what_happens, pros or cons), option_leak (option text that marks the recommendation, or bold on one label only), default_leak (on class spend, deploy, publish, irreversible or product_direction, a default_if_no_reply that names an option; use \"No action until you pick.\"). In warn and block, a card whose issue comment does not mention the person it asks gets the mention added by the server (logged as mention_missing; never a refusal). The list and ID rules cover context_eli10, decision, stakes_if_wrong, recommendation, default_if_no_reply, options[].label, options[].what_happens, options[].pros[], options[].cons[], options[].cost_or_time. For the Discovery brief card (class reversible): subject \"discovery_brief\"; the reversible ask guard allows it and no other subject. For an ask that approves a file: subject \"artifact_approval\" with artifacts[{attachment_id, label, sha256, supersedes_attachment_id, signed_by{reviewer, comment_id}, supersedes_signed_by{reviewer, comment_id}}]. settings_needed[] (workspace.settings keys you need a person to supply; refused or hinted, by the workspace setting held_setting_ask_mode, when the workspace settings already hold the key: read it with multica workspace get). To ask a human to act also: human_steps[{action, command, values[{name, value, source}], verify_done, observed, files[{path, repo, sha, attachment_id}], dry_run{host, result}}], probes[], after_done. Refused in a human_steps item: a UI path (Settings > Members) with no observed (where and when you saw the control); a repo file path with no files entry (repo plus 40-character commit SHA, or an attachment_id); a command with no dry_run (the host shape you ran it on and its result); a placeholder in the command (<x>, …, ..., YOUR_X, TODO). The same four checks run on --kind action cards: observed, files[] and dry_run are card-level fields, and a command written in a step (code span, fenced block, \"$ \" line, or text after run) needs dry_run")
	decisionRequestCmd.Flags().String("action-file", "", "Optional UTF-8 JSON privileged action Cheese approves on the card: {type, version, params, secret_slots[{slot, target}], expires_in_seconds}. Never put a secret value in it")
	decisionRequestCmd.Flags().String("kind", "decision", "decision (default) asks the person to choose (use with human_steps for human actions while action requests are disabled); action asks them to do something an agent cannot (when enabled on the server)")
	decisionRequestCmd.Flags().StringSlice("covers", nil, "Batch card: ids of open plain choice cards (reversible or product_direction, with no action, governed write or artifact) for the same human that this answer also closes (max 25); every covered card must offer each batch option with the same label and the same what_happens meaning; withdrawing the batch answer withdraws the covered answers too")
	decisionRequestCmd.Flags().String("expires-in", "", "With --kind action: how long the ask stays open, e.g. 72h (default 72h, maximum 168h)")
	decisionRequestCmd.Flags().String("recovers", "", "Ask guard event ID this request answers (from a refusal or a recovery notice); the request clears that event for the person it asks")
	decisionRequestCmd.Flags().String("scope-key", "", "Optional dedup scope key shared with parent/umbrella cards; refuses duplicate open child cards of the same class and scope key")
	decisionRequestCmd.Flags().Bool("wait", false, waitFlagHelp)
	decisionRequestCmd.Flags().String("footer-file", "", "Optional UTF-8 file appended to the issue comment only, e.g. RHC-2 lines")
	decisionRequestCmd.Flags().String("source-comment-file", "", "Optional UTF-8 file posted and bound as ask.source_comment_id atomically in one transaction (single-call --for only; omit ask.source_comment_id in --ask-file)")
	for _, flag := range []string{"class", "ask-file"} {
		_ = decisionRequestCmd.MarkFlagRequired(flag)
	}
	decisionWithdrawCmd.Flags().String("reason", "", "Why the ask no longer needs an answer")
	_ = decisionWithdrawCmd.MarkFlagRequired("reason")
	decisionSupersedeCmd.Flags().String("by-decision", "", "UUID of the already-answered decision request (same or higher class, answered by the same target human)")
	decisionSupersedeCmd.Flags().String("reason", "", "Why the open ask is superseded by --by-decision")
	_ = decisionSupersedeCmd.MarkFlagRequired("by-decision")
	_ = decisionSupersedeCmd.MarkFlagRequired("reason")
	decisionRevokeCmd.Flags().String("why", "", "Why you are revoking (required, at most 1024 bytes)")
	_ = decisionRevokeCmd.MarkFlagRequired("why")
	for _, command := range []*cobra.Command{decisionRequestCmd, decisionGetCmd, decisionListCmd, decisionWithdrawCmd, decisionSupersedeCmd, decisionRevokeCmd} {
		command.Flags().String("output", "json", "Output format: table or json")
		decisionCmd.AddCommand(command)
	}
	rootCmd.AddCommand(decisionCmd)
}

func runDecisionWithdraw(command *cobra.Command, args []string) error {
	reason, _ := command.Flags().GetString("reason")
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason must not be empty")
	}
	client, err := newAPIClient(command)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result map[string]any
	if err := client.PostJSON(ctx, "/api/decisions/"+url.PathEscape(args[0])+"/withdraw", map[string]any{"reason": reason}, &result); err != nil {
		return fmt.Errorf("withdraw decision: %w", err)
	}
	return printDecisions(command, []map[string]any{result}, false)
}

func runDecisionSupersede(command *cobra.Command, args []string) error {
	byDecision, _ := command.Flags().GetString("by-decision")
	if strings.TrimSpace(byDecision) == "" {
		return fmt.Errorf("--by-decision must not be empty")
	}
	reason, _ := command.Flags().GetString("reason")
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason must not be empty")
	}
	client, err := newAPIClient(command)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result map[string]any
	if err := client.PostJSON(ctx, "/api/decisions/"+url.PathEscape(args[0])+"/supersede", map[string]any{
		"by_decision_id": strings.TrimSpace(byDecision),
		"reason":         reason,
	}, &result); err != nil {
		return fmt.Errorf("supersede decision: %w", err)
	}
	return printDecisions(command, []map[string]any{result}, false)
}

func runDecisionRevoke(command *cobra.Command, args []string) error {
	why, _ := command.Flags().GetString("why")
	if strings.TrimSpace(why) == "" {
		return fmt.Errorf("--why must not be empty")
	}
	client, err := newAPIClient(command)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result map[string]any
	if err := client.PostJSON(ctx, "/api/decision-requests/"+url.PathEscape(args[0])+"/revoke", map[string]any{"reason": why}, &result); err != nil {
		return fmt.Errorf("revoke decision: %w", err)
	}
	return cli.PrintJSON(os.Stdout, result)
}

func runDecisionRequest(command *cobra.Command, _ []string) error {
	issueRef, _ := command.Flags().GetString("issue")
	sessionID, _ := command.Flags().GetString("session")
	newDM, _ := command.Flags().GetBool("new-dm")
	humanID, _ := command.Flags().GetString("for")
	class, _ := command.Flags().GetString("class")
	askPath, _ := command.Flags().GetString("ask-file")
	footerPath, _ := command.Flags().GetString("footer-file")
	sourceCommentPath, _ := command.Flags().GetString("source-comment-file")
	actionPath, _ := command.Flags().GetString("action-file")
	parentID, _ := command.Flags().GetString("parent")
	kind, _ := command.Flags().GetString("kind")
	expiresIn, _ := command.Flags().GetString("expires-in")
	if err := checkRequestKind(kind, expiresIn, actionPath != ""); err != nil {
		return err
	}
	recovers, _ := command.Flags().GetString("recovers")
	if issueRef == "" || class == "" || askPath == "" {
		return fmt.Errorf("--issue, --class, and --ask-file are required")
	}
	if newDM && (sessionID != "" || humanID == "") || !newDM && sessionID == "" && humanID == "" {
		return fmt.Errorf("choose --session, or --for (add --new-dm to force a new DM)")
	}
	sourceCommentContent := ""
	if sourceCommentPath != "" {
		if humanID == "" {
			return fmt.Errorf("--source-comment-file requires --for (single-call atomic request)")
		}
		var err error
		if sourceCommentContent, err = readDecisionText(sourceCommentPath, "source-comment"); err != nil {
			return err
		}
	}
	askText, err := readDecisionText(askPath, "ask")
	if err != nil {
		return err
	}
	ask, err := decisiontx.DecodeAskKindWithInlineSource([]byte(askText), kind, sourceCommentContent != "")
	if err != nil {
		return err
	}
	footer := ""
	if footerPath != "" {
		if footer, err = readDecisionText(footerPath, "footer"); err != nil {
			return err
		}
	}
	var action json.RawMessage
	if actionPath != "" {
		if action, err = readDecisionAction(actionPath); err != nil {
			return err
		}
	}
	client, err := newAPIClient(command)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	issue, err := resolveIssueRef(ctx, client, issueRef)
	if err != nil {
		return err
	}
	if !strings.EqualFold(ask.SourceIssueID, issue.ID) {
		return fmt.Errorf("ask.source_issue_id must match --issue")
	}
	if proseguard.IsManagedRun(os.Getenv) {
		cands := proseguard.DecisionCandidates(kind, issue.Display, ask, footer)
		if sourceCommentContent != "" {
			cands = append(cands, proseguard.Candidate{
				ID:         "source_comment",
				Route:      "cli.decision.request.source_comment",
				Kind:       proseguard.KindComment,
				Tool:       "multica",
				Subcommand: "decision request",
				Issue:      issue.Display,
				Bytes:      []byte(sourceCommentContent),
				HasBytes:   true,
			})
		}
		if err := checkCLIProse(ctx, command, issue.Display, cands); err != nil {
			return err
		}
	}
	body := map[string]any{
		"issue_id": issue.ID, "session_id": sessionID, "new_dm": newDM, "for": humanID, "ask": ask, "footer": footer, "parent_id": parentID, "escalation_class": class,
	}
	if action != nil {
		body["action"] = action
	}
	if covers, _ := command.Flags().GetStringSlice("covers"); len(covers) > 0 {
		body["covers_request_ids"] = covers
	}
	if kind == decisiontx.KindAction {
		// The raw file goes up so the server's strict action decoder sees no empty decision fields.
		body["kind"], body["ask"] = kind, json.RawMessage(askText)
		if expiresIn != "" {
			body["expires_in"] = expiresIn
		}
	}
	if sourceCommentContent != "" {
		body["source_comment_content"] = sourceCommentContent
	}
	if recovers != "" {
		body["recovers"] = recovers
	}
	if scopeKey, _ := command.Flags().GetString("scope-key"); strings.TrimSpace(scopeKey) != "" {
		body["scope_key"] = strings.TrimSpace(scopeKey)
	}
	if wait, _ := command.Flags().GetBool("wait"); wait {
		body["wait"] = true
	}
	var result map[string]any
	if err := client.PostJSON(ctx, "/api/decisions", body, &result); err != nil {
		return fmt.Errorf("request decision: %w", err)
	}
	printAskHints(command, decisiontx.LintAsk(ask), result)
	return printDecisions(command, []map[string]any{result}, false)
}

// checkRequestKind refuses what the server would refuse, before any call. The
// server stays the authority on the expiry bounds.
func checkRequestKind(kind, expiresIn string, hasActionFile bool) error {
	switch kind {
	case decisiontx.KindDecision:
		if expiresIn != "" {
			return fmt.Errorf("--expires-in applies to --kind action only")
		}
		return nil
	case decisiontx.KindAction:
	default:
		return fmt.Errorf("--kind must be decision or action")
	}
	if hasActionFile {
		return fmt.Errorf("--action-file cannot be used with --kind action")
	}
	if expiresIn != "" {
		if expiry, err := time.ParseDuration(expiresIn); err != nil || expiry <= 0 || expiry > 168*time.Hour {
			return fmt.Errorf("--expires-in must be a duration above 0 and at most 168h, for example 72h")
		}
	}
	return nil
}

// printAskHints writes each distinct advisory hint once on stderr and drops the
// server copy so JSON stdout keeps the stored request shape.
func printAskHints(command *cobra.Command, local []string, result map[string]any) {
	seen := make(map[string]bool)
	hints := local
	if server, ok := result["hints"].([]any); ok {
		for _, hint := range server {
			if text, ok := hint.(string); ok {
				hints = append(hints, text)
			}
		}
	}
	delete(result, "hints")
	for _, hint := range hints {
		if !seen[hint] {
			seen[hint] = true
			fmt.Fprintln(command.ErrOrStderr(), "hint: "+hint)
		}
	}
}

// readDecisionAction loads --action-file. It checks only the envelope the
// server's wire type accepts, so a typo such as "secrets" fails here instead
// of being dropped; the allowlist and params are the server's to validate.
func readDecisionAction(path string) (json.RawMessage, error) {
	text, err := readDecisionText(path, "action")
	if err != nil {
		return nil, err
	}
	var action struct {
		Type             string          `json:"type"`
		Version          int             `json:"version"`
		Params           json.RawMessage `json:"params,omitempty"`
		SecretSlots      json.RawMessage `json:"secret_slots,omitempty"`
		ExpiresInSeconds int64           `json:"expires_in_seconds,omitempty"`
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&action); err != nil || decoder.More() {
		return nil, fmt.Errorf("action file must contain exactly one JSON object with only type, version, params, secret_slots and expires_in_seconds")
	}
	if action.Type == "" || action.Version < 1 {
		return nil, fmt.Errorf("action file needs a type and a version of 1 or more")
	}
	return json.Marshal(action)
}

func readDecisionText(path, label string) (string, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s file: %w", label, err)
	}
	if !utf8.Valid(text) {
		return "", fmt.Errorf("%s file must contain valid UTF-8", label)
	}
	if (label == "ask" || label == "action" || label == "source-comment") && strings.TrimSpace(string(text)) == "" {
		return "", fmt.Errorf("%s file must not be empty", label)
	}
	return string(text), nil
}

func runDecisionGet(command *cobra.Command, args []string) error {
	client, err := newAPIClient(command)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	var result map[string]any
	if err := client.GetJSON(ctx, "/api/decisions/"+url.PathEscape(args[0]), &result); err != nil {
		return fmt.Errorf("get decision: %w", err)
	}
	return printDecisions(command, []map[string]any{result}, false)
}

func runDecisionList(command *cobra.Command, _ []string) error {
	issueRef, _ := command.Flags().GetString("issue")
	if memberID, _ := command.Flags().GetString("for"); memberID != "" {
		if issueRef != "" {
			return fmt.Errorf("use --issue or --for, not both")
		}
		return runDecisionListOpenAsks(command, memberID)
	}
	if issueRef == "" {
		return fmt.Errorf("--issue is required")
	}
	client, err := newAPIClient(command)
	if err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()
	issue, err := resolveIssueRef(ctx, client, issueRef)
	if err != nil {
		return err
	}
	var requests []map[string]any
	if err := client.GetJSON(ctx, "/api/decisions?"+url.Values{"issue": {issue.ID}}.Encode(), &requests); err != nil {
		return fmt.Errorf("list decisions: %w", err)
	}
	for _, request := range requests {
		request["issue_identifier"] = issue.Display
	}
	return printDecisions(command, requests, true)
}

func printDecisions(command *cobra.Command, requests []map[string]any, list bool) error {
	output, _ := command.Flags().GetString("output")
	if output != "table" {
		if list {
			return cli.PrintJSON(os.Stdout, requests)
		}
		return cli.PrintJSON(os.Stdout, requests[0])
	}
	rows := make([][]string, 0, len(requests))
	revoked := false
	for _, request := range requests {
		row := []string{strVal(request, "issue_identifier"), decisionHeadline(strVal(request, "ask")), strVal(request, "status") + " / " + strVal(request, "escalation_class"), strVal(request, "id")}
		if text := revokeSummary(request); text != "" {
			revoked = true
			row = append(row, text)
		} else {
			row = append(row, "")
		}
		rows = append(rows, row)
	}
	headers := []string{"ISSUE", "DECISION", "STATUS / CLASS", "ID"}
	if revoked {
		headers = append(headers, "REVOKED")
	} else {
		for i := range rows {
			rows[i] = rows[i][:4]
		}
	}
	cli.PrintTable(os.Stdout, headers, rows)
	return nil
}

func decisionHeadline(ask string) string {
	if _, headline, ok := strings.Cut(ask, "**Decision**\n"); ok {
		ask = headline
	}
	if headline, _, ok := strings.Cut(ask, "\n"); ok {
		ask = headline
	}
	return oneLine(ask, 100)
}

// revokeSummary reads the revoke record of a decision: when (ICT), by whom, why.
func revokeSummary(request map[string]any) string {
	record, ok := request["revoke"].(map[string]any)
	if !ok {
		return ""
	}
	when := strVal(record, "at")
	if at, err := time.Parse(time.RFC3339Nano, when); err == nil {
		when = at.In(time.FixedZone("ICT", 7*60*60)).Format("2006-01-02 15:04 ICT")
	}
	return when + " by " + strVal(record, "by") + ": " + strVal(record, "reason")
}

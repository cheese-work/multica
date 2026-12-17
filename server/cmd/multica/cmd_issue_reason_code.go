package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// --reason-code (CHE-13181): why an issue is blocked, from a closed set. The
// server validates it too and routes the move; this side refuses early.
var blockedReasonCodes = []string{"human", "dependency", "host", "access", "review_gate", "obsolete", "other"}

const blockedReasonCodeHelp = "human, access: routed to need_decision without a run\n" +
	"  dependency: needs --blocked-on and a live wakeup of the issue's agent owner on that ref,\n" +
	"    else the move is refused; create it first, e.g. multica issue wakeup create <id> --until-pr merged\n" +
	"      --expires-in 24h --on-timeout wake --instruction \"Continue once the PR merges\"\n" +
	"  review_gate: re-picks a reviewer of a lab absent from every author, else need_decision\n" +
	"  obsolete: routed to cancelled\n" +
	"  host, other: stay blocked; at most one run per 24 hours per issue and code"

// parseReasonCodeFlag returns the --reason-code value, or "" when the flag is
// unset. It is refused on any status but blocked and outside the enum.
func parseReasonCodeFlag(cmd *cobra.Command, status, blockedOn string) (string, error) {
	if !cmd.Flags().Changed("reason-code") {
		return "", nil
	}
	code, _ := cmd.Flags().GetString("reason-code")
	code = strings.TrimSpace(code)
	if status != "blocked" {
		return "", fmt.Errorf("--reason-code is only accepted with status blocked, not %q", status)
	}
	if !slices.Contains(blockedReasonCodes, code) {
		return "", fmt.Errorf("--reason-code %q is not one of: %s", code, strings.Join(blockedReasonCodes, ", "))
	}
	if code == "dependency" && blockedOn == "" {
		return "", fmt.Errorf("--reason-code dependency requires --blocked-on <ref>. Forms:\n%s", blockedOnFormsHelp)
	}
	return code, nil
}

// reasonCodeRecorded reports whether the server honoured --reason-code: the
// issue was routed away from blocked, or it stays blocked with the code stored.
func reasonCodeRecorded(result map[string]any, code string) bool {
	if status := strVal(result, "status"); status != "" && status != "blocked" {
		return true
	}
	meta, _ := result["metadata"].(map[string]any)
	return meta["blocked_reason_code"] == code
}

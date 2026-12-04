package main

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/guard"
)

const commentContentFileRuleID = "cli.comment.content_file_required"

type commentInputRefusal struct {
	RuleID      string   `json:"rule_id"`
	RuleVersion int      `json:"rule_version"`
	Reason      string   `json:"reason"`
	FixArgv     []string `json:"fix_argv"`
	Fix         string   `json:"fix"`
}

type commentInputLog struct {
	issue   string
	source  string
	policy  string
	hash    string
	attempt string
}

func newCommentInputLog(cmd *cobra.Command, args []string) *commentInputLog {
	if !agentCommentTask(cmd) {
		return nil
	}
	issue := ""
	if len(args) > 0 {
		issue = args[0]
	}
	pol, _ := guard.PolicyFromEnv(os.Getenv)
	mode := "off"
	if pol.Lockdown() {
		mode = "unverifiable"
	} else {
		for i := range pol.Plugins {
			if pol.Plugins[i].Builtin == "multica-comment" {
				mode = pol.Plugins[i].Action
				break
			}
		}
	}
	return &commentInputLog{issue: issue, source: commentInputSource(cmd), policy: mode,
		hash: safePolicyDigest(os.Getenv(guard.PolicySHAEnv)), attempt: uuid.NewString()}
}

func commentInputSource(cmd *cobra.Command) string {
	inline := cmd.Flags().Changed("content")
	stdin, _ := cmd.Flags().GetBool("content-stdin")
	file, _ := cmd.Flags().GetString("content-file")
	count := 0
	for _, set := range []bool{inline, stdin, file != ""} {
		if set {
			count++
		}
	}
	if count > 1 {
		return "mixed"
	}
	switch {
	case inline:
		return "inline"
	case stdin:
		return "stdin"
	case file != "":
		return "file"
	default:
		return "bodyless"
	}
}

func safePolicyDigest(value string) string {
	if len(value) != 64 {
		return ""
	}
	for _, r := range value {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return ""
		}
	}
	return strings.ToLower(value)
}

func commentInputLogAction(log *commentInputLog) string {
	if log != nil && log.policy == guard.ActionShadow {
		return guard.KindShadowHit
	}
	return guard.KindPass
}

// record is best effort. Guard telemetry must never prevent comment delivery.
func (l *commentInputLog) record(action, phase string) {
	if l == nil {
		return
	}
	path := os.Getenv(guard.LogEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fields := []string{"source=" + l.source, "phase=" + phase, "policy=" + l.policy, "rule_version=1", "attempt_id=" + l.attempt}
	if l.hash != "" {
		fields = append(fields, "policy_sha256="+l.hash)
	}
	_ = guard.WriteLogRecord(f, guard.LogRecord{Time: time.Now().UTC().Format(time.RFC3339),
		Plugin: "comment-content-file", Action: action, Tool: "multica", Sub: "issue comment",
		Line: commentContentFileRuleID, Issue: l.issue, Note: strings.Join(fields, " ")})
}

// refuseAgentInlineComment runs before any body resolution, client creation,
// upload, or mutation. It deliberately does not resolve a human profile.
func refuseAgentInlineComment(cmd *cobra.Command, args []string) error {
	if !agentCommentTask(cmd) {
		return nil
	}
	inline := cmd.Flags().Changed("content")
	stdin, _ := cmd.Flags().GetBool("content-stdin")
	if !inline && !stdin {
		return nil
	}

	policy, _ := guard.PolicyFromEnv(os.Getenv)
	if policy.Lockdown() {
		// An unreadable policy must not make an agent's rejected body a way
		// around the content-source boundary.
	} else {
		matched := false
		for i := range policy.Plugins {
			p := &policy.Plugins[i]
			if p.Builtin == "multica-comment" {
				matched = true
				if p.Action != guard.ActionDeny {
					return nil
				}
			}
		}
		if !matched {
			return nil
		}
	}

	issue := "<issue-id>"
	if len(args) > 0 {
		issue = args[0]
	}
	fixArgv := []string{"issue", "comment", "add", issue, "--content-file", "./reply.md"}
	fixArgv = appendSafeCommentFlags(cmd, fixArgv)
	fix := `"$MULTICA_CLI_PATH" ` + quoteCommentCommand(fixArgv)
	reason := "write the intended UTF-8 body to ./reply.md, then retry with --content-file; this refusal did not create or delete a draft"
	line, _ := json.Marshal(commentInputRefusal{
		RuleID:      commentContentFileRuleID,
		RuleVersion: 1,
		Reason:      reason,
		FixArgv:     fixArgv,
		Fix:         fix,
	})
	return &cli.UserMessageError{Msg: string(line)}
}

func agentCommentTask(cmd *cobra.Command) bool {
	if inDaemonTaskIdentityContext() {
		return true
	}
	token, err := cmd.Flags().GetString("token")
	if err != nil {
		token, _ = cmd.InheritedFlags().GetString("token")
	}
	if token == "" {
		token = os.Getenv("MULTICA_TOKEN")
	}
	return strings.HasPrefix(token, cli.TaskTokenPrefix)
}

func appendSafeCommentFlags(cmd *cobra.Command, argv []string) []string {
	for _, name := range []string{"parent", "output", "attachment", "allow-external-file", "idempotency-key", "ask", "no-ask", "notify-only", "decision-intent", "decision-record", "decision-veto", "message", "source-comment", "context-message", "class", "from-thread", "resolve-thread", "supersedes", "steer", "steer-active"} {
		flag := cmd.Flags().Lookup(name)
		if flag == nil || !flag.Changed {
			continue
		}
		switch flag.Value.Type() {
		case "bool":
			v, _ := cmd.Flags().GetBool(name)
			if v {
				argv = append(argv, "--"+name)
			}
		case "stringArray", "stringSlice":
			var values []string
			if flag.Value.Type() == "stringArray" {
				values, _ = cmd.Flags().GetStringArray(name)
			} else {
				values, _ = cmd.Flags().GetStringSlice(name)
			}
			for _, value := range values {
				argv = append(argv, "--"+name, value)
			}
		default:
			argv = append(argv, "--"+name, flag.Value.String())
		}
	}
	return argv
}

func quoteCommentCommand(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		if runtime.GOOS == "windows" {
			quoted[i] = windowsQuoteArg(arg)
		} else {
			quoted[i] = shellQuoteArg(arg)
		}
	}
	return strings.Join(quoted, " ")
}

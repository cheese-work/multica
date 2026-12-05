package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/guard"
	"github.com/multica-ai/multica/server/internal/proseguard"
)

var guardProseStatusCmd = &cobra.Command{
	Use:   "prose-status",
	Short: "Show local prose-checker policy mode, bundle identity and readiness",
	Args:  cobra.NoArgs,
	RunE:  runGuardProseStatus,
}

var guardProseCheckCmd = &cobra.Command{
	Use:   "prose-check <file...>",
	Short: "Check one or more UTF-8 draft files against the local prose policy without modifying them",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runGuardProseCheck,
}

func init() {
	guardProseStatusCmd.Flags().String("output", "json", "Output format: table or json")
	guardProseCheckCmd.Flags().String("output", "json", "Output format: table or json")
	guardProseCheckCmd.Flags().String("route", "cli.guard.prose_check", "Logical publication route for evidence")
	guardProseCheckCmd.Flags().String("kind", proseguard.KindDoc, "Candidate kind (comment, issue_description, decision_request, attachment, doc, plan, pr, verdict, handoff)")
	guardProseCheckCmd.Flags().String("issue", "", "Optional issue identifier for context")
	guardCmd.AddCommand(guardProseStatusCmd, guardProseCheckCmd)
}

func newCLIProseEvaluator(cmd *cobra.Command) *proseguard.Evaluator {
	pol, warn := guard.PolicyFromEnv(os.Getenv)
	if warn != "" {
		var errOut io.Writer = os.Stderr
		if cmd != nil {
			errOut = cmd.ErrOrStderr()
		}
		fmt.Fprintln(errOut, warn)
	}
	wd, _ := os.Getwd()
	return &proseguard.Evaluator{
		Getenv:     os.Getenv,
		WorkDir:    wd,
		Policy:     pol,
		PolicyWarn: warn,
	}
}

// cliProseWillEvaluate reports whether the current CLI call is inside a managed
// agent run with prose policy set to shadow, deny, or lockdown. Human calls and
// default-off runs return false without starting Python or making extra API reads.
func cliProseWillEvaluate(cmd *cobra.Command) bool {
	if !proseguard.IsManagedRun(os.Getenv) {
		return false
	}
	return newCLIProseEvaluator(cmd).WillEvaluate()
}

// checkCLIProse evaluates preflight candidates for a Multica CLI write route.
// On an unmanaged member call or an empty candidate list it is a no-op.
func checkCLIProse(ctx context.Context, cmd *cobra.Command, issue string, candidates []proseguard.Candidate) error {
	if len(candidates) == 0 || !proseguard.IsManagedRun(os.Getenv) {
		return nil
	}
	ev := newCLIProseEvaluator(cmd)
	_, err := ev.Check(ctx, issue, candidates)
	return err
}

func isMarkdownAttachmentPath(path string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".md", ".markdown", ".mdown", ".mkd":
		return true
	default:
		return false
	}
}

func markdownAttachmentKind(path string) string {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	if strings.HasPrefix(base, "plan") {
		return proseguard.KindPlan
	}
	return proseguard.KindAttachment
}

func hasMarkdownAttachments(pending []pendingAttachment) bool {
	for _, att := range pending {
		if isMarkdownAttachmentPath(att.path) {
			return true
		}
	}
	return false
}

func appendMarkdownAttachmentCandidates(route, subcommand, issue string, pending []pendingAttachment, dst []proseguard.Candidate) []proseguard.Candidate {
	for i, att := range pending {
		if !isMarkdownAttachmentPath(att.path) {
			continue
		}
		dst = append(dst, proseguard.Candidate{
			ID:         fmt.Sprintf("attachment-%d:%s", i, filepath.Base(att.path)),
			Route:      route,
			Kind:       markdownAttachmentKind(att.path),
			Tool:       "multica",
			Subcommand: subcommand,
			Issue:      issue,
			Bytes:      att.data,
			HasBytes:   true,
		})
	}
	return dst
}

// attachmentLinkSpan freezes one inline Markdown link/image destination byte span
// in a pre-upload body that resolves to a local attachment in the same CLI call.
type attachmentLinkSpan struct {
	start         int
	stop          int
	attachmentIdx int
	target        string
}

func captureAttachmentLinkManifest(body string, pending []pendingAttachment) []attachmentLinkSpan {
	if body == "" || len(pending) == 0 {
		return nil
	}
	paths := make([]string, len(pending))
	for i, att := range pending {
		paths[i] = att.path
	}
	matcher := newAttachmentLinkMatcher(paths)
	if len(matcher.byPath) == 0 {
		return nil
	}

	source := []byte(body)
	links := &attachmentLinkParser{
		InlineParser: parser.NewLinkParser(),
		destSpans:    map[ast.Node]text.Segment{},
	}
	inlineParsers := parser.DefaultInlineParsers()
	for i := range inlineParsers {
		if inlineParsers[i].Value == links.InlineParser {
			inlineParsers[i].Value = links
		}
	}
	markdown := parser.NewParser(
		parser.WithBlockParsers(parser.DefaultBlockParsers()...),
		parser.WithInlineParsers(inlineParsers...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
	)
	doc := markdown.Parse(text.NewReader(source))

	var spans []attachmentLinkSpan
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var dest []byte
		switch node := n.(type) {
		case *ast.Link:
			dest = node.Destination
		case *ast.Image:
			dest = node.Destination
		default:
			return ast.WalkContinue, nil
		}
		span, ok := links.destSpans[n]
		if !ok || span.Start < 0 || span.Stop > len(source) || !bytes.Equal(source[span.Start:span.Stop], dest) {
			return ast.WalkContinue, nil
		}
		target := string(dest)
		idx, ok := matcher.match(target)
		if !ok || idx < 0 || idx >= len(pending) {
			return ast.WalkContinue, nil
		}
		spans = append(spans, attachmentLinkSpan{
			start:         span.Start,
			stop:          span.Stop,
			attachmentIdx: idx,
			target:        target,
		})
		return ast.WalkContinue, nil
	})
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	return spans
}

// verifyAttachmentLinkEnvelope proves that postUpload differs from preUpload ONLY
// at the frozen protected link/image destination spans recorded before upload.
// If anything outside those destinations changed, publication aborts before the
// final write and reports orphan attachment IDs for exact cleanup.
func verifyAttachmentLinkEnvelope(preUpload, postUpload string, manifest []attachmentLinkSpan, uploaded []cli.AttachmentResponse, orphanIDs []string) error {
	var b strings.Builder
	source := []byte(preUpload)
	last := 0
	for _, s := range manifest {
		if s.attachmentIdx < 0 || s.attachmentIdx >= len(uploaded) {
			continue
		}
		u := attachmentBodyURL(uploaded[s.attachmentIdx])
		if u == "" {
			continue
		}
		if s.start < last || s.stop > len(source) {
			return formatOrphanEnvelopeError("overlapping or out-of-bounds attachment link span", orphanIDs)
		}
		b.Write(source[last:s.start])
		b.WriteString(u)
		last = s.stop
	}
	b.Write(source[last:])
	if b.String() != postUpload {
		return formatOrphanEnvelopeError("post-upload content differed outside recorded link destination substitutions", orphanIDs)
	}
	return nil
}

func formatOrphanEnvelopeError(reason string, orphanIDs []string) error {
	if len(orphanIDs) == 0 {
		return fmt.Errorf("proseguard: final attachment envelope verification failed (%s); publication aborted", reason)
	}
	cmds := make([]string, 0, len(orphanIDs))
	for _, id := range orphanIDs {
		if strings.TrimSpace(id) != "" {
			cmds = append(cmds, "multica attachment delete "+id)
		}
	}
	return fmt.Errorf("proseguard: final attachment envelope verification failed (%s); publication aborted before write; orphan attachment IDs %v — clean up with `%s`",
		reason, orphanIDs, strings.Join(cmds, " && "))
}

func runGuardProseStatus(cmd *cobra.Command, _ []string) error {
	ev := newCLIProseEvaluator(cmd)
	rep := ev.Status()
	output, _ := cmd.Flags().GetString("output")
	if output == "table" {
		errStr := ""
		if rep.Error != nil {
			errStr = rep.Error.Code + ": " + rep.Error.Message
		}
		cli.PrintTable(cmd.OutOrStdout(),
			[]string{"MODE", "MANAGED", "HARNESS", "LOCKDOWN", "CHECKER_SHA256", "ERROR"},
			[][]string{{
				rep.Mode,
				fmt.Sprintf("%v", rep.ManagedRun),
				rep.Harness,
				fmt.Sprintf("%v", rep.Lockdown),
				derefOrDash(rep.ExpectedCheckerSHA256),
				errStr,
			}},
		)
		return nil
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func runGuardProseCheck(cmd *cobra.Command, args []string) error {
	route, _ := cmd.Flags().GetString("route")
	kind, _ := cmd.Flags().GetString("kind")
	issue, _ := cmd.Flags().GetString("issue")
	output, _ := cmd.Flags().GetString("output")

	ev := newCLIProseEvaluator(cmd)
	// Explicit `guard prose-check` evaluates drafts even outside a daemon task,
	// without writing enforcement shadow cohort files unless configured.
	baseGetenv := ev.Getenv
	if baseGetenv == nil {
		baseGetenv = os.Getenv
	}
	if !proseguard.IsManagedRun(baseGetenv) {
		ev.Getenv = func(k string) string {
			if k == "MULTICA_AGENT_ID" {
				return "prose-check-cli"
			}
			return baseGetenv(k)
		}
	}

	cands := make([]proseguard.Candidate, 0, len(args))
	for i, p := range args {
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			cands = append(cands, proseguard.Candidate{
				ID:         fmt.Sprintf("%d:%s", i, filepath.Base(p)),
				Route:      route,
				Kind:       kind,
				Tool:       "multica",
				Subcommand: "guard prose-check",
				Issue:      issue,
				Error: &proseguard.CandidateError{
					Code:    "unreadable-file",
					Message: readErr.Error(),
				},
			})
			continue
		}
		cands = append(cands, proseguard.Candidate{
			ID:         fmt.Sprintf("%d:%s", i, filepath.Base(p)),
			Route:      route,
			Kind:       kind,
			Tool:       "multica",
			Subcommand: "guard prose-check",
			Issue:      issue,
			Bytes:      data,
			HasBytes:   true,
		})
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	resp, checkErr := ev.Check(ctx, issue, cands)
	var refErr *proseguard.RefusedError
	if checkErr != nil && !errors.As(checkErr, &refErr) {
		return checkErr
	}
	if refErr != nil && resp == nil {
		resp = refErr.Response
	}

	if output == "table" && resp != nil {
		rows := make([][]string, 0, len(resp.Candidates))
		for _, c := range resp.Candidates {
			adv := len(c.Violations) - c.BlockingCount
			if adv < 0 {
				adv = 0
			}
			rows = append(rows, []string{
				c.ID,
				c.Evaluation,
				c.Disposition,
				fmt.Sprintf("%d", c.BlockingCount),
				fmt.Sprintf("%d", adv),
			})
		}
		cli.PrintTable(cmd.OutOrStdout(), []string{"CANDIDATE", "EVALUATION", "DISPOSITION", "BLOCKING", "ADVISORY"}, rows)
	} else if resp != nil {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}

	if refErr != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), refErr.Error())
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		guardExit(2)
	}
	return nil
}

func derefOrDash(p *string) string {
	if p == nil || *p == "" {
		return "—"
	}
	return *p
}

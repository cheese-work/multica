package proseguard

import (
	"fmt"
	"strings"

	"github.com/multica-ai/multica/server/internal/decisiontx"
)

// DecisionCandidates extracts the human-readable prose of a decoded decision or
// action request plus optional footer into preflight Candidates while leaving
// structured values, shell commands, IDs, URLs, action parameters and attested
// state claims untouched. An unsupported kind yields an explicit checker-error
// candidate so it never silently skips prose checking.
func DecisionCandidates(kind, issue string, ask decisiontx.Ask, footer string) []Candidate {
	var b strings.Builder
	writeSection := func(heading, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("## ")
		b.WriteString(heading)
		b.WriteByte('\n')
		b.WriteString(text)
	}

	switch kind {
	case decisiontx.KindDecision:
		writeSection("Context", ask.ContextELI10)
		writeSection("Agent", ask.AgentDid)
		writeSection("Decision", ask.Decision)
		writeSection("Stakes", ask.StakesIfWrong)
		for i, opt := range ask.Options {
			n := i + 1
			writeSection(fmt.Sprintf("Option %d Label", n), opt.Label)
			writeSection(fmt.Sprintf("Option %d Outcome", n), opt.WhatHappens)
			for j, pro := range opt.Pros {
				writeSection(fmt.Sprintf("Option %d Pro %d", n, j+1), pro)
			}
			for j, con := range opt.Cons {
				writeSection(fmt.Sprintf("Option %d Con %d", n, j+1), con)
			}
			writeSection(fmt.Sprintf("Option %d Cost", n), opt.CostOrTime)
		}
		for i, step := range ask.HumanSteps {
			n := i + 1
			// step.Command and step.Values are structured/executable data, not prose.
			writeSection(fmt.Sprintf("Step %d Action", n), step.Action)
			writeSection(fmt.Sprintf("Step %d Done", n), step.VerifyDone)
		}
		writeSection("After", ask.AfterDone)
		writeSection("Recommendation", ask.Recommendation)
		writeSection("Default", ask.DefaultIfNoReply)

	case decisiontx.KindAction:
		writeSection("Context", ask.ContextELI10)
		writeSection("Agent", ask.AgentDid)
		writeSection("Why", ask.WhyHuman)
		for i, step := range ask.Steps {
			writeSection(fmt.Sprintf("Step %d", i+1), step)
		}
		writeSection("Done", ask.DoneWhen)
		writeSection("Default", ask.DefaultIfNoReply)

	default:
		return []Candidate{{
			ID:         "ask",
			Route:      "cli.decision.request",
			Kind:       KindDecisionRequest,
			Tool:       "multica",
			Subcommand: "decision request",
			Issue:      issue,
			Error: &CandidateError{
				Code:    "unsupported-decision-kind",
				Message: fmt.Sprintf("unsupported decision request kind %q", kind),
			},
		}}
	}

	cands := []Candidate{{
		ID:         "ask",
		Route:      "cli.decision.request",
		Kind:       KindDecisionRequest,
		Tool:       "multica",
		Subcommand: "decision request",
		Issue:      issue,
		Bytes:      []byte(b.String()),
		HasBytes:   true,
	}}
	if strings.TrimSpace(footer) != "" {
		cands = append(cands, Candidate{
			ID:         "footer",
			Route:      "cli.decision.request.footer",
			Kind:       KindDecisionRequest,
			Tool:       "multica",
			Subcommand: "decision request",
			Issue:      issue,
			Bytes:      []byte(footer),
			HasBytes:   true,
		})
	}
	return cands
}
